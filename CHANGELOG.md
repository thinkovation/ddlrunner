# Changelog

All notable changes to this project are documented here. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- Web UI to apply a DDL script to several databases in config order (dev → test → production), with
  stop-on-failure, per-statement results and a statement preview.
- Protected databases: a typed confirmation is required for real runs and for cloning (enforced
  server-side).
- Transaction and dry-run modes; transaction-control statements are rejected in those modes, with a
  runtime check that the transaction is still open after every statement.
- Dialect-aware statement splitting for PostgreSQL, MySQL/MariaDB and SQL Server.
- Optional pre-DDL `pg_dump` backups (schema and/or full); a failed backup blocks the DDL.
- Audit history (JSON lines) of executions and clones, written before and after each action, so
  interrupted runs are visible.
- Dev mode (`-dev`): scratch PostgreSQL databases in Docker, optionally seeded from a dump.
- Clone to container: copy a configured PostgreSQL database (schema or schema + data) into a persistent
  local container, with a version-matched image and copyable connection details.
- `.env` support for the `${VAR}` references in `connections.yaml`.
- Protection against cross-site requests (CSRF) and DNS rebinding; security headers; refusal to listen
  on non-loopback addresses unless `allow_remote` is set.
- `-version` flag.
- **Dump** tab and `POST /api/dumps`: dump one Postgres database (schema only, or schema + data) on
  demand, outside any DDL run. Protected databases need a typed confirmation; every dump is recorded in
  history (`kind: dump`).
- `PORT` setting (environment / `.env`); default port is now 8970. If the port is in use, the next 5
  ports are tried before startup fails. `-addr` stays exact (no fallback).
