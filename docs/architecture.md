# Architecture

DDL Runner is a single Go binary: an HTTP server with an embedded single-page UI,
a pool of `database/sql` connections (one pool per configured database), and a
few helpers that shell out to external tools (`pg_dump`, `docker`).

## Component overview

```mermaid
flowchart LR
    subgraph Browser
        UI["web/index.html<br/>(vanilla JS)"]
    end

    subgraph ddlrunner["ddlrunner process"]
        Main["main.go<br/>flags · startup · shutdown"]
        Cfg["config.go<br/>LoadConfig / finalize"]
        Dev["devmode.go<br/>DevEnv"]
        Srv["server.go<br/>HTTP handlers · orchestration"]
        Run["runner.go<br/>RunScript"]
        Split["splitter.go<br/>SplitStatements"]
        Bak["backup.go<br/>Backuper"]
        Hist["history.go<br/>History"]
        Clone["clone.go<br/>Cloner"]
    end

    subgraph External
        DBs[("dev / test / production<br/>databases")]
        PgDump["pg_dump / pg_restore"]
        Docker["docker CLI"]
        Files[("ddl_history.jsonl<br/>backups/")]
    end

    UI -- "JSON over HTTP" --> Srv
    Main --> Cfg
    Main --> Dev
    Main --> Srv
    Dev --> Docker
    Srv --> Run
    Srv --> Split
    Srv --> Bak
    Srv --> Hist
    Srv --> Clone
    Clone --> Bak
    Clone --> Docker
    Run --> Split
    Run -- "database/sql" --> DBs
    Bak --> PgDump --> DBs
    Hist --> Files
    Bak --> Files
```

## Source files and responsibilities

| File | Responsibility | Key types / functions |
|---|---|---|
| `main.go` | Parse flags, build the `Config` (from YAML or dev mode), start the HTTP server, handle `SIGINT`/`SIGTERM` gracefully. All cleanup runs via `defer` inside `run()` so the dev container is removed on any exit path. | `run()` |
| `config.go` | Load and validate `connections.yaml`; apply defaults; expand `${VAR}`; map driver names to `database/sql` drivers and splitter dialects. | `Config`, `DatabaseConfig`, `LoadConfig`, `(*Config).finalize`, `SQLDriver`, `Dialect` |
| `server.go` | HTTP routes; request validation; protected-DB confirmation; the run lock; orchestration of backup → execute → next DB; history recording. | `Server`, `handleExecute`, `runBackups`, `selected` |
| `runner.go` | Execute a split script on one database over a dedicated connection, optionally in a transaction; produce per-statement results. | `RunScript`, `DatabaseResult`, `StatementResult`, `RunOptions` |
| `splitter.go` | Lexer-style splitter that turns a script into statements per dialect. Pure function, no I/O. | `SplitStatements`, `Dialect` |
| `backup.go` | Pre-DDL schema/full dumps into `backup_dir` (via `PgTools`), unique file names, permissions. | `Backuper`, `Dump`, `uniquePath` |
| `devmode.go` | Start, seed, health-check and remove the scratch Postgres container; build a dev `Config`. | `StartDevEnv`, `DevEnv`, `removeStale`, `seed` |
| `docker.go` | Shared helpers for the docker CLI (used by dev mode and clones): finding it, waiting for Postgres in a container, parsing output. | `dockerCLI`, `findDocker`, `waitPostgres` |
| `pgtools.go` | The PostgreSQL client tools: finding the newest `pg_dump` and the matching `pg_restore`, running them with the password in the environment, separating passwords from DSNs. | `PgTools`, `FindPgTools`, `DumpFile`, `RestoreFile`, `splitPassword` |
| `errors.go` | Domain errors (`ErrInvalid`, `ErrNotFound`, `ErrConflict`, `ErrUnavailable`) with user-facing messages; the server maps them to HTTP status codes. | `errorf`, `statusFor` |
| `clone.go` | Clone a configured database into a persistent local container: background build jobs, listing (via Docker labels), replace, removal. | `Cloner`, `Start`, `doBuild`, `List`, `Remove`, `CloneInfo`, `apiError` |
| `history.go` | Append-only JSON-lines audit log; read the newest N entries. | `History`, `HistoryEntry` |
| `dotenv.go` | Load a `.env` file into the environment at startup (existing variables win). | `LoadDotEnv`, `parseDotEnv` |
| `security.go` | Request protection middleware (Host allowlist, cross-origin protection, JSON-only POSTs, security headers), listen-address check, secret-free child environments. | `protect`, `hostAllowed`, `checkListen`, `childEnv` |
| `web/index.html` | The whole UI: HTML, CSS and JS in one file, embedded with `//go:embed web`. No build step, no framework. | |

Everything is in package `main`. The codebase is small (a few thousand lines in a dozen
single-purpose files), and a flat layout keeps it easy to read. See [design.md](design.md#flat-package-main).

## Startup sequence

```mermaid
sequenceDiagram
    participant M as main.run()
    participant C as config / devmode
    participant S as Server
    participant H as http.Server

    M->>M: parse flags, signal.NotifyContext(SIGINT, SIGTERM)
    M->>M: LoadDotEnv(.env beside config, or -env-file)
    alt -dev
        M->>C: StartDevEnv(ctx, opts)
        C->>C: docker info · removeStale · docker run
        C->>C: waitReady (TCP ping) · CREATE DATABASE ×3 · seed
        C-->>M: DevEnv + Config  (defer DevEnv.Stop)
    else normal
        M->>C: LoadConfig(path) → finalize()
    end
    M->>S: NewServer(cfg): sql.Open per DB (lazy), NewBackuper (find pg_dump)
    M->>H: Serve on a listener bound before NewServer (PORT / next free port, see listen.go)
    M->>M: wait for serve error or signal
    M->>H: Shutdown: waits (no deadline) for an in-flight run and clone builds; 2nd Ctrl+C force-quits
    M->>M: deferred: srv.Close, DevEnv.Stop
```

`sql.Open` does not connect. Connections are made on first use (ping or run),
so DDL Runner starts even if a database is down. The UI's connection dots show
which are reachable.

## Request lifecycle: `POST /api/execute`

```mermaid
sequenceDiagram
    participant B as Browser
    participant S as handleExecute
    participant K as Backuper
    participant R as RunScript
    participant D as Database
    participant L as History

    B->>S: {sql, databases, transaction, dry_run, backup_*, confirmations}
    S->>S: validate · protected DBs need confirmation (unless dry run)
    S->>S: runMu.TryLock() (409 if busy)
    S->>S: ctx = WithoutCancel(request ctx)
    loop each selected DB, in config order
        alt an earlier DB failed and !continue_on_error
            S->>S: result = skipped
        else
            opt backups requested and not dry run
                S->>K: Dump(schema) / Dump(full)
                K->>D: pg_dump
                K-->>S: BackupResult (failure ⇒ DB marked failed, DDL not run)
            end
            S->>R: RunScript(ctx with run_timeout)
            R->>R: SplitStatements(sql, dialect)
            R->>D: db.Conn() · [BEGIN] · Exec each stmt · COMMIT / ROLLBACK
            R-->>S: DatabaseResult
        end
    end
    S->>L: Append(HistoryEntry)
    S-->>B: []DatabaseResult
```

Details:

- **Ordering** comes from `connections.yaml`, not from the order of names in the request
  (`Server.selected`).
- **Run lock:** `sync.Mutex.TryLock` allows one execution per process. A concurrent request gets
  HTTP 409 instead of queueing.
- **Detached context:** the run uses `context.WithoutCancel(r.Context())`, so closing the browser
  tab mid-run does not abort DDL half-way. Each database gets its own `run_timeout`, and
  each dump its own `backup_timeout`.
- **Dedicated connection:** `RunScript` takes one `*sql.Conn` for the whole script, so session
  state (`SET search_path`, `USE db`, temp tables) persists across statements, with or without a transaction.
- **Status values:** `success`, `failed`, `rolled_back` (dry run succeeded), `skipped`.
  Statement status values: `ok`, `error`, `not_run`.

## Other endpoints

| Endpoint | Behaviour |
|---|---|
| `GET /` | Serves the embedded `web/` directory. |
| `GET /api/info` | Backup availability, `pg_dump` path, backup dir, dev-mode description. |
| `GET /api/databases` | Configured databases (name, driver, protected, description). **DSNs are never serialised** (`json:"-"`). |
| `GET /api/databases/{name}/ping` | `PingContext` with a 5 s timeout. |
| `POST /api/split` | Runs the splitter for each selected database's dialect. No database access. |
| `POST /api/dumps` | On-demand `pg_dump` of one database via the same `dump` seam as pre-DDL backups. Validates, checks the protected confirmation, takes `dumpMu`, writes `started`/`finished` history (`kind: dump`), detached from the request. |
| `GET /api/history` | Newest 100 history entries, newest first. |
| `GET/POST /api/clones`, `DELETE /api/clones/{name}` | List, start (async, `202`) and remove clones. See below. |

Full reference: [api.md](api.md).

## Clone lifecycle

```mermaid
sequenceDiagram
    participant B as Browser
    participant C as Cloner
    participant S as Source DB
    participant D as docker
    participant R as pg_restore (local)

    B->>C: POST /api/clones {source, mode, replace}
    C->>D: find ddlrunner-clone-<src> (exists? labelled?) · remove stale -building
    C-->>B: 202 {status: creating}
    Note over C: background goroutine (build)
    C->>S: SELECT server_version_num → image postgres:<major>-alpine
    C->>S: pg_dump --format=custom [--schema-only] → temp file
    C->>D: run -d --name …-building --label ddlrunner.clone=<src> --restart unless-stopped -p 127.0.0.1::5432
    C->>D: port → host port · waitPostgres · CREATE DATABASE
    C->>R: pg_restore --no-owner --no-privileges [--jobs=4] → container
    C->>D: rm -f -v old clone (if replacing) · rename …-building → ddlrunner-clone-<src>
    loop every 2 s while creating
        B->>C: GET /api/clones (docker ps/inspect by label + in-memory jobs)
    end
```

Design points:

- **State lives in Docker**, not in DDL Runner. Clones are found by label, and connection details
  (port, password from `POSTGRES_PASSWORD`, database from a label) are read back with
  `docker inspect`, so clones survive DDL Runner restarts. Only in-progress/failed jobs and
  restore warnings are held in memory.
- **Build-then-rename** makes completion atomic: a container is only called
  `ddlrunner-clone-<src>` once it's fully restored. A leftover `-building` container means the
  build was interrupted.
- **Local `pg_dump` and `pg_restore` from the same directory**, so the archive format always
  matches. Restoring with the container's own (older) `pg_restore` could reject archives
  written by a newer `pg_dump`.
- Clone builds run **outside** the DDL run lock; they only read from the source.

## Dependencies between components

```
main ──► Config (LoadConfig | StartDevEnv) ──► NewServer(cfg, ServerOptions)
                                                  ├── PgTools (pg_dump / pg_restore)
                                                  ├── Backuper ──► PgTools
                                                  ├── Cloner ───► PgTools, dockerCLI, History
                                                  ├── History
                                                  └── run = RunScript, dump = Backuper.Dump   (test seams)
```

Domain code returns `errorf(ErrInvalid|ErrNotFound|ErrConflict|ErrUnavailable, …)`; only `server.go`
knows about HTTP status codes (`writeErr` / `statusFor`).

## Concurrency model

| Shared state | Protection |
|---|---|
| `*sql.DB` pools | Safe for concurrent use; `SetMaxOpenConns(4)`, idle connections closed after 5 min. Pings can run during an execution. |
| DDL executions | `Server.runMu` (`TryLock`). One at a time per process. **Not** coordinated across multiple processes or machines. |
| On-demand dumps | `Server.dumpMu` (`TryLock` → `409`). One at a time; independent of `runMu` and clones. Counted by `Busy()`. |
| History file | `History.mu` serialises append and read within the process. |
| Clone jobs | `Cloner.mu` guards the in-memory job map; one build per source at a time (`409` otherwise). Builds run in their own goroutines, independent of DDL runs. |
| Config | Read-only after startup. |

## Data on disk

| Path | Written by | Format | Notes |
|---|---|---|---|
| `connections.yaml` | you | YAML | Git-ignored. Contains connection details. |
| `.env` | you | `KEY=value` lines | Git-ignored. Plaintext secrets; read once at startup. |
| `ddl_history.jsonl` | `History.Append` | One JSON object per line | Mode `0600`. Never rotated or truncated. |
| `backups/<db>/<stamp>_<db>_schema.sql` | `Backuper.Dump` | Plain SQL | Directory mode `0700`. |
| `backups/<db>/<stamp>_<db>_full.dump` | `Backuper.Dump` | `pg_dump` custom format | Restore with `pg_restore`. |
| `ddl_history.dev.jsonl`, `backups-dev/` | same, in dev mode | | Kept separate from real audit data. |

All relative paths resolve against the **process working directory**.

## External processes

| Tool | Used for | How it's invoked |
|---|---|---|
| `pg_dump` | Pre-DDL backups | `exec.CommandContext`, args `--schema-only --format=plain` or `--format=custom`, `--file=… --dbname=<DSN without password>`; env `PGPASSWORD`, `PGCONNECT_TIMEOUT=10`. stderr captured for error messages. |
| `pg_restore` | Clones | From the same directory as `pg_dump`; `--no-owner --no-privileges [--jobs=4] --dbname=<clone DSN> <file>`, password via `PGPASSWORD`. |
| `docker` (clones) | Clones | `ps --filter label=ddlrunner.clone`, `inspect`, `run -d --restart unless-stopped --label … -p 127.0.0.1::5432`, `port`, `rename`, `rm -f -v` (labelled containers only). |
| `docker` | Dev mode | `info`, `ps`, `rm -f` (labelled containers only), `run -d --rm --label ddlrunner.dev=1 -p 127.0.0.1:<port>:5432`, `inspect`, `logs`, `exec -i … psql/pg_restore` (seed via stdin), `stop`. |

## Dependencies

| Module | Purpose |
|---|---|
| `github.com/jackc/pgx/v5` (stdlib adapter, driver name `pgx`) | PostgreSQL |
| `github.com/go-sql-driver/mysql` | MySQL / MariaDB |
| `github.com/microsoft/go-mssqldb` (driver name `sqlserver`) | SQL Server |
| `gopkg.in/yaml.v3` | Config parsing |

The HTTP layer is the standard library (`net/http` with Go 1.22+ method/path patterns).
The UI uses no external JS or CSS.
