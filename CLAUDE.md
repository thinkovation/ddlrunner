# CLAUDE.md

Project instructions for Claude Code. The shared agent guidance lives in AGENTS.md and is
imported below. Keep project rules there so all agents see the same thing.

@AGENTS.md

## Claude Code specifics

- Before running anything that touches a database, use `-dev` mode. Never run against a real
  `connections.yaml` unless the user explicitly asks.
- Before deleting anything (files, directories, Docker containers), list it first and confirm
  it was created in this session. Ask the user when in doubt. Never `rm -rf` a directory
  you haven't inspected.
- When starting background servers or containers for testing, stop them afterwards (by PID or
  container ID, not by image name) and tell the user what was left behind, e.g. temp folders.
- After changing behaviour, update `README.md` and the relevant file in `docs/` in the same change.
- When reporting test results, distinguish what was verified against a live database from what
  was only unit-tested or not tested (e.g. MySQL/SQL Server paths).
