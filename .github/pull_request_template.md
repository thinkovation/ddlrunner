## What and why

<!-- What does this change, and why? Link any related issue. -->

## Checklist

- [ ] `gofmt -l .` is empty, `go vet ./...` is clean, `go test -race ./...` passes
- [ ] Tests added/updated for behaviour changes
- [ ] `README.md` / `docs/` updated (docs are part of the change)
- [ ] Touches a **safety invariant** (see AGENTS.md)? If so, explained below
- [ ] No connection strings, passwords or hostnames in code, tests, docs or this PR

## How was this tested?

<!-- Unit tests only, integration tests, or end to end against a live database (which engine/version)? -->
