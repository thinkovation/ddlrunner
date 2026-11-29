# AGENTS.md

Guidance for AI coding agents (and humans) working on this repository.

## What this is

DDL Runner: a single-binary Go web app that applies DDL scripts to several databases
(dev → test → production) in order, with stop-on-failure, typed confirmation for protected
databases, optional `pg_dump` backups before changes, an audit log, and a Docker-based dev
mode. **This tool can change production schemas. Treat safety behaviour as a feature, not overhead.**

Read first: [README.md](README.md) → [docs/architecture.md](docs/architecture.md) → [docs/design.md](docs/design.md).

## Commands

```bash
go build -o ddlrunner .   # build (UI embedded via go:embed)
go test ./...                 # unit tests: no DB/Docker needed
go vet ./...
gofmt -l .                    # must print nothing (or: go fmt ./...)
./ddlrunner -dev          # run against scratch Postgres in Docker (safe)
```

Machine-specific notes (toolchain quirks, local paths) belong in a git-ignored
`AGENTS.local.md` / `CLAUDE.local.md`, not in this file. For driving a Windows Go toolchain
from WSL, see the tips in [CONTRIBUTING.md](CONTRIBUTING.md#tips-windows-go-toolchain-driven-from-wsl).

## Layout

All code is in `package main` at the repo root (deliberately flat; see docs/design.md).

| File | Owns |
|---|---|
| `main.go` | flags, startup, signal handling, dev-mode wiring |
| `config.go` | YAML loading, `finalize()` (defaults + validation + `${VAR}`), driver/dialect mapping |
| `server.go` | HTTP routes, validation, confirmation check, run lock, orchestration, history write |
| `runner.go` | `RunScript`: executing one script on one DB |
| `splitter.go` | `SplitStatements`: dialect-aware lexer (pure function) |
| `backup.go` | `pg_dump` discovery/execution, `splitPassword` |
| `devmode.go` | Docker scratch container lifecycle and seeding |
| `docker.go` | Shared docker CLI helpers (`dockerCLI`, `findDocker`, `waitPostgres`) |
| `pgtools.go` | `PgTools`: pg_dump/pg_restore discovery and password-safe execution |
| `errors.go` | Domain errors (`errorf(ErrInvalid…)`); HTTP mapping lives only in server.go |
| `security.go` | Request protection middleware, listen check, `childEnv()` |
| `clone.go` | Clone-to-container: async build jobs, list by label, replace, remove |
| `history.go` | JSON-lines audit log |
| `dotenv.go` | `.env` loading at startup (existing env vars win, no interpolation) |
| `web/index.html` | Entire UI: vanilla HTML/CSS/JS, no build step, no external assets |

## Safety invariants: do not break these

If a change touches any of these, call it out explicitly and test it.

1. **Execution order is config order**, never request order (`Server.selected`).
2. **Stop on failure:** after a `failed` database, later ones are `skipped` unless `continue_on_error`.
3. **Protected databases** require their name in `confirmations` for non-dry runs, **enforced in
   `handleExecute`**. Never rely on the UI alone.
4. **DSNs never leave the server.** `DatabaseConfig.DSN` stays `json:"-"`. Don't log DSNs or passwords.
5. **Passwords never go on a command line.** `pg_dump` gets `PGPASSWORD` via env (`splitPassword`).
6. **A failed backup blocks the DDL** for that database. Partial dump files are removed.
7. **Runs are detached** from the request context (`context.WithoutCancel`) and bounded by timeouts.
8. **One run at a time** (`runMu.TryLock` → HTTP 409).
9. **Every execution is written to history**, including failures and skips.
10. **Dev mode only removes containers labelled `ddlrunner.dev=1`**, and never reads `connections.yaml`.
    **Clones only remove containers labelled `ddlrunner.clone`**, always with `rm -v`, and a
    clone is only given its final name after a successful restore (build-then-rename).
11. **Default bind is `127.0.0.1`.** There is no auth; don't change the default to `0.0.0.0`.
12. **MySQL dry runs are refused**, not faked (DDL auto-commits).
13. **UI escapes all dynamic content** with `esc()`; never interpolate data into `onclick` attributes or HTML unescaped.
14. **Every request goes through `protect()`** (security.go): Host allowlist, cross-origin protection,
    JSON-only POSTs, security headers. Don't register routes that bypass it.
15. **No transaction-control statements in transaction/dry-run mode** (`TransactionControl`), and the
    runner's after-each-statement transaction check stays in place.
16. **Clones and on-demand dumps:** protected sources need a typed confirmation (enforced server-side);
    clone images must pass `imageAllowed`.
17. **Child processes get `childEnv()`**, never `os.Environ()` directly; passwords go via environment
    variables, never argv (Docker: `-e NAME` without a value).
18. **Audit first:** write the `started` history record before acting, `finished` after.

## Conventions

- Standard library first; new dependencies need a strong reason (this binary holds prod credentials).
- Errors returned to users are plain-English and actionable; wrap with context (`fmt.Errorf("...: %w", err)`).
  Outside `server.go`, return domain errors via `errorf(ErrInvalid|ErrNotFound|ErrConflict|ErrUnavailable, …)`,
  never HTTP status codes.
- Status strings are constants (`StatusSuccess`, `StmtOK`, `CloneReady`, …); don't use bare literals.
- New server behaviour gets a test in `server_test.go` (use the `run` / `dump` seams); docker-driving
  clone code gets one in `clone_docker_test.go` (fake docker).
- JSON field names are `snake_case`. Status strings: DB `success|failed|rolled_back|skipped`;
  statement `ok|error|not_run`. The UI and history depend on these. Treat them as API.
- Keep the UI dependency-free and in one file unless it becomes unmanageable.
- Never use `alert()` / `confirm()` / `prompt()` in the UI. Use the `modal()` helper (promise-based
  `<dialog>`; supports `danger`, `expect` for type-to-confirm, and `alertOnly`). Escape any data
  placed in its `title`/`body` with `esc()`.
- New config keys: add to `Config`, default in `finalize()`, document in
  `connections.example.yaml` **and** `docs/configuration.md`.
- New flags: document in README "Command-line flags" and `docs/configuration.md`.
- New API fields or endpoints: update `docs/api.md`.
- Splitter changes: add a table case to `splitter_test.go` and update `docs/statement-splitting.md`.
- Keep `README.md` and `docs/` in sync with behaviour. Docs are part of the change.

## Testing expectations

- `go vet ./...` and `go test ./...` must pass; code must be `gofmt`-clean.
- Pure logic (splitter, DSN handling, config) → unit tests.
- Anything touching execution, backups or dev mode → verify end to end with `-dev`
  (scenarios in [docs/testing.md](docs/testing.md)). Report what you actually ran.

## Things to avoid

- Never point experiments at a real `connections.yaml`. Use `-dev`.
- Don't `docker rm` / `docker stop` containers by name unless you created them and checked
  the label; prefer removing by container ID.
- Don't delete files or directories you didn't create in this session; look before removing,
  and remove specific files rather than `rm -rf` on directories.
- Don't commit `connections.yaml`, `.env`, `ddl_history*.jsonl`, `backups*/` or binaries (all git-ignored).
- Never print, log or echo the contents of `.env` or expanded DSNs.
