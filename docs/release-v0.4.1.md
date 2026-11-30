# Release notes v0.4.1

Changes since 0.4.0.

## Authentication

- With a database (key store) configured, every bearer value must be a stored access-key record. `server.auth_token` is no longer accepted in that mode; it remains only for local development without a database (`--check-config` warns when it is set alongside a database).
- An existing bearer value that is not an `ilak.` key can be imported as a record with `ilnmors-mcp-import-key` (key read from stdin, only its SHA-256 digest is stored, record id `imported-<digest prefix>`, default kind `bridge` with all domains and `read,write`). Imported records are listed, and can be revoked, in the self-service UI like issued keys.
- Migration: the shared Open WebUI token was imported into the live database on 2026-12-01 as a bridge record before this change, so Open WebUI keeps working without a configuration change.
