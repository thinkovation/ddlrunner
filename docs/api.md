# HTTP API reference

The web UI is a thin client over this JSON API. You can script against it too, e.g.
with `curl` from CI on the same host. **The API has no authentication.** See
[design.md](design.md#security-model).

- Base URL: `http://127.0.0.1:8970` (see `listen` / `PORT` / `-addr`; if the port was busy at startup the log shows the one actually used)
- Request bodies: JSON, max **10 MiB**
- Errors: non-2xx status with body `{"error": "message"}` (`400` invalid request, `404` not found,
  `409` conflict, `503` a required tool is unavailable)

**Request protection** (applies to every endpoint):

| Status | When |
|---|---|
| `403` | `Host` header isn't `localhost` / `127.0.0.1` / `::1` / the listen host / an `allowed_hosts` entry (DNS-rebinding defence). |
| `403` | A state-changing request (`POST`, `DELETE`) comes from another origin (`Sec-Fetch-Site: cross-site`/`same-site`, or a mismatching `Origin`). |
| `415` | A `POST` body isn't `Content-Type: application/json`. |

Scripted clients (curl, CI) are unaffected as long as they send `Content-Type: application/json` and
target `127.0.0.1`/`localhost`. Responses carry `Content-Security-Policy`, `X-Frame-Options: DENY`,
`X-Content-Type-Options: nosniff` and `Cache-Control: no-store`.

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/` | Web UI (embedded static files) |
| `GET` | `/api/info` | Server capabilities (backups, dev mode) |
| `GET` | `/api/databases` | Configured databases |
| `GET` | `/api/databases/{name}/ping` | Connectivity check |
| `POST` | `/api/split` | Preview statement splitting |
| `POST` | `/api/execute` | Run a script |
| `POST` | `/api/dumps` | Dump one database now (no DDL) |
| `GET` | `/api/history` | Recent executions, dumps and clone actions |
| `GET` | `/api/clones` | Local clone containers and clone jobs |
| `POST` | `/api/clones` | Start cloning a database into a container |
| `DELETE` | `/api/clones/{name}` | Remove a clone (or dismiss a failed job) |

---

## `GET /api/info`

```json
{
  "backup_available": true,
  "backup_tool": "C:\\Program Files\\PostgreSQL\\16\\bin\\pg_dump.exe",
  "backup_dir": "/opt/ddlrunner/backups",
  "backup_error": "only present when backup_available is false",
  "clone_images": ["postgis/postgis:*"],
  "clone_available": true,
  "clone_error": "only present when clone_available is false",
  "dev_mode": "Scratch databases in Docker container \"ddlrunner-dev\" (postgres:16-alpine) on 127.0.0.1:55432"
}
```

`dev_mode` is an empty string outside dev mode.

## `GET /api/databases`

Databases in **execution order**. Connection strings are never included.

```json
[
  {"name": "dev",        "driver": "postgres",   "dialect": "postgres", "protected": false, "description": "Development"},
  {"name": "test",       "driver": "postgresql", "dialect": "postgres", "protected": false},
  {"name": "production", "driver": "postgres",   "dialect": "postgres", "protected": true,  "description": "Production"}
]
```

`driver` is echoed as written in the config; `dialect` is the normalised form
(`postgres`, `mysql` or `sqlserver`) and is what clients should branch on.

## `GET /api/databases/{name}/ping`

Opens (or reuses) a connection and pings with a 5-second timeout. Always `200` for a
known database; check `ok`.

```json
{"ok": true, "latency_ms": 12}
{"ok": false, "latency_ms": 2003, "error": "failed to connect to ..."}
```

`404` if the name is unknown.

## `POST /api/split`

Shows how the script will be split for each selected database's dialect. Does not touch
any database.

Request (same shape as execute; only `sql` and `databases` are used):

```json
{"sql": "CREATE TABLE a(id int); CREATE INDEX ON a(id);", "databases": ["dev", "production"]}
```

Response (databases in execution order):

```json
[
  {"database": "dev",        "statements": ["CREATE TABLE a(id int)", "CREATE INDEX ON a(id)"]},
  {"database": "production", "statements": ["CREATE TABLE a(id int)", "CREATE INDEX ON a(id)"]}
]
```

## `POST /api/execute`

Runs the script against the selected databases, sequentially, in **config order**.

### Request

| Field | Type | Default | Description |
|---|---|---|---|
| `sql` | string | *(required, non-blank)* | The script. |
| `databases` | string[] | *(required, ≥1)* | Names of target databases. Order is ignored. |
| `transaction` | bool | `false` | Wrap each database's statements in one transaction. |
| `dry_run` | bool | `false` | Execute in a transaction and always roll back. Skips backups and confirmations. Not supported on MySQL (that database is reported `skipped`). |
| `continue_on_error` | bool | `false` | Keep going to later databases after a failure. |
| `backup_schema` | bool | `false` | `pg_dump --schema-only` each database just before its DDL. |
| `backup_full` | bool | `false` | Full `pg_dump` (custom format) each database just before its DDL. |
| `confirmations` | string[] | `[]` | Must contain the name of **every selected protected database** for a non-dry run. |

With `transaction` or `dry_run`, the script must not contain transaction-control statements
(`BEGIN`, `START TRANSACTION`, `COMMIT`, `END`, `ROLLBACK` (except `ROLLBACK TO SAVEPOINT`), `ABORT`,
`PREPARE TRANSACTION`; on SQL Server also `BEGIN TRAN`, `COMMIT`, `ROLLBACK` anywhere in a batch other than a
procedure/function/trigger definition). Such a request is rejected with `400` before anything runs. As a
backstop, the runner also checks after every statement that its transaction is still open, and stops if not.

```bash
curl -s -X POST http://127.0.0.1:8970/api/execute \
  -H 'Content-Type: application/json' \
  -d '{
        "sql": "ALTER TABLE customers ADD COLUMN tier text;",
        "databases": ["dev", "test", "production"],
        "transaction": true,
        "backup_schema": true,
        "confirmations": ["production"]
      }'
```

### Response `200`

An array of results, one per selected database, in execution order:

```json
[
  {
    "database": "dev",
    "driver": "postgres",
    "status": "success",
    "statements": [
      {"sql": "ALTER TABLE customers ADD COLUMN tier text", "status": "ok", "duration_ms": 4}
    ],
    "backups": [
      {"kind": "schema", "file": "/opt/ddlrunner/backups/dev/20261126-080400_dev_schema.sql",
       "size_bytes": 1720, "duration_ms": 180}
    ],
    "duration_ms": 9
  },
  {
    "database": "test",
    "driver": "postgres",
    "status": "failed",
    "error": "statement 1 failed: ERROR: column \"tier\" of relation \"customers\" already exists (SQLSTATE 42701)",
    "notes": ["transaction rolled back"],
    "statements": [
      {"sql": "ALTER TABLE customers ADD COLUMN tier text", "status": "error",
       "error": "ERROR: column \"tier\" ... (SQLSTATE 42701)", "duration_ms": 2}
    ],
    "backups": [ ... ],
    "duration_ms": 6
  },
  {
    "database": "production",
    "driver": "postgres",
    "status": "skipped",
    "error": "not run because test failed",
    "statements": [
      {"sql": "ALTER TABLE customers ADD COLUMN tier text", "status": "not_run", "duration_ms": 0}
    ],
    "duration_ms": 0
  }
]
```

A `200` means the run was *carried out*, **not** that it succeeded. Check each `status`.

**Database `status`**

| Value | Meaning |
|---|---|
| `success` | All statements ran and (if applicable) committed. |
| `failed` | A statement, connection, commit or **backup** failed. See `error` and `notes`. |
| `rolled_back` | Dry run: every statement succeeded and was rolled back. |
| `skipped` | Not attempted: an earlier database failed, or dry run on MySQL. See `error`. |

**Statement `status`:** `ok`, `error`, `not_run`.

**`notes`** carry important warnings, e.g. `"2 statement(s) before the failure were already applied (autocommit mode)"` or the MySQL implicit-commit warning.

**`backups[]`:** `kind` (`schema` | `full`), `file` (absolute path), `size_bytes`, `duration_ms`, or `error`.
If a backup fails, the database's `status` is `failed`, its `error` starts with
`backup failed, DDL not run:`, and none of its statements run.

### Errors

| Status | When |
|---|---|
| `400` | Invalid JSON, blank `sql`, no `databases`, unknown database name, or a protected database selected without confirmation (`"database production is protected: confirmation required"`). |
| `409` | Another execution is in progress (`"another execution is already in progress"`). |

The run is **not** cancelled if the client disconnects; it completes and is recorded in history.

## `GET /api/history`

The newest **100** activity entries, newest first. `kind` is `execute`, `dump`, `clone` or `clone_remove`.
Executions, dumps and clones are written twice with the same `id` (`event: "started"` before anything happens,
`"finished"` at the end); this endpoint merges each pair. An entry that only ever started (DDL Runner was
killed or crashed) has `"interrupted": true`, and for executions only `databases` (the targets) is known.

```json
[
  {
    "id": "3f9c2a1b7d4e6f80",
    "kind": "execute",
    "event": "finished",
    "time": "2026-11-26T08:04:00.123Z",
    "remote_addr": "127.0.0.1:51234",
    "databases": ["dev", "test", "production"],
    "sql": "ALTER TABLE customers ADD COLUMN tier text;",
    "dry_run": false,
    "transaction": true,
    "results": [
      {"database": "dev", "status": "success",
       "backups": [{"kind": "schema", "file": "...", "size_bytes": 1720, "duration_ms": 180}]},
      {"database": "test", "status": "failed", "error": "statement 1 failed: ..."},
      {"database": "production", "status": "skipped", "error": "not run because test failed"}
    ]
  }
]
```

A clone entry:

```json
{"id": "…", "kind": "clone", "event": "finished", "time": "…", "remote_addr": "127.0.0.1:51240",
 "clone": {"source": "production", "mode": "full", "image": "postgres:17-alpine",
           "container": "ddlrunner-clone-production", "status": "ready"}}
```

A dump entry (`dump_kind` is `schema` or `full`; `results` has one entry with `status` `success` or `failed`):

```json
{"id": "…", "kind": "dump", "event": "finished", "time": "…", "remote_addr": "127.0.0.1:51250",
 "databases": ["production"], "dump_kind": "full",
 "results": [{"database": "production", "status": "success",
              "backups": [{"kind": "full", "file": "…", "size_bytes": 5123456, "duration_ms": 4100}]}]}
```

The underlying records are stored one per line in `history_file`. Entries written by older versions
(no `id`/`kind`) are treated as finished executions.

---

## `POST /api/dumps`

Runs `pg_dump` on one database **now**, with no DDL, and waits for it to finish. The file is written to
`backup_dir` exactly like a pre-DDL backup (same names and formats).

```json
{"database": "production", "kind": "full", "confirmation": "production"}
```

| Field | Description |
|---|---|
| `database` | A configured **Postgres** database. |
| `kind` | `schema` (plain SQL, schema only) or `full` (custom format, schema + data). |
| `confirmation` | Required for protected databases: the database's name. |

### Response `200`

Returned whether or not `pg_dump` succeeded; check `error`.

```json
{"database": "production", "kind": "full", "file": "/srv/ddlrunner/backups/production/20261129-101500_production_full.dump",
 "size_bytes": 5123456, "duration_ms": 4100}
```

```json
{"database": "dev", "kind": "schema", "duration_ms": 35, "error": "pg_dump failed: …"}
```

### Errors

| Status | When |
|---|---|
| `400` | Invalid JSON, unknown database, `kind` not `schema`/`full`, a non-Postgres database, or a protected database without `confirmation` (`"database production is protected: confirmation required"`). |
| `409` | Another dump is in progress (`"another dump is already in progress"`). Dumps don't block DDL runs or clones. |

The dump is **not** cancelled if the client disconnects; it's bounded by `backup_timeout` and recorded in history.

```bash
curl -s -X POST http://127.0.0.1:8970/api/dumps -H 'Content-Type: application/json' \
  -d '{"database":"dev","kind":"schema"}'
```

---

## `POST /api/clones`

Starts building a clone **in the background** and returns immediately. Poll
`GET /api/clones` for progress.

| Field | Type | Default | Description |
|---|---|---|---|
| `source` | string | *(required)* | Name of a configured **postgres** database. |
| `mode` | string | *(required)* | `"schema"` (schema only) or `"full"` (schema + data). |
| `image` | string | auto | Docker image. Default `postgres:<source major>-alpine`, from `server_version_num`. |
| `replace` | bool | `false` | Replace an existing clone of the same source. The old one is removed only after the new one is ready. |
| `confirmation` | string | | Must equal `source` when the source database is **protected**. |

`image`, if given, must be an official `postgres:<version>[-alpine]` image or match a `clone_images` pattern.

```bash
curl -s -X POST http://127.0.0.1:8970/api/clones -H 'Content-Type: application/json' \
  -d '{"source": "production", "mode": "schema"}'
```

**`202 Accepted`:** the job, as a clone object (below) with `status: "creating"`.

| Status | When |
|---|---|
| `503` | Cloning unavailable (Docker, `pg_dump` or `pg_restore` not found). |
| `400` | Unknown or non-postgres source, invalid `mode`, image not allowed, or a protected source without `confirmation`. |
| `409` + `"exists": true` | A clone of this source already exists. Resend with `"replace": true`. |
| `409` | A clone of this source is already being built, or a container with the clone's name exists that DDL Runner didn't create. |

## `GET /api/clones`

All clone containers (found by the `ddlrunner.clone` label) plus in-progress and failed jobs:

```json
[
  {
    "name": "ddlrunner-clone-production",
    "source": "production",
    "mode": "full",
    "image": "postgres:16-alpine",
    "status": "ready",
    "database": "app_prod",
    "host": "127.0.0.1",
    "port": "25146",
    "user": "postgres",
    "password": "bb65…",
    "dsn": "postgres://postgres:bb65…@127.0.0.1:25146/app_prod?sslmode=disable",
    "created": "2026-11-28T09:58:15.123456789Z",
    "warnings": []
  },
  {
    "name": "ddlrunner-clone-test-building",
    "source": "test",
    "mode": "schema",
    "status": "creating",
    "step": "dumping test (schema only)"
  }
]
```

| `status` | Meaning |
|---|---|
| `creating` | Being built; `step` describes the current step. |
| `ready` | Running; `host`, `port`, `user`, `password` and `dsn` are set. `warnings` lists errors `pg_restore` skipped over (if the clone was built by this server process). |
| `stopped` | Container exists but isn't running (e.g. Docker restarted it as stopped). |
| `interrupted` | A `-building` container with no job: DDL Runner stopped mid-build. Remove it. |
| `failed` | The build failed (`error` says why). The half-built container has already been removed; `DELETE` dismisses the entry. |

`password` (also embedded in `dsn`) is the clone's random, local-only password.

## `DELETE /api/clones/{name}`

Removes the container **and its data volume** (`docker rm -f -v`), or dismisses a failed job.
`name` is the `name` field from `GET /api/clones`.

| Status | When |
|---|---|
| `204` | Removed (no body). |
| `400` | Not a valid clone name (`ddlrunner-clone-[a-z0-9._-]+`). |
| `503` | Cloning unavailable (Docker, `pg_dump` or `pg_restore` not found). |
| `404` | No such clone. |
| `409` | Still being created, or the container isn't labelled as a DDL Runner clone. |
