# Operations runbook

Day-to-day use of DDL Runner: syncing schema changes, backups and restores, dev mode,
and the audit history.

## Recommended setup

- Run DDL Runner **on your workstation** (or a jump host), bound to `127.0.0.1`.
- List databases in `connections.yaml` as **dev → test → production**, with
  `protected: true` on production.
- Keep passwords in environment variables (`${VAR}` in the DSNs), typically supplied by a
  `.env` file next to `connections.yaml` (git-ignored, readable only by you).
- Use a database role that can run DDL on the application schema, not a superuser.
- Install PostgreSQL client tools matching (or newer than) your server's major version,
  so `pg_dump` backups are available.

## Shipping a schema change

### 1. Write idempotent DDL where possible

DDL Runner does not track which scripts have run. Idempotent statements make re-runs
and partial failures painless:

```sql
ALTER TABLE customers ADD COLUMN IF NOT EXISTS loyalty_tier text;
CREATE INDEX IF NOT EXISTS idx_customers_tier ON customers (loyalty_tier);
DROP VIEW IF EXISTS v_old_report;
```

### 2. Rehearse in dev mode

```bash
# take a fresh full dump of production to rehearse against (Dump tab → production → Schema + data), then:
ddlrunner -dev -dev-image postgres:16-alpine -dev-seed backups/production/<stamp>_production_full.dump
```

Run the script against all three scratch databases until it's clean. Ctrl+C when done;
the container is removed.

### 3. Dry run against the real databases

Select all three databases, tick **Dry run**, and click **Dry run**. Each database executes the script
inside a transaction and rolls back, so you find out about **schema drift** (e.g. test is
missing a column dev has) without changing anything. No confirmation is needed.

> Dry runs take the same locks as a real run, for the duration of the script. An
> `ALTER TABLE` on a busy production table will briefly block traffic even in a dry run.

### 4. Real run

- Tick **Transaction** (unless the script contains statements that can't run in a
  transaction, e.g. `CREATE INDEX CONCURRENTLY`).
- Tick **Dump schema**; also **Dump full database** for destructive changes (drops, type changes).
- Leave **Continue on error** unticked.
- Click **Run** (red when production is selected) and type `production` when prompted.

Dev and test run first. If either fails, production is skipped.

### 5. Check the results

Every card should be `SUCCESS`. Look at the **notes** on any failure:

- `transaction rolled back`: nothing changed on that database. Fix and re-run.
- `N statement(s) before the failure were already applied (autocommit mode)`: the database
  is partially changed. Fix forward (idempotent DDL helps), or restore from the pre-DDL backup.

### Handling schema drift

If one environment already has part of the change (status `failed`, e.g. *column already exists*):

1. Make the script idempotent (`IF NOT EXISTS`), **or**
2. Use **History → Load into editor** and re-run only on the databases that still need it.

## Scripts with their own BEGIN / COMMIT

With **Transaction** or **Dry run** ticked, DDL Runner rejects scripts containing `BEGIN`, `COMMIT`,
`ROLLBACK`, `END` and similar. They would end or nest DDL Runner's own transaction. Remove them (DDL
Runner provides the transaction), or untick both options to run a script exactly as written in autocommit
mode. `COMMIT` inside a function or procedure body is fine.

## Statements that can't run in a transaction (Postgres)

Untick **Transaction** for scripts containing, for example:

- `CREATE INDEX CONCURRENTLY` / `DROP INDEX CONCURRENTLY` / `REINDEX … CONCURRENTLY`
- `ALTER TYPE … ADD VALUE` (Postgres < 12, or when the new value is used in the same transaction)
- `VACUUM`, `CREATE DATABASE`, `ALTER SYSTEM`

Keep these in their own script, so a failure doesn't leave a mixed transactional/non-transactional state.

## Backups

### What gets created

| Option | File | Format |
|---|---|---|
| Dump schema | `backups/<db>/<YYYYMMDD-HHMMSS>_<db>_schema.sql` | Plain SQL, schema only |
| Dump full database | `backups/<db>/<YYYYMMDD-HHMMSS>_<db>_full.dump` | `pg_dump` custom format (compressed) |

The **Dump** tab writes the same files on demand, outside any DDL run (one database at a time; protected
databases need their name typed). Use it for a fresh `-dev-seed`, or for a schema snapshot to compare.

Files from the same run share a timestamp (local time). If a file with that name already exists (two runs
in the same second), a `-2`, `-3`, … suffix is added, so an earlier backup is never overwritten. Paths are shown in the results
and recorded in history.

### Restoring

Always restore into a **new or scratch database first** and verify before touching the original.

```bash
# Full dump → new database
createdb -h HOST -U USER app_restore
pg_restore -h HOST -U USER -d app_restore --no-owner backups/production/<stamp>_production_full.dump

# Restore a single table's data from a full dump
pg_restore -h HOST -U USER -d app --data-only -t customers backups/production/<stamp>_production_full.dump

# List what's in a full dump
pg_restore --list backups/production/<stamp>_production_full.dump

# Schema dump → empty database
psql -h HOST -U USER -d app_restore -f backups/production/<stamp>_production_schema.sql
```

Rehearse a restore in dev mode: `ddlrunner -dev -dev-seed <file>` loads the dump into
three scratch databases.

### Comparing schemas between environments

Schema dumps from the same run are directly comparable:

```bash
diff backups/test/20261126-080400_test_schema.sql backups/production/20261126-080400_production_schema.sql
# or: git diff --no-index a.sql b.sql
```

Tip: do a run with only **Dump schema** ticked and a harmless script (e.g. `SELECT 1;`) to
snapshot all schemas without changing anything (dry runs skip backups).

### Housekeeping

Nothing is deleted automatically. Full dumps contain production data, so store
`backups/` somewhere access-controlled and prune it, e.g.:

```powershell
# PowerShell: delete dumps older than 30 days
Get-ChildItem backups -Recurse -File | Where-Object LastWriteTime -lt (Get-Date).AddDays(-30) | Remove-Item
```

## Clone to container

Use the **Clones** tab to get a local, persistent copy of a real database for development or
testing, e.g. to reproduce a production issue, or give a feature branch a realistic schema.

### Creating

1. Choose the **source**, then **Schema only** or **Schema + data**.
2. Leave **Image** blank to match the source's major version (e.g. `postgres:16-alpine`). Set it
   if you need extensions the alpine image lacks, e.g. `postgis/postgis:16-3.4-alpine`.
3. Click **Clone** and watch the progress on the card. A full clone takes roughly as long as a
   full `pg_dump` plus a `pg_restore` of the database.

### Using

When the card shows **ready**, it lists the connection details as read-only boxes with **Copy**
buttons:

| Field | Value |
|---|---|
| Server | `127.0.0.1` |
| Port | random, e.g. `25146` |
| Database | same name as the source, e.g. `app_dev` |
| User | `postgres` |
| Password | random, shown on the card |
| URL | `postgres://postgres:<password>@127.0.0.1:<port>/<db>?sslmode=disable` |

**DBeaver:** *Database → New Database Connection → PostgreSQL*, then copy Server → *Host*,
Port, Database, User → *Username*, Password (tick *Save password*). SSL isn't needed; the clone
only listens on 127.0.0.1. The same fields work for pgAdmin, DataGrip, etc. Use the URL for
`psql "<url>"` or your app's config. The clone keeps running across reboots
(`--restart unless-stopped`) until you remove it. Its port and password don't change for the life
of the container.

### Refreshing

Clone the same source again and accept **Replace**. You keep using the old clone while the new
one builds; it's swapped in (with a **new port and password**) when ready.

### Removing

**Remove** deletes the container and its data volume. You can also remove clones with Docker
directly (`docker rm -f -v ddlrunner-clone-<source>`).

### Data handling

**Schema + data** puts a full copy of the source, including any personal or sensitive
production data, on your machine. Prefer **Schema only** unless you need the data, keep full
clones only as long as necessary, and follow your organisation's data-handling policy.

### If something goes wrong

| Card shows | Meaning / action |
|---|---|
| `failed` + `connecting to …` | Source unreachable; check its connection dot on the Run tab. |
| `failed` + `pg_dump failed: … version mismatch` | Local `pg_dump` older than the source server. Install newer client tools. |
| `failed` + `docker run: …` | Image problem (bad tag, no network to pull) or Docker not running. |
| `ready` with restore warnings | Objects `pg_restore` couldn't create, usually missing extensions. Expand the warnings; re-clone with a suitable image if they matter. |
| `interrupted` | DDL Runner stopped during the build. Remove and clone again. |
| `stopped` | Container exists but isn't running: `docker start ddlrunner-clone-<source>`. |

## Dev mode

```bash
ddlrunner -dev [-dev-seed FILE] [-dev-image postgres:16-alpine] [-dev-port 55432] [-addr 127.0.0.1:8970]
```

| Step | What happens |
|---|---|
| Start | Checks Docker is running; removes a leftover `ddlrunner-dev` container **only if** it carries the `ddlrunner.dev=1` label; starts a new one (`--rm`, random password, `127.0.0.1:<port>`). |
| Ready | Waits (up to 90 s) until Postgres accepts TCP connections. |
| Databases | Creates `app_dev`, `app_test`, `app_prod` → shown as dev, test, production (protected). |
| Seed | Optional. `.dump` files go through `pg_restore --no-owner --no-privileges`; anything else through `psql`. Errors (e.g. missing roles) are logged as warnings. |
| Use | Orange **DEV MODE** banner. History → `ddl_history.dev.jsonl`, backups → `backups-dev/`. |
| Stop | Ctrl+C stops the container, and `--rm` removes it. |

If DDL Runner is killed hard (Task Manager, `kill -9`), the container keeps running until
the next `-dev` start removes it, or you run `docker stop ddlrunner-dev`.

**Version matching:** use `-dev-image` with your production major version. Your local
`pg_dump` must be at least that version for backups to work in dev mode.

## Audit history

- Location: `history_file` (default `ddl_history.jsonl`), one JSON object per execution.
- Contents: UTC time, client address, full SQL, options, per-database status/error, backup files.
- The UI shows the latest 100; the file keeps everything.
- Query it with `jq`:

```bash
# every real (non-dry) run that touched production
jq -c 'select(.dry_run|not) | select(any(.results[]; .database=="production" and .status!="skipped"))
       | {time, results: [.results[] | select(.database=="production")]}' ddl_history.jsonl
```

- Rotation: stop DDL Runner, move the file aside, restart. A new file is created on the next run.
- **Interrupted** entries: each run and clone is logged when it starts and again when it finishes. If
  DDL Runner was killed or crashed in between, History shows the entry as *interrupted: outcome unknown*.
  Check the target databases (or the clone) by hand.

## Stopping DDL Runner

Press **Ctrl+C** once: it stops accepting requests and **waits** for any running DDL execution or clone
build to finish, then exits. Press **Ctrl+C again** to quit immediately. The interrupted run is recorded
as *interrupted*; check the affected databases, because a statement already sent may still complete on the
server (inside a transaction it rolls back when the connection drops).

## Running as a background service (optional)

DDL Runner is designed to be started when needed. If you do run it permanently,
keep it on `127.0.0.1`, run it under an account that can read the password variables,
and set the working directory explicitly (relative paths for history and backups
resolve against it). On Windows, a scheduled task "At log on" with *Start in* set to the
project folder works; on Linux, a systemd unit with `WorkingDirectory=` and
`EnvironmentFile=`.

## Troubleshooting

See the table in the [README](../README.md#troubleshooting). Server-side detail is logged to
stderr: one line per database per execution, and one per backup.
