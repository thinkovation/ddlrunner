# DDL Runner

[![CI](https://github.com/thinkovation/ddlrunner/actions/workflows/ci.yml/badge.svg)](https://github.com/thinkovation/ddlrunner/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.26%2B-00ADD8.svg)](go.mod)

A small, self-contained Go web app for applying DDL scripts to several databases
(typically **dev → test → production**) so their schemas stay in sync.

You paste a script into a browser page, tick the databases to apply it to, and
DDL Runner runs it against each one **in order**. It stops before production
if anything fails earlier, can take a `pg_dump` backup first, and records every
run in an audit log.

![DDL Runner: a script succeeded on dev, failed on test because the column already existed, so production was skipped](docs/images/ui.png)

> [!WARNING]
> DDL Runner **changes database schemas, including production**, and has **no authentication**.
> It is a local operator tool: it listens on `127.0.0.1` only (by default it refuses anything else).
> Use database accounts with only the privileges you need, rehearse in [dev mode](#dev-mode-scratch-databases-in-docker)
> first, and read [Security](#security).

---

## Contents

- [Features](#features)
- [Install](#install)
- [Quick start](#quick-start)
- [Configuration (`connections.yaml`)](#configuration-connectionsyaml)
- [Using the web UI](#using-the-web-ui)
- [Pre-DDL backups](#pre-ddl-backups)
- [Dumps on demand](#dumps-on-demand)
- [Clone to container](#clone-to-container)
- [Dev mode (scratch databases in Docker)](#dev-mode-scratch-databases-in-docker)
- [Command-line flags](#command-line-flags)
- [Building and testing](#building-and-testing)
- [Security](#security)
- [Troubleshooting](#troubleshooting)
- [Project layout](#project-layout)
- [Further documentation](#further-documentation)

---

## Features

| | |
|---|---|
| **Multi-database execution** | One script, many targets. Databases run sequentially in the order they appear in `connections.yaml`. |
| **Stop on failure** | If a database fails, the ones after it are **skipped** (unless you tick *Continue on error*). Put production last and a script that breaks on dev never reaches it. |
| **Protected databases** | `protected: true` databases (e.g. production) require you to type the database's name to confirm, both for running DDL and for cloning. The server enforces this, not just the browser. |
| **Browser-attack protection** | Requests from other web pages (cross-site request forgery) and DNS-rebinding attempts are rejected, so a malicious site open in your browser can't drive DDL Runner. |
| **Transactions and dry runs** | Run each database's script as one all-or-nothing transaction, or do a **dry run**: execute everything, then roll back. Postgres and SQL Server support transactional DDL; MySQL does not (see [limitations](docs/design.md#known-limitations)). |
| **Smart statement splitting** | Correctly handles `;` inside strings, comments, quoted identifiers and Postgres `$$` function bodies, plus MySQL `DELIMITER` and SQL Server `GO`. Preview the split before running. |
| **Pre-DDL backups** | Optionally run `pg_dump` (schema only and/or full) immediately before applying DDL. If a backup fails, the DDL is not run. |
| **Audit history** | Every execution, with its SQL, options, per-database outcome and backup files, is appended to a JSON-lines log and shown on a *History* tab. |
| **Dumps on demand** | Dump any configured Postgres database (schema only, or schema + data) from the **Dump** tab, without running any DDL. |
| **Clone to container** | Copy any configured Postgres database (schema only, or schema + data) into a persistent local Docker container, with a matching Postgres version and a ready-to-use connection string, for development and testing. |
| **Dev mode** | `-dev` starts a throwaway Postgres container with scratch `app_dev` / `app_test` / `app_prod` databases, optionally seeded from a production dump, for rehearsing changes safely. |
| **Single binary** | The web UI is embedded. No runtime dependencies besides the database drivers compiled in (Postgres, MySQL/MariaDB, SQL Server). |

---

## Install

With Go 1.26 or newer:

```bash
go install github.com/thinkovation/ddlrunner@latest
```

Or build from source:

```bash
git clone https://github.com/thinkovation/ddlrunner
cd ddlrunner
go build -o ddlrunner .          # Windows: go build -o ddlrunner.exe .
```

Optional, depending on the features you use:

| Feature | Needs |
|---|---|
| Pre-DDL backups | PostgreSQL client tools (`pg_dump`), same major version as your servers or newer |
| Clone to container | Docker, plus `pg_dump` **and** `pg_restore` |
| Dev mode | Docker |

Check the build with `ddlrunner -version`. (On Windows the binary is `ddlrunner.exe`; the examples
below just say `ddlrunner`.)

---

## Quick start

```bash
# 1. Configure
cp connections.example.yaml connections.yaml
#    edit connections.yaml: one entry per database, production last + protected

# 2. Provide passwords referenced as ${VAR} in the DSNs
cp .env.example .env
#    edit .env: DEV_DB_PASSWORD=..., TEST_DB_PASSWORD=..., PROD_DB_PASSWORD=...
#    (or set them as real environment variables, which take precedence)

# 3. Run
ddlrunner
#    open http://127.0.0.1:8970  (PORT in .env; the next 5 ports are tried if busy)
```

Want to try it without touching any real database? Start Docker and run:

```bash
ddlrunner -dev
```

---

## Configuration (`connections.yaml`)

```yaml
listen: 127.0.0.1:8970          # no authentication: keep this on localhost
run_timeout: 5m                 # max time for a whole script on one database
history_file: ddl_history.jsonl # audit log of every execution

backup_dir: backups             # pre-DDL pg_dump output, one sub-folder per database
backup_timeout: 30m             # max time for a single pg_dump
# pg_dump_path: /usr/lib/postgresql/17/bin/pg_dump   # optional (auto-detected)

databases:                      # executed in THIS order: keep production last
  - name: dev
    driver: postgres
    description: Development
    dsn: postgres://app:${DEV_DB_PASSWORD}@dev-db.internal:5432/app?sslmode=disable

  - name: test
    driver: postgres
    dsn: postgres://app:${TEST_DB_PASSWORD}@test-db.internal:5432/app?sslmode=require

  - name: production
    driver: postgres
    protected: true             # must type "production" to confirm a real run
    dsn: postgres://app:${PROD_DB_PASSWORD}@prod-db.internal:5432/app?sslmode=require
```

### Top-level settings

| Key | Default | Description |
|---|---|---|
| `listen` | `127.0.0.1:8970` | Address the web server binds to. The `PORT` environment variable (e.g. in `.env`) overrides the port. If the port is busy, the next 5 are tried (8970 → 8971 … 8975) before startup fails. |
| `run_timeout` | `5m` | Upper bound for running the *whole* script against *one* database (formerly `statement_timeout`, still accepted). Go duration syntax (`90s`, `10m`, `1h`). |
| `history_file` | `ddl_history.jsonl` | Append-only audit log. |
| `backup_dir` | `backups` | Where pre-DDL dumps are written. |
| `backup_timeout` | `30m` | Upper bound for a single `pg_dump`. |
| `pg_dump_path` | *(auto)* | `pg_dump` executable (`pg_restore` is expected alongside it). If unset: the newest version found on `PATH` or (Windows) under `C:\Program Files\PostgreSQL\<ver>\bin`. |
| `docker_path` | *(auto)* | `docker` executable for clones and dev mode. If unset: `PATH`, then (Windows) Docker Desktop's folder. |
| `clone_images` | `[]` | Extra Docker images allowed for clones (patterns such as `postgis/postgis:*`). Official `postgres:<version>[-alpine]` images are always allowed. |
| `allow_remote` | `false` | Allow listening on a non-loopback address. **Only behind an authenticating proxy.** |
| `allowed_hosts` | `[]` | Extra host names the server answers to (besides `localhost` / `127.0.0.1`), e.g. your proxy's name. |
| `databases` | *(required)* | List of targets, in execution order. |

### Per-database settings

| Key | Required | Description |
|---|---|---|
| `name` | yes | Unique display name; also used in confirmations and backup folder names. |
| `driver` | yes | `postgres` (aliases `postgresql`, `pgx`), `mysql` (`mariadb`), or `sqlserver` (`mssql`). |
| `dsn` | yes | Connection string for the driver (formats below). `${VAR}` is replaced from the environment. |
| `protected` | no | `true` → real (non-dry) runs need a typed confirmation. |
| `description` | no | Shown under the name in the UI. |

**DSN formats**

| Driver | Example |
|---|---|
| postgres | `postgres://user:${PW}@host:5432/db?sslmode=require` or `host=h user=u password=${PW} dbname=db` |
| mysql | `user:${PW}@tcp(host:3306)/db?parseTime=true` |
| sqlserver | `sqlserver://user:${PW}@host:1433?database=db` |

**Environment variables:** only the braced form `${NAME}` is expanded, so a
literal `$` in a password is never mangled. If a referenced variable is not set,
DDL Runner refuses to start and names the missing variable.

### `.env` file

Put the variables in a `.env` file **next to `connections.yaml`** (or pass `-env-file <path>`).
It's loaded at startup, before the config:

```bash
# .env (git-ignored; copy from .env.example)
DEV_DB_PASSWORD=dev-secret
TEST_DB_PASSWORD="has spaces and a \"quote\""
export PROD_DB_PASSWORD='pa$s#word'   # single quotes: completely literal
```

- **Real environment variables win** over `.env`, so you can override one value for a single run.
- Values are literal: there's no `$VAR` expansion inside `.env`. Use single quotes if a value
  contains ` #` (otherwise it starts a comment) or leading/trailing spaces.
- Supports `#` comments, `export KEY=value`, double-quoted escapes (`\n`, `\"`, `\\`), and the
  BOM Notepad adds.
- A malformed line stops startup with its line number. The log shows only *how many* variables were loaded, never values.
- A missing default `.env` is fine; a missing file named with `-env-file` is an error.

> `connections.yaml` and `.env` contain connection details and are listed in
> `.gitignore`. Commit `connections.example.yaml` and `.env.example` instead.

Full reference: [docs/configuration.md](docs/configuration.md).

---

## Using the web UI

1. **Databases** (left panel): tick the targets. The coloured dot shows a live
   connection check (hover for latency or the error). Protected databases carry a
   red **PROTECTED** badge and are unticked by default.
2. **Options**
   - **Transaction**: all statements for a database commit together or not at all.
   - **Dry run**: execute and then always roll back. Validates the DDL without changing anything.
   - **Continue on error**: keep going to later databases after a failure.
   - **Dump schema / Dump full database**: back up each database just before changing it (see below).

   With **Transaction** or **Dry run** ticked, scripts may not contain their own `BEGIN` / `COMMIT` /
   `ROLLBACK`: those would break DDL Runner's own transaction (a `COMMIT` would turn a dry run into a
   real change). Remove them, or untick both options to run a script exactly as written.
3. **DDL script**: paste your script. It is saved in the browser between visits.
   - **Preview statements** shows exactly how the script will be split for each database.
   - **Run** (or **Ctrl+Enter**) executes it. The button turns red when a protected database is selected.
     You'll be asked to type each protected database's name.
4. **Results**: one card per database, in execution order:
   `SUCCESS`, `FAILED`, `ROLLED BACK` (dry run) or `SKIPPED`, with the failing
   statement, the error, warnings (e.g. *"2 statements were already applied
   (autocommit mode)"*), backup files, and a per-statement breakdown.
5. **History** tab: the last 100 runs with outcome chips per database. Expand to
   see the SQL and **Load into editor** to re-run it (e.g. on a database you skipped).
6. **Dump** tab: dump one database's schema, or schema + data, right now (see [Dumps on demand](#dumps-on-demand)).

### A typical schema-sync workflow

1. In **dev mode**, seeded from a production dump, rehearse the script until it's clean.
2. Against the real databases: **Dry run** on all three to validate against each actual schema.
3. Real run on all three with **Transaction** + **Dump schema** (+ **Dump full** for risky changes).
   Dev and test run first; production only runs if they succeed.

More in [docs/operations.md](docs/operations.md).

---

## Pre-DDL backups

Tick **Dump schema** and/or **Dump full database** before running (Postgres only).
For each database, immediately before its DDL runs, DDL Runner calls `pg_dump`:

| Option | `pg_dump` flags | Output file | Restore with |
|---|---|---|---|
| Dump schema | `--schema-only --format=plain` | `backups/<db>/<YYYYMMDD-HHMMSS>_<db>_schema.sql` | `psql -f file.sql` |
| Dump full database | `--format=custom` | `backups/<db>/<YYYYMMDD-HHMMSS>_<db>_full.dump` | `pg_restore -d <db> file.dump` |

- If a dump **fails**, the DDL is **not run** on that database and it's reported as failed
  (later databases are skipped as usual). Partial dump files are deleted.
- Dumps are **skipped for dry runs** (nothing changes, so there's nothing to protect).
- The password is passed via `PGPASSWORD`, never on the command line.
- `pg_dump` must be the **same major version as the server or newer**.
- Dumps are never deleted automatically. Prune `backups/` yourself.

If `pg_dump` can't be found, the backup options are disabled in the UI with the reason.

---

## Dumps on demand

The **Dump** tab runs `pg_dump` on one database whenever you like, with no DDL involved. Pick a
database, choose **Schema only** or **Schema + data**, and click **Dump**.

- Files go to the same place, with the same names and formats, as [pre-DDL backups](#pre-ddl-backups)
  (`backups/<db>/<YYYYMMDD-HHMMSS>_<db>_schema.sql` or `…_full.dump`), so they can be restored the same way
  or used as a `-dev-seed`.
- **Protected** databases ask you to type the database's name first (enforced by the server), as for clones.
- One dump at a time; it keeps going if you close the tab, and is bounded by `backup_timeout`.
- Every dump, successful or not, is recorded in the history log.
- Postgres only; needs `pg_dump`. API: `POST /api/dumps` ([docs/api.md](docs/api.md)).

---

## Clone to container

The **Clones** tab copies a configured Postgres database into a local Docker container
that you can point your application, tests or SQL tools at.

1. Pick a **source** (e.g. `production`), choose **Schema only** or **Schema + data**, and click **Clone**.
2. The clone builds in the background with step-by-step progress: version check → `pg_dump` →
   start container → `pg_restore`.
3. When it's **ready**, the card shows **Server, Port, Database, User and Password** (plus a full
   connection URL), each with a **Copy** button. Paste them into DBeaver's *Main* tab, pgAdmin,
   your app's local config, etc.

| | |
|---|---|
| Container | `ddlrunner-clone-<source>`, image `postgres:<source major version>-alpine` (override in the *Image* box) |
| Network | `127.0.0.1` only, random host port, random password |
| Database | Same name as the source database; owners and grants are dropped (`--no-owner --no-privileges`) so production roles aren't needed |
| Lifetime | Persistent (`--restart unless-stopped`) until you click **Remove** (which also deletes its data volume) |
| Replace | Cloning a source that already has a clone asks to replace it. The old clone stays usable until the new one is ready |
| Safety | Only containers labelled `ddlrunner.clone` are ever removed; an interrupted build shows as **interrupted**, never as ready |

Requirements: Docker, plus local `pg_dump` **and** `pg_restore` (same folder, version ≥ the source server).

- Cloning a **protected** database asks you to type its name, like running DDL does.
- Only official `postgres:<version>[-alpine]` images are accepted in the *Image* box unless you list
  others under `clone_images` (e.g. `postgis/postgis:*`). The clone's data is handed to that image, so an
  arbitrary image would be a way to leak it.
- Every clone created or removed is recorded in the history log.

> **Schema + data copies every row, including production data, to your machine.** Follow your
> organisation's data-handling rules; consider *Schema only* unless you really need the data.

Clones are not DDL targets in the Run tab. They're for your own tools. See
[docs/operations.md](docs/operations.md#clone-to-container) for details.

---

## Dev mode (scratch databases in Docker)

```bash
ddlrunner -dev                                         # empty scratch databases
ddlrunner -dev -dev-seed backups/production/20261126-075626_production_full.dump
ddlrunner -dev -dev-seed schema.sql -dev-image postgres:17-alpine
```

`-dev` ignores `connections.yaml` entirely and:

1. starts a `postgres` container named **`ddlrunner-dev`** (port `127.0.0.1:55432`, random password),
2. creates `app_dev`, `app_test`, `app_prod` and exposes them as **dev**, **test**, **production**
   (production still protected),
3. optionally loads `-dev-seed` into each: a plain `.sql` file (via `psql`) or a
   `pg_dump` custom-format `.dump` (via `pg_restore --no-owner --no-privileges`),
4. uses separate `ddl_history.dev.jsonl` and `backups-dev/` so real audit data isn't polluted,
5. shows an orange **DEV MODE** banner in the UI,
6. **removes the container on Ctrl+C**. A container left by a crash is removed on next start.

DDL Runner only ever removes a container carrying its `ddlrunner.dev=1` label.
If an unrelated container is named `ddlrunner-dev`, it refuses to start rather than delete it.

Requirements: Docker running (Docker Desktop on Windows/macOS). Use `-dev-image`
to match your production major version.

---

## Command-line flags

| Flag | Default | Description |
|---|---|---|
| `-version` | | Print the version and exit. |
| `-config` | `connections.yaml` | Config file path (ignored with `-dev`). |
| `-env-file` | `.env` next to the config | `KEY=value` file loaded into the environment at startup. Existing env vars win. |
| `-addr` | *(from config / `PORT`)* | Exact listen address, e.g. `127.0.0.1:9000`. Overrides `listen` and `PORT`; no fallback to the next port. |
| `-pg-dump` | *(auto)* | `pg_dump` path for backups (overrides `pg_dump_path`). |
| `-dev` | `false` | Dev mode: scratch databases in Docker. |
| `-dev-image` | `postgres:16-alpine` | Image for dev mode. |
| `-dev-port` | `55432` | Host port for the dev container (bound to 127.0.0.1). |
| `-dev-seed` | | `.sql` or `.dump` file loaded into every scratch database. |
| `-docker` | *(auto)* | `docker` executable for clones and dev mode (overrides `docker_path`). If unset: `PATH`, then (Windows) Docker Desktop's install folder. |

---

## Building and testing

Requires **Go 1.26+**. `go.mod` pins the toolchain to the latest patch release, which Go downloads
automatically (`GOTOOLCHAIN=auto`, the default).

```bash
go build -o ddlrunner .         # build (UI is embedded via go:embed)
go test ./...                   # unit tests (splitter, DSN password handling)
go vet ./...
```

Cross-compile: `GOOS=linux go build -o ddlrunner .`

End-to-end testing is done with dev mode. See [docs/testing.md](docs/testing.md).

---

## Security

DDL Runner gives whoever can reach it the power to change your production schema. Treat it accordingly:

- **There is no authentication.** It listens on `127.0.0.1` and **refuses** other addresses unless
  you set `allow_remote: true`, which you should only do behind an authenticating reverse proxy or VPN.
- **Browser attacks are blocked.** Requests from other origins (CSRF), requests whose `Host` isn't
  `localhost`/`127.0.0.1` (DNS rebinding) and non-JSON POSTs are rejected; responses forbid framing.
- **Secrets stay off command lines and out of child processes.** `pg_dump`/`pg_restore`/`docker` get
  passwords through their environment, and variables from `.env` or referenced as `${VAR}` are stripped
  from every child process's environment.
- **Credentials:** keep passwords out of `connections.yaml` with `${VAR}`, supplied by real
  environment variables or a `.env` file. Both files are git-ignored. On a shared machine, restrict
  `.env` to your user (it's plaintext). DSNs are never sent to the browser.
- **Least privilege:** use database accounts that can run DDL but are not superusers where possible.
- **Audit:** `ddl_history.jsonl` records the SQL, time, client address and outcome of every run, plus
  clones created and removed (file mode `0600`). A run is logged *before* it starts, so even a crash leaves
  a record (shown as *interrupted*). Back the file up if you rely on it.
- **Backups contain data:** `backups/` full dumps hold production data. Protect and prune them.

See [docs/design.md](docs/design.md#security-model) for the full security model.

---

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `request rejected: unexpected Host "…"` (403) | Open DDL Runner as `http://127.0.0.1:<port>` or `http://localhost:<port>`, or add the name to `allowed_hosts`. |
| `statement 1 contains COMMIT, which would interfere with…` | Remove `BEGIN`/`COMMIT`/`ROLLBACK` from the script, or untick **Transaction** and **Dry run**. |
| `refusing to listen on "0.0.0.0:8970"` | Use `127.0.0.1`, or set `allow_remote: true` (plus `allowed_hosts`) behind an authenticating proxy. |
| Clone: `image "…" is not allowed` | Add a pattern for it to `clone_images`, or leave *Image* blank. |
| `go run main.go` → `undefined: LoadConfig`, `undefined: NewServer`, … | `go run main.go` compiles only that one file. Use `go run .` (all files in the folder), or build with `go build -o ddlrunner .`. |
| `config: database "dev": environment variable(s) not set: DEV_DB_PASSWORD` | Add it to `.env` next to `connections.yaml`, or set it in the environment. |
| `env file: .env: line 7: expected KEY=value` | Fix that line (every non-comment line must be `KEY=value`). |
| A password with `#` gets cut short | Unquoted ` #` starts a comment. Wrap the value in single quotes. |
| Red dot next to a database | Hover for the error: wrong host/port, firewall, credentials, or `sslmode`. |
| `another execution is already in progress` (HTTP 409) | Only one run at a time per DDL Runner instance. Wait for it to finish. |
| `database production is protected: confirmation required` | The typed name didn't match, or a client called the API without `confirmations`. |
| Backup options disabled: `pg_dump not found` | Install the PostgreSQL client tools, or set `pg_dump_path` / `-pg-dump`. |
| `pg_dump: error: aborting because of server version mismatch` | Your `pg_dump` is older than the server. Install matching client tools (EDB installer → *Command Line Tools* only) and restart DDL Runner. The startup log shows which `pg_dump` is used. |
| `pg_dump: error: invalid URI query parameter` | The DSN contains a pgx-only parameter. Use standard libpq parameters only. |
| Postgres script fails with a syntax error near `GO` | `GO` is a SQL Server batch separator; remove it for Postgres. |
| MySQL failure left earlier statements applied | MySQL auto-commits DDL; transactions can't roll it back. Test in dev mode first. |
| Dev mode: `a container named "ddlrunner-dev" already exists that was not created by ddlrunner` | Rename/remove that container yourself; DDL Runner won't touch it. |
| Dev mode: `port is already allocated` | Use `-dev-port <other>`. |
| Clones tab: `Cloning is unavailable: …` | Docker not found/running, or `pg_restore` missing next to `pg_dump`. |
| Clone **failed** at `docker run: … failed to resolve reference` | The image tag doesn't exist (check the *Image* box, or the source's version). |
| Clone ready but with restore warnings | Usually an extension missing from the alpine image (e.g. PostGIS). Clone again with an image that has it, e.g. `postgis/postgis:16-3.4-alpine`. |
| Clone shows **interrupted** | DDL Runner stopped mid-build. Remove it and clone again. |

---

## Project layout

```
.
├── main.go                   # flags, startup/shutdown, dev-mode wiring
├── config.go                 # connections.yaml loading, defaults, validation, ${VAR}
├── server.go                 # HTTP routes and handlers, run orchestration
├── runner.go                 # executing a script against one database
├── splitter.go               # dialect-aware SQL statement splitter
├── backup.go                 # pg_dump discovery and execution
├── devmode.go                # Docker scratch-database lifecycle
├── docker.go                 # shared docker CLI helpers
├── pgtools.go                # pg_dump / pg_restore discovery and execution
├── security.go               # request protection, listen check, child environments
├── errors.go                 # domain errors
├── version.go                # -version
├── clone.go                  # clone-to-container: build, list, remove
├── history.go                # JSON-lines audit log
├── dotenv.go                 # .env loading
├── web/index.html            # the entire UI (embedded at build time)
├── *_test.go                 # unit tests
├── connections.example.yaml  # config template
├── .env.example              # template for the git-ignored .env
├── docs/                     # architecture, design, API, operations, ...
├── .github/                  # CI, Dependabot, issue/PR templates
├── AGENTS.md                 # guidance for AI coding agents (and humans): safety invariants
├── CLAUDE.md                 # Claude Code entry point (imports AGENTS.md)
├── CONTRIBUTING.md  SECURITY.md  CHANGELOG.md  LICENSE
```

---

## Further documentation

| Document | Contents |
|---|---|
| [docs/architecture.md](docs/architecture.md) | Components, request lifecycle, concurrency, data on disk |
| [docs/design.md](docs/design.md) | Design decisions and their rationale, security model, known limitations |
| [docs/configuration.md](docs/configuration.md) | Complete configuration reference |
| [docs/api.md](docs/api.md) | HTTP API reference |
| [docs/statement-splitting.md](docs/statement-splitting.md) | Exactly how scripts are split, per dialect |
| [docs/operations.md](docs/operations.md) | Runbook: schema-sync workflow, backups and restore, dev mode, history |
| [docs/testing.md](docs/testing.md) | Unit tests and end-to-end testing with dev mode |

---

## Contributing and security

Contributions are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md). Please report security
issues privately as described in [SECURITY.md](SECURITY.md).

## License

[MIT](LICENSE)
