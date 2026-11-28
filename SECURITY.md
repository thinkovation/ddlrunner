# Security policy

DDL Runner holds database credentials and can change production schemas, so
security reports are taken seriously.

## Reporting a vulnerability

**Please do not open a public issue.** Report it privately through GitHub:
**Security → Report a vulnerability** on this repository
([private vulnerability reporting](https://docs.github.com/en/code-security/security-advisories/guidance-on-reporting-and-writing-information-about-vulnerabilities/privately-reporting-a-security-vulnerability)).

Include the version (`ddlrunner -version`), your OS, how DDL Runner is configured (with secrets
removed) and steps to reproduce. You should get an acknowledgement within a few days.

## Supported versions

Only the latest release receives security fixes.

## Threat model (summary)

The full model is in [docs/design.md](docs/design.md#security-model). In short:

- **No authentication.** DDL Runner is a local operator tool. It listens on `127.0.0.1` and refuses
  other addresses unless `allow_remote: true` is set, which is only appropriate behind an
  authenticating proxy.
- **In scope:** anything that lets someone other than the local operator run SQL, read
  connection details, history or clone credentials, or bypass the protected-database confirmation.
  That includes attacks from web pages open in the operator's browser (CSRF, DNS rebinding), which
  DDL Runner defends against.
- **Out of scope:** an attacker who already runs code as the operator's user, or who can read the
  operator's `.env`, `connections.yaml`, history file or backups (protect those files with file
  permissions).

## When asking for help

**Never paste connection strings, `.env` contents, passwords, history files or full logs** into
issues or discussions. Redact hosts and credentials first.
