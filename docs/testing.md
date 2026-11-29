# Testing

## Unit tests

```bash
go test ./...          # all tests
go test -v -run TestSplitStatements ./...
go vet ./...
```

| Test | Covers |
|---|---|
| `splitter_test.go` → `TestSplitStatements` | Each splitting rule per dialect: strings and comments containing `;`, comment-only fragments, Postgres dollar quoting, `E''` strings, `$1` parameters, MySQL `DELIMITER` / backticks / `#`, SQL Server `GO` and `[brackets]`. |
| `backup_test.go` → `TestSplitPassword` | Separating the password from URL and keyword/value DSNs (URL-encoded and quoted passwords, no password). |
| `server_test.go` | The safety invariants through the real HTTP handler (incl. request protection), with fake `run`/`dump` seams: config order, stop on failure, continue on error, protected confirmation (and dry-run exemption), failed backup blocks DDL, dry runs skip backups, transaction-control rejection, input validation, one run at a time, started/finished history, no DSNs in responses, security headers. |
| `runner_test.go` | `RunScript` against an in-process fake `database/sql` driver: autocommit partial-apply note, rollback on failure, commit, dry-run rollback, commit failure, MySQL dry-run refusal and warning, timeout without a misleading rollback note, per-dialect splitting. |
| `clone_docker_test.go` | Clones against a **fake docker CLI**. The test binary re-executes itself as `docker` (`TestMain` + `DDLR_FAKE_DOCKER`) with JSON state and a command log: list/job merging, refusing unlabelled containers, label-checked removal, name validation, every `Start` rejection, the safe swap order, and restoring the old clone when a swap fails. |
| `config_test.go` | Defaults, `${VAR}` expansion, the `run_timeout` / `statement_timeout` alias, and every validation error. |
| `history_test.go` | Merging started/finished records, interrupted entries, legacy entries, ordering/limit, missing file, private file mode. |
| `security_test.go` | Host allowlist (DNS rebinding), listen-address refusal, clone image allowlist, secrets stripped from child environments. |
| `splitter_test.go` → `TestTransactionControl` | Detection of `BEGIN`/`COMMIT`/`ROLLBACK`/… per dialect, ignoring strings, comments, function bodies and procedure definitions. |
| `dotenv_test.go` | `.env` parsing (comments, `export`, quoting and escapes, literal `$`, BOM, `#` handling), malformed-line errors, existing env vars not overridden, optional vs required file. |
| `clone_test.go` | Image selection from `server_version_num`, clone container naming, `docker port` parsing, extracting the real error from `docker run` output. |

Unit tests need no database, Docker or network. Run them with the race detector as well:
`go test -race ./...`. Coverage is about 60% of statements. The untested remainder is mostly code that
drives real infrastructure (`main.go`, dev mode, the clone build steps), which the integration tests
and the end-to-end checks below exercise.

## Integration tests (real PostgreSQL)

`runner_integration_test.go` (build tag `integration`) runs the runner against a real, **disposable**
PostgreSQL: transaction rollback, dry-run rollback, commit, and the backstop that stops a script after a
stray `COMMIT`. It is skipped unless `DDLR_TEST_PG_DSN` is set.

```bash
docker run -d --rm --name ddlr-itest -e POSTGRES_PASSWORD=secret -p 55432:5432 postgres:17-alpine
DDLR_TEST_PG_DSN='postgres://postgres:secret@127.0.0.1:55432/postgres?sslmode=disable' \
  go test -tags integration -run Integration -v ./...
docker stop ddlr-itest
```

## End-to-end testing with dev mode

The behaviour that matters most (ordering, stop-on-failure, rollback, backups) needs a real
database. Dev mode provides one. Requires Docker.

```bash
go build -o ddlrunner .
./ddlrunner -dev -addr 127.0.0.1:18080
```

Then, from another terminal (or the UI):

```bash
B=http://127.0.0.1:18080
run() { curl -s -X POST $B/api/execute -H 'Content-Type: application/json' -d "$1"; echo; }

# 1. Dry run: all three "rolled_back", nothing created
run '{"sql":"CREATE TABLE t(id int);","databases":["dev","test","production"],"dry_run":true}'

# 2. Protected database without confirmation: HTTP 400
run '{"sql":"CREATE TABLE t(id int);","databases":["production"]}'

# 3. Real run with backups: all "success", backups[] has file paths
run '{"sql":"CREATE TABLE t(id int);","databases":["dev","test","production"],"transaction":true,
      "backup_schema":true,"backup_full":true,"confirmations":["production"]}'

# 4. Transaction rollback: statement 1 must NOT persist on dev
run '{"sql":"ALTER TABLE t ADD COLUMN a int; ALTER TABLE nope ADD COLUMN b int;","databases":["dev"],"transaction":true}'

# 5. Autocommit partial apply: note says 1 statement already applied
run '{"sql":"ALTER TABLE t ADD COLUMN a int; ALTER TABLE nope ADD COLUMN b int;","databases":["dev"]}'

# 6. Stop on failure: test fails (column exists there) → production skipped
docker exec ddlrunner-dev psql -U postgres -d app_test -c 'ALTER TABLE t ADD COLUMN c int'
run '{"sql":"ALTER TABLE t ADD COLUMN c int;","databases":["dev","test","production"],"transaction":true,"confirmations":["production"]}'
```

Inspect the databases directly:

```bash
docker exec ddlrunner-dev psql -U postgres -d app_dev -c '\d t'
```

Then press Ctrl+C in the DDL Runner terminal and confirm the container is gone:
`docker ps -a --filter name=ddlrunner-dev`.

### Dev-mode specific checks

| Scenario | How | Expected |
|---|---|---|
| Seed from full dump | `-dev-seed <x>_full.dump` | Row counts match the source in all three DBs |
| Seed from SQL | `-dev-seed <x>_schema.sql` | Tables exist in all three DBs |
| Crash recovery | Kill the process hard, start `-dev` again | Log: `removing leftover container ddlrunner-dev` |
| Foreign container protection | `docker run -d --name ddlrunner-dev postgres:16-alpine sleep 600`, then `-dev` | Refuses to start; foreign container still running. Remove it afterwards **by its ID**. |
| On-demand dump | `curl -s -X POST $B/api/dumps -H 'Content-Type: application/json' -d '{"database":"production","kind":"full","confirmation":"production"}'` | `file` set, file exists; without `confirmation` → `400`; History shows a `dump` entry |
| Backup failure blocks DDL | Add a database whose DSN points to a non-existent DB (normal mode), tick a backup | That DB `failed` with `backup failed, DDL not run`; later DBs `skipped`; no partial file |

### Clone checks

Use a normal config whose databases point at a Postgres you control (e.g. a container on
another port standing in for "production"), then:

| Scenario | Expected |
|---|---|
| Schema clone | `ready`; tables/views present, 0 rows; tables owned by `postgres`; image matches source major version; bound to 127.0.0.1; `restart=unless-stopped` |
| Full clone without `replace` | `409` with `"exists": true` |
| Full clone with `replace` | Old clone stays `ready` during build; afterwards all rows present, old container and its volume gone |
| Source unreachable | `failed` with connection error; no container left; `DELETE` dismisses it |
| Foreign container named `ddlrunner-clone-<src>` | Clone and delete both refused with `409`; container untouched |
| Labelled `-building` container, no job | Listed as `interrupted`; removable |
| Bad `image` | `failed` with Docker's real error (`failed to resolve reference …`); no container left |
| Remove | Container and volume deleted |

Connect to a clone from the host with `psql "<dsn>"`. From WSL with the Windows `psql.exe`, pipe
SQL on stdin (`echo 'select 1' | psql.exe -tA "<dsn>"`), because `-c` arguments get mangled.

## What has been verified

Verified end-to-end against PostgreSQL 16 (Docker) on Windows, both with the Windows binary
and a Linux build under WSL:

- dry run, transactional run, rollback on failure, autocommit partial apply,
  stop-on-failure with schema drift, protected-database enforcement;
- schema and full backups (dump reflects pre-DDL state; full dump restorable with all rows),
  backups skipped on dry run, failed backup blocks DDL;
- dev mode start, seeding (`.sql` and `.dump`), Ctrl+C cleanup, crash recovery,
  foreign-container refusal; `pg_dump` auto-discovery on Windows;
- every clone scenario in the table above (Windows binary, Postgres 16 source). **Not yet
  exercised:** restore warnings from missing extensions, and a `pg_restore` failure mid-build.

**MySQL and SQL Server** have only been exercised for configuration, connection errors and
the dry-run refusal (MySQL), not against live servers.

## Windows / WSL

If you drive a Windows Go toolchain from WSL, see the tips in
[CONTRIBUTING.md](../CONTRIBUTING.md#tips-windows-go-toolchain-driven-from-wsl).
