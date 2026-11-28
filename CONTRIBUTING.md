# Contributing

Thanks for helping improve DDL Runner! This tool can change production databases, so the bar for
safety-related code is high, but the codebase is small and approachable.

## Getting started

Requires **Go 1.26+** (the pinned toolchain is downloaded automatically) and, for end-to-end testing,
**Docker** plus the **PostgreSQL client tools** (`pg_dump`, `pg_restore`).

```bash
git clone https://github.com/thinkovation/ddlrunner
cd ddlrunner
go build -o ddlrunner .        # Windows: -o ddlrunner.exe
go test -race ./...
```

Try changes safely with **dev mode**, which uses scratch databases in a throwaway Docker container and
never touches a real `connections.yaml`:

```bash
go run . -dev
```

## Before opening a pull request

- `gofmt -l .` prints nothing, `go vet ./...` is clean, `go test -race ./...` passes.
- Behaviour changes come with tests:
  - server behaviour → `server_test.go` (use the `run` / `dump` seams)
  - execution → `runner_test.go` (fake driver) and, where it matters, the integration tests
  - clone/docker code → `clone_docker_test.go` (fake docker)
  - statement splitting → `splitter_test.go`
- **Docs are part of the change.** Update `README.md` and the relevant file in `docs/`; new config keys
  also go in `connections.example.yaml`.
- Read the **safety invariants** in [AGENTS.md](AGENTS.md#safety-invariants-do-not-break-these). If your
  change touches one, say so in the PR and explain how you tested it.
- Say what you tested against a **live database** versus only with unit tests.

### Integration tests

```bash
docker run -d --rm --name ddlr-itest -e POSTGRES_PASSWORD=secret -p 55432:5432 postgres:17-alpine
DDLR_TEST_PG_DSN='postgres://postgres:secret@127.0.0.1:55432/postgres?sslmode=disable' \
  go test -tags integration -run Integration ./...
docker stop ddlr-itest
```

More in [docs/testing.md](docs/testing.md).

## Reporting bugs

Open an issue with steps to reproduce, your OS, `ddlrunner -version` and the database engine/version.
**Redact connection strings, hosts and passwords.** Security problems go through
[SECURITY.md](SECURITY.md), not public issues.

## Tips: Windows Go toolchain driven from WSL

If Go is only installed on Windows and you work in WSL:

- Run it as `go.exe`, and use **relative** output paths (`go.exe build -o ddlrunner-linux .`). An
  absolute `/mnt/c/...` path is treated as `C:\mnt\c\...`.
- Forward environment variables to Windows processes with `WSLENV`, e.g.
  `GOOS=linux WSLENV=GOOS go.exe build -o ddlrunner-linux .`.
- A Windows `ddlrunner.exe` listening on `127.0.0.1` is reachable from WSL with `curl.exe`, not `curl`.
- Without Docker Desktop's WSL integration, call `docker.exe` by its full path and pass it to `-docker`.
