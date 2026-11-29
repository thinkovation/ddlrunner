# Configuration reference

DDL Runner is configured by a YAML file (default `connections.yaml`, override with
`-config`) plus a few command-line flags. In [dev mode](operations.md#dev-mode) the
file is not read at all.

Start from the template:

```bash
cp connections.example.yaml connections.yaml
```

## Full example

```yaml
listen: 127.0.0.1:8970
run_timeout: 5m
history_file: ddl_history.jsonl

backup_dir: backups
backup_timeout: 30m
pg_dump_path: C:\Program Files\PostgreSQL\16\bin\pg_dump.exe

databases:
  - name: dev
    driver: postgres
    description: Development
    dsn: postgres://app:${DEV_DB_PASSWORD}@dev-db.internal:5432/app?sslmode=disable

  - name: test
    driver: postgres
    description: Test / QA
    dsn: host=test-db.internal port=5432 user=app password=${TEST_DB_PASSWORD} dbname=app sslmode=require

  - name: production
    driver: postgres
    description: Production
    protected: true
    dsn: postgres://app:${PROD_DB_PASSWORD}@prod-db.internal:5432/app?sslmode=require
```

## Top-level keys

### `listen`
*Default:* `127.0.0.1:8970`

`host:port` for the web server. **There is no authentication**, so keep the host as
`127.0.0.1` / `localhost` unless an authenticating proxy is in front. Overridden by `-addr`.

**Port selection.** The `PORT` environment variable (usually set in `.env`) replaces the port in
`listen`, keeping the host; it must be 1–65535. Without either, the port is `8970`. If the chosen
port is already in use, DDL Runner tries the next 5 port numbers (8970 → 8971 … 8975), logs the one
it picked (`port 8970 is in use; using 8971 instead`), and fails only if all 6 are busy. In dev mode
the same applies to the default `127.0.0.1` address. `-addr` is exact: it overrides both `listen`
and `PORT`, and fails immediately if that port is busy.

### `run_timeout`
*Default:* `5m`

Maximum time to run the **whole script on one database** (each database gets a fresh budget).
Formerly called `statement_timeout`. That name is still accepted, with a deprecation warning at
startup, but it was confusing, because PostgreSQL's own `statement_timeout` limits a *single* statement. Go duration syntax: `30s`, `5m`, `1h30m`. On timeout the
running statement is cancelled; in transaction mode the transaction rolls back.

On Ctrl+C, DDL Runner waits for an in-flight run (and any clone builds) to finish before exiting,
with no overall deadline: each database is still bounded by `run_timeout`. Press Ctrl+C a second
time to quit immediately. The run is then recorded as *interrupted*, and a statement already sent to the
database may still complete (or, inside a transaction, roll back) on the server.

### `history_file`
*Default:* `ddl_history.jsonl`

Append-only audit log, one JSON object per execution. Created with mode `0600`.
Relative paths resolve against the working directory.

### `backup_dir`
*Default:* `backups`

Root directory for pre-DDL dumps. Each database gets a sub-directory named after it
(characters other than `A–Z a–z 0–9 . _ -` replaced with `_`), created with mode `0700`.

### `backup_timeout`
*Default:* `30m`

Maximum time for **one** `pg_dump` or `pg_restore` run (backups and clones). Size it for a
full dump of your largest database.

### `pg_dump_path`
*Default:* auto-detect

The `pg_dump` executable. Resolution order:

1. `-pg-dump` flag
2. `pg_dump_path` in the config
3. Otherwise, the **newest** of: `pg_dump` on `PATH`, and (Windows) every
   `%ProgramFiles%\PostgreSQL\<version>\bin\pg_dump.exe`. Each candidate is asked for its version
   (`pg_dump --version`), so an old install that happens to be first on `PATH` doesn't win.

The chosen tool and version are logged at startup, e.g.
`backups/clones: using C:\Program Files\PostgreSQL\17\bin\pg_dump.exe (17.12)`.

If none is found, backups and clones are disabled (the UI shows why); everything else still works.
Cloning also needs `pg_restore` **in the same directory** as `pg_dump`, which guarantees matching versions.
`pg_dump` must be **the same major version as the server or newer**.

### `docker_path`
*Default:* auto-detect

The `docker` executable used by **clones** and **dev mode**. Resolution order: `-docker` flag,
`docker_path`, `docker` on `PATH`, then on Windows
`%ProgramFiles%\Docker\Docker\resources\bin\docker.exe`.

### `clone_images`
*Default:* `[]`

Extra Docker images that may be used for clones, as `path.Match` patterns (`*` matches anything
except `/`). Official Postgres images (`postgres:<version>`, optionally `-alpine`, `-bookworm`,
`-bullseye`, `-trixie`, with or without a `docker.io/library/` prefix) are always allowed.

```yaml
clone_images:
  - "postgis/postgis:*"
  - "registry.example.com/db/postgres-ext:17-*"
```

*Why a list:* the image receives the clone's data (possibly a full copy of production), so an
arbitrary image would be a way to leak it.

### `allow_remote`
*Default:* `false`

DDL Runner has **no authentication**. At startup it refuses any `listen` address that isn't
loopback (`127.0.0.1`, `::1`, `localhost`) unless `allow_remote: true`, and then logs a warning.
Only use it behind an authenticating reverse proxy or VPN.

### `allowed_hosts`
*Default:* `[]`

Every request's `Host` header must name this server: `localhost`, `127.0.0.1`, `::1`, the `listen`
host (if it's a specific address), or a name in this list. This defeats DNS-rebinding attacks.
Behind a proxy, list the name users browse to:

```yaml
allow_remote: true
listen: 10.0.0.5:8080
allowed_hosts: [ddlrunner.internal.example]
```

### `databases`
*Required, at least one.*

The targets, **in execution order**. Put production last.

## Database keys

| Key | Type | Required | Description |
|---|---|---|---|
| `name` | string | yes | Unique. Shown in the UI, used in confirmations, history and backup paths. |
| `driver` | string | yes | See below. |
| `dsn` | string | yes | Driver-specific connection string. `${VAR}` expanded. |
| `protected` | bool | no | Require typed confirmation for non-dry runs. |
| `description` | string | no | Shown under the name in the UI. |

### Drivers

| `driver` value(s) | Go driver | Splitter dialect | Backups | Dev mode |
|---|---|---|---|---|
| `postgres`, `postgresql`, `pgx` | pgx v5 | Postgres | ✅ | ✅ |
| `mysql`, `mariadb` | go-sql-driver/mysql | MySQL | ❌ | ❌ |
| `sqlserver`, `mssql` | go-mssqldb | SQL Server | ❌ | ❌ |

### DSN formats

**PostgreSQL** (URL or keyword/value):

```
postgres://user:${PW}@host:5432/dbname?sslmode=require&connect_timeout=10
host=host port=5432 user=user password=${PW} dbname=dbname sslmode=require
```

If you use backups, stick to **standard libpq parameters** (`sslmode`, `sslrootcert`,
`connect_timeout`, `application_name`, `options`, …). The DSN is passed to `pg_dump`
(minus the password), and libpq rejects pgx-only parameters such as `pool_max_conns`.

URL-encode special characters in URL-form passwords (`@` → `%40`, `/` → `%2F`), or use the
keyword/value form with a quoted value: `password='p@ss word'`.

**MySQL / MariaDB:**

```
user:${PW}@tcp(host:3306)/dbname?parseTime=true&tls=true
```

**SQL Server:**

```
sqlserver://user:${PW}@host:1433?database=dbname&encrypt=true
```

## Environment variable expansion

Inside `dsn` values only, `${NAME}` is replaced with the environment variable `NAME`.

- Only the **braced** form is recognised: `$NAME` and a lone `$` are left untouched, so
  passwords containing `$` are safe.
- A referenced variable that is **not set** stops startup with an error naming it.
  (Set-but-empty is allowed.)
- Names must match `[A-Za-z_][A-Za-z0-9_]*`.

### Using a `.env` file

At startup, before the config is read, DDL Runner loads `.env` from **the directory containing
the config file** (so `-config C:\ops\connections.yaml` reads `C:\ops\.env`). In dev mode, with the
default `-config`, that's the working directory. `-env-file <path>` names a different file.

| Rule | Detail |
|---|---|
| Precedence | Variables already in the environment are **not** overwritten. |
| Missing file | Default `.env`: ignored. File given with `-env-file`: startup error. |
| Syntax | `KEY=value`; optional `export ` prefix; blank lines and `#` comment lines ignored; spaces around `=` and the value trimmed. |
| Unquoted values | A `#` preceded by whitespace starts a comment (`pa#ss` is kept; `pass # note` → `pass`). |
| `'single quotes'` | Completely literal: no escapes, `#` and `$` are just characters. |
| `"double quotes"` | Escapes: `\n`, `\r`, `\t`, `\"`, `\\` (any other `\x` → `x`). |
| Interpolation | **None.** `$` and `${…}` inside `.env` are taken literally. |
| Keys | Must match `[A-Za-z_][A-Za-z0-9_]*`. |
| Errors | A malformed line stops startup with the line number (values are never printed). |
| Encoding | UTF-8; a leading BOM (as written by Notepad) is ignored. Multi-line values are not supported. |

`.env` can also set `PORT` (web UI port, see [`listen`](#listen)).

Template: `.env.example`. The real `.env` is git-ignored.

Setting variables directly instead:

```bash
export PROD_DB_PASSWORD='...'                      # bash
$env:PROD_DB_PASSWORD = '...'                      # PowerShell
set PROD_DB_PASSWORD=...                           # cmd.exe
```

## Command-line flags

| Flag | Default | Applies to | Description |
|---|---|---|---|
| `-config <path>` | `connections.yaml` | normal | Config file. |
| `-env-file <path>` | `.env` beside the config | both | Load `KEY=value` lines into the environment (existing vars win). |
| `-addr <host:port>` | from config / `PORT` / `127.0.0.1:8970` | both | Exact listen address. Overrides `listen` and `PORT`; no fallback to the next port. |
| `-pg-dump <path>` | auto | both | `pg_dump` executable for backups. |
| `-dev` | off | dev | Use scratch databases in Docker instead of the config. |
| `-dev-image <image>` | `postgres:16-alpine` | dev | Postgres image. Match production's major version. |
| `-dev-port <port>` | `55432` | dev | Host port, bound to `127.0.0.1`. |
| `-dev-seed <file>` | | dev | `.sql` or `pg_dump` custom-format file loaded into each scratch DB. |
| `-docker <path>` | auto | both | `docker` executable for clones and dev mode (overrides `docker_path`). |

## Dev-mode configuration (generated)

With `-dev`, the config is generated in memory:

| Setting | Value |
|---|---|
| Databases | `dev` → `app_dev`, `test` → `app_test`, `production` → `app_prod` (protected) |
| DSN | `postgres://postgres:<random>@127.0.0.1:<dev-port>/<db>?sslmode=disable` |
| `history_file` | `ddl_history.dev.jsonl` |
| `backup_dir` | `backups-dev` |
| Timeouts | defaults (`5m`, `30m`) |

## Validation errors

Startup fails, with the file name and a message, if:

- the file can't be read or isn't valid YAML,
- there are no databases, or a database has no `name`, a duplicate `name`, an
  unsupported `driver`, or an empty `dsn`,
- two database names map to the same clone/backup folder name (e.g. `Prod` and `prod`),
- a `clone_images` pattern is malformed,
- `listen` isn't a loopback address and `allow_remote` isn't set,
- a `${VAR}` is not set,
- `run_timeout` or `backup_timeout` is not a valid duration, or `run_timeout` and the deprecated
  `statement_timeout` are both set to different values.
