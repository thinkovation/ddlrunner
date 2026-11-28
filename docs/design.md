# Design

This document explains *why* DDL Runner works the way it does. For *how* it's
put together, see [architecture.md](architecture.md).

## Goals

1. **Keep dev, test and production schemas in sync** by applying the same DDL script to each.
2. **Make the dangerous path hard to take by accident.** Production should only change
   deliberately, after the same script has worked on dev and test.
3. **Make it obvious what happened.** Per-database, per-statement results, plus a durable audit log.
4. **Stay small and dependency-light.** One binary, one config file, no build step for the UI.

## Non-goals

- **Schema diffing / migration generation.** DDL Runner applies scripts you write. It does not
  compare schemas or generate DDL. (Schema dumps make manual diffing easy; see
  [operations.md](operations.md#comparing-schemas-between-environments).)
- **Migration version tracking** (à la Flyway/Liquibase/goose). There is no
  `schema_migrations` table; the history log is an audit trail, not a source of truth.
- **Multi-user access control.** It's a local operator tool, not a shared service.

## Key decisions

### Sequential execution in config order, stop on failure

Databases run one at a time in the order they appear in `connections.yaml`, never in
parallel, and never in the order the client happened to send. If one fails, the rest
are skipped unless *Continue on error* is ticked.

*Why:* this turns dev and test into canaries for production. With production listed
last, a script that fails anywhere earlier can't reach it. Parallel execution would be
faster but would defeat this; for DDL, speed matters less than safety.

### Protected databases need a typed confirmation, enforced server-side

A `protected: true` database requires its name in the request's `confirmations` array
for any non-dry run. The UI collects this with a "type the name" prompt.

*Why:* a checkbox or "Are you sure?" dialog gets clicked through by habit. Typing
"production" doesn't. Enforcing it in the server (`handleExecute`) means a buggy
or scripted client can't bypass it. Dry runs are exempt because they change nothing.

### Client-side statement splitting

Scripts are split into individual statements in Go (`splitter.go`) rather than sent
to the database as one blob.

*Why:*
- **Per-statement results.** The UI can show exactly which statement failed and which ones
  already ran, which matters most in autocommit mode.
- **Driver portability.** MySQL's driver rejects multi-statement strings unless
  `multiStatements=true`; SQL Server's `GO` is a client-side convention that the server
  doesn't understand. Splitting ourselves gives consistent behaviour.
- **Preview.** Users can see the split before running anything.

The splitter is a small hand-written lexer that understands string literals, quoted
identifiers, comments, Postgres dollar quoting and `E''` strings, MySQL `DELIMITER`, and
SQL Server `GO`. It does not parse SQL grammar. See [statement-splitting.md](statement-splitting.md).

### One dedicated connection per database per run

`RunScript` grabs a single `*sql.Conn` from the pool and runs every statement on it.

*Why:* session-level state (`SET search_path`, `SET lock_timeout`, `USE otherdb`,
temporary tables) must persist from one statement to the next. Using the pool directly
could put consecutive statements on different connections.

### Transactions are optional; dry run = transaction + rollback

*Transaction* wraps one database's statements in `BEGIN … COMMIT`. *Dry run* does the same
but always rolls back.

*Why:* Postgres and SQL Server support transactional DDL, which gives all-or-nothing
behaviour per database and lets a dry run validate a script against the *real* schema
without side effects. Some DDL can't run in a transaction (e.g. Postgres
`CREATE INDEX CONCURRENTLY`, `ALTER TYPE … ADD VALUE` on older versions,
`VACUUM`), so transactions can be turned off.

MySQL implicitly commits DDL, so transactions don't protect anything there. DDL Runner
says so in a warning, and **refuses** dry runs on MySQL instead of pretending they're safe.

### Runs are detached from the HTTP request

The execute handler uses `context.WithoutCancel(r.Context())` plus explicit per-database
timeouts.

*Why:* if the browser tab closes mid-run, cancelling the context would abort whatever
statement was running, potentially leaving one database changed and the rest not, at
an unpredictable point. A run always finishes (or times out) and is always written to history.

### One run at a time (`TryLock`, not a queue)

*Why:* two overlapping DDL runs against the same databases are almost always a mistake
(double-click, two tabs). Rejecting the second with HTTP 409 is clearer than silently
queueing it to run after the first.

### Pre-DDL backups via `pg_dump`, and a failed backup blocks the DDL

*Why `pg_dump`:* it's the reference implementation of a correct Postgres dump.
Reimplementing it in Go (all object types, dependency ordering, data) would be large and
error-prone. The cost is an external dependency and the version constraint
(`pg_dump` ≥ server major version).

*Why schema as plain SQL but full as custom format:* the schema dump is meant to be
**read and diffed**; the full dump is meant to be **restored** (compressed, selective
restore with `pg_restore`).

*Why block DDL on backup failure:* if you asked for a backup, you're relying on it. Changing
the database without one would be a silent downgrade of the safety you asked for.

*Why `PGPASSWORD` instead of a password in the DSN argument:* command-line arguments are
visible to other users via the process list; the environment of another user's process is not.

### Dev mode uses real Postgres in Docker, with a label as the ownership marker

*Why Docker:* rehearsing DDL is only meaningful against the same engine and version as
production. Embedded or in-memory substitutes behave differently.

*Why a label check before removal:* dev mode deletes its container on startup (to recover
from crashes) and on shutdown. Removing by **name** alone could delete someone else's
container that happens to be called `ddlrunner-dev`. The `ddlrunner.dev=1` label proves
ownership; without it, DDL Runner refuses to continue.

*Why ignore `connections.yaml` in dev mode:* so a mistake in dev mode can never touch a real
database. Dev mode also writes to separate history and backup locations.

*Why seed through the container's `psql` / `pg_restore`:* plain `pg_dump` output contains psql
meta-commands and `COPY … FROM stdin` blocks that can't be executed over a driver connection.
Using the container's own tools also guarantees a version match. Seed errors (typically
missing roles referenced by `OWNER TO`) are warnings, not fatal: scratch databases are
for rehearsal, and failing hard on role mismatches would make seeding from production
dumps impractical.

### Clone to container: persistent, labelled, built then renamed

*Why a separate feature from dev mode:* dev mode is a throwaway rehearsal environment that
replaces the configured databases. A clone is a long-lived copy of **one real database** for
your application and tools, created while you keep working with the real configuration.

*Why state lives in Docker:* labels plus `docker inspect` give the source, mode, database,
port and password, so clones survive DDL Runner restarts without a state file to corrupt or
get out of sync.

*Why build under a temporary name and rename:* a clone should never look usable before it's
fully restored. If DDL Runner dies mid-build, the leftover is visibly `-building` and shown as
*interrupted*. When replacing, the old clone stays usable until the new one is complete. The swap itself
moves the old clone aside (`…-old`), renames the new one into place, and only then deletes the old one;
if the rename fails, the old clone is renamed back, so a failure never loses both. Database names ending
in `-building` or `-old` are rejected so they can't collide with these temporary names.

### Shutdown waits for work in progress

*Why:* stopping in the middle of a DDL script is worse than waiting for it. Ctrl+C stops new requests and
waits, with no deadline, for a running execution or clone build (each still bounded by its own timeout). A
second Ctrl+C restores the default signal behaviour and quits immediately, as an escape hatch.

*Why the image follows the source's version:* restoring into an older server can fail,
and testing against a different major version isn't representative.

*Why local `pg_dump` + local `pg_restore`:* the dump uses the same network path as the app
(VPNs, SSH tunnels, `localhost` DSNs, all of which would mean something different inside a
container), and using both tools from one installation avoids archive-version mismatches.

*Why `--no-owner --no-privileges`:* production roles don't exist locally; the clone's
superuser owns everything.

*Why clones aren't DDL targets (yet):* keeping the Run tab's target list static keeps the
ordering and confirmation rules simple. Rehearsing DDL is what dev mode is for.

*Why `rm -v`:* the Postgres image stores data in an anonymous volume; without `-v`, removing a
full clone would leave its data behind on disk.

### Reject transaction-control statements, and verify the transaction is still open

*Why:* in transaction and dry-run modes, DDL Runner wraps the script in its own transaction. A `COMMIT`
in the script would end it, so every later statement would autocommit and a "dry run" would make real
changes, even skipping the protected-database confirmation, since dry runs don't need one. So such
statements are rejected before anything runs (with a clear message), and, in case the lexical check
ever misses one, the runner asks the server after each statement whether the transaction is still open.

### Audit before acting

*Why:* history used to be written when a run finished, so a crash or kill mid-run left no trace of
what had been attempted. Executions and clones now write a `started` record first and a `finished`
record at the end; a lone `started` record is shown as *interrupted*.

### `${VAR}` only, not `$VAR`

*Why:* passwords often contain `$`. `os.ExpandEnv` would treat `pa$word` as `pa` + `$word`.
Supporting only the braced form avoids that. Missing variables are a startup error, not an
empty string, so you never end up connecting with a blank password.

### `.env` support: small, strict, and the environment wins

*Why load `.env` at all:* passwords stay env-var based (no keychain dependency), but you don't
need to export them in every shell or leave them in a shell profile.

*Why real environment variables take precedence:* it's the common dotenv convention, and it lets
you override one value for a single run (`PROD_DB_PASSWORD=… ddlrunner`) without editing the file.

*Why no interpolation:* `$VAR` expansion inside `.env` would mangle passwords containing `$`,
the same reason the config only expands `${VAR}`.

*Why fail on malformed lines:* silently skipping a line would surface later as a confusing
"variable not set" or authentication error.

*Why a hand-written parser:* about 100 lines of stdlib code versus another dependency in a binary
that holds production credentials.

*Why next to the config file:* the two are used together, so `-config C:\ops\connections.yaml`
finds `C:\ops\.env` regardless of the working directory.

### Embedded single-file UI, no framework

*Why:* the UI is a form and a results list. A framework would add a build pipeline,
`node_modules`, and supply-chain surface to a tool that has production DDL access.
`go:embed` keeps deployment to a single binary.

### Flat `package main`

*Why:* a few thousand lines across a dozen files, each with one job (`server.go` HTTP,
`runner.go` execution, `splitter.go` lexing, `pgtools.go` / `docker.go` external tools, `clone.go`,
`devmode.go`, `security.go`, …). Splitting into packages would add exported-API ceremony with no
reuse benefit, and a single binary keeps `go install …/ddlrunner@latest` short.

The cost of a flat package is that nothing stops one file reaching into another's private state, so
the code keeps to explicit seams instead: `PgTools` owns the PostgreSQL client tools, `Backuper` and
`Cloner` only use its methods, domain errors (`errors.go`) carry no HTTP status codes, and the server
takes its dependencies through `NewServer(cfg, ServerOptions)` plus two test seams (`run`, `dump`).
If a part ever needs to be reused, `splitter.go` is the natural first candidate for an `internal/`
package: it's pure and fully tested.

### Multiple drivers, Postgres-first

DDL Runner was written without knowing the target engine, so execution supports
Postgres, MySQL/MariaDB and SQL Server through `database/sql`. Backups and dev mode were
later built for **PostgreSQL only**, because that's what the project actually uses.
Postgres is the only engine tested end to end (see [testing.md](testing.md)).

## Security model

**Threat model:** DDL Runner holds credentials that can alter production. Anyone who can
send it an HTTP request can run arbitrary SQL with those credentials.

| Control | Detail |
|---|---|
| Network exposure | Listens on `127.0.0.1`; non-loopback addresses are **refused** unless `allow_remote: true`. There is **no authentication**, so remote use requires an authenticating reverse proxy/VPN. |
| Malicious web pages (CSRF) | Go's `http.CrossOriginProtection` rejects cross-origin state-changing requests (`Sec-Fetch-Site` / `Origin`), and `POST` bodies must be `application/json`, which a cross-site page can't send without a CORS preflight that is never approved. |
| DNS rebinding | Every request's `Host` must be `localhost`/`127.0.0.1`/`::1`, the listen host, or an `allowed_hosts` entry, so an attacker's domain re-pointed at 127.0.0.1 is rejected. |
| Framing / content injection | `Content-Security-Policy` (`default-src 'none'`, own-origin scripts/styles/fetches only, `frame-ancestors 'none'`), `X-Frame-Options: DENY`, `nosniff`. `'unsafe-inline'` remains because the UI is one file with inline script. |
| Dry runs / transactions bypassed by the script | Transaction-control statements are rejected up front in transaction/dry-run mode, and the runner verifies after every statement that its transaction is still open (Postgres `TxStatus`, SQL Server `@@TRANCOUNT`). |
| Clones as an exfiltration path | Clone images must be official `postgres:*` or match `clone_images`; cloning a protected database needs a typed confirmation; clones are audited. |
| Credentials at rest | `${VAR}` expansion keeps passwords out of the config file. Values come from the environment or a plaintext `.env` (protect it with file permissions). `connections.yaml` and `.env` are git-ignored. |
| Credentials in transit to the UI | `DatabaseConfig.DSN` is tagged `json:"-"`; DSNs never reach the browser. |
| Clones | Bound to 127.0.0.1 with a random password; full clones contain production data on the local disk (UI warns). Copying is logged to stderr but **not** to the history log. |
| Credentials in process args and environments | `pg_dump` / `pg_restore` get the password via `PGPASSWORD`; if it can't be separated from the DSN reliably, the dump fails rather than putting it on the command line. Docker gets clone/dev passwords via its environment (`-e POSTGRES_PASSWORD` without a value). Variables loaded from `.env` or referenced as `${VAR}` are stripped from every child process's environment. |
| Accidental production changes | Config ordering + stop-on-failure + typed confirmation (server-enforced) + red Run button + dry run. |
| Audit | Every execution is appended to the history log (mode `0600`) with SQL, options, outcome, client address and backup files. |
| Request size | Bodies are capped at 10 MiB. |
| XSS | All values rendered in the UI go through an HTML-escaping helper (`esc`). History "load into editor" references entries by index rather than inlining SQL into attributes. |

## Known limitations

- **No authentication.** Fine for a localhost tool (browser-based attacks are blocked, see the
  security model). Put an authenticating proxy in front before exposing it on a network.
- **Dry runs aren't side-effect free:** they take the same locks as a real run for the length of the
  script, and a few things can't be rolled back (sequence increments, `dblink`/foreign-data writes,
  `pg_terminate_backend`).
- **Single-process lock.** Two DDL Runner instances (or someone running `psql` at the same
  time) are not coordinated.
- **MySQL:** DDL auto-commits, so there's no rollback and no dry run. Note also that MySQL
  requires whitespace after `--` for a comment, while the splitter treats `--` as a comment
  regardless.
- **SQL Server:** `GO n` (repeat count) is not supported. Only a bare `GO` line is a separator.
  Backups and dev mode are not available.
- **Splitter is not a parser.** Exotic syntax (e.g. Postgres `BEGIN ATOMIC … END` SQL-standard
  function bodies, which contain `;` outside dollar quotes) will be split incorrectly. Use
  *Preview statements* and wrap such bodies in `$$`.
- **Mixed engines:** one script is sent to all selected databases. A script written for one
  dialect will usually fail on another.
- **History grows forever** and `/api/history` reads the whole file. Fine for thousands of
  entries; rotate manually if it gets large.
- **Backups are never pruned**, and full dumps can be large and slow on big databases.
- **Clones:** Postgres only; not recorded in the history log; a clone's restore warnings are only
  remembered by the DDL Runner process that built it; temp dump files can be left in the OS temp
  directory if DDL Runner is killed mid-clone; clones aren't selectable as DDL targets.
- **No migration tracking:** nothing stops you running the same script twice. Write
  idempotent DDL (`IF NOT EXISTS`, `IF EXISTS`) where you can.

## Possible future work

- Built-in authentication (e.g. OIDC), for shared deployments.
- Move the UI's script to a separate file so the CSP can drop `'unsafe-inline'`.
- Schema diff view between two databases (using the schema dumps).
- Backup retention policy (keep N per database, or max age).
- Optional `schema_migrations` tracking to prevent re-running a script.
- Streaming progress (SSE) for long-running scripts.
- Backups for MySQL (`mysqldump`) if the project ever needs them.
- Clones as optional DDL targets (run a script on a clone before dev/test/prod).
- Data masking/anonymisation hook for full clones of production.
