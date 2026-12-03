# ADR-0008: Secrets with Varlock and Infisical

**Status:** Accepted
**Date:** 2026-12-03

## Context

Bordo kept its service tokens, console password and API keys in a plaintext `.env` next to the compose
file. That file ends up in backups and snapshots, is easy to leak, is mirrored into `docker inspect` once
compose substitutes it into container environments, and is one place with every secret in it. The owner
asked for a more secure system in the style of Varlock.

## Decision

1. **Values live in Infisical**, one project, one folder per consumer (`/shared`, `/console`, `/agent`,
   `/cloudflared`, `/access`). Infisical was chosen because it is open source and self-hostable, has
   machine identities with project scoping, and has a first-party Varlock plugin.
2. **Varlock runs inside each container** as the entrypoint (`varlock run`), under `tini`. Each service has
   its own `.env.schema` listing exactly the secrets it needs, their types and which are sensitive.
   Compose never sees a secret value, so none reaches `docker inspect`.
3. **One bootstrap secret** remains on disk: the runtime machine identity's client secret, a 0400 file
   mounted with Compose `secrets:`. The schema reads it with `exec(cat ...)` and marks it `@internal`, so
   the application never receives it. A separate, write-capable identity is used once for seeding and is
   not stored.
4. **Non-secret settings** move to `bordo.conf`, passed with `--env-file`. It must never hold a secret
   (tests assert this).
5. **Pinned and vendored.** Varlock 1.25.0 by image digest and the Infisical plugin 2.1.3 are installed at
   image build time; containers fetch no code at start.
6. **Seeding** is done by `bordo secrets init` (generates the Bordo tokens, stores them, writes the two
   files), with `set`, `get`, `status` and `import-env` (migration from a legacy `.env`).

## Consequences

- No plaintext secrets at rest except the bootstrap credential; per-secret audit and rotation are in
  Infisical (retention and versioning depend on its plan).
- Start-up depends on Infisical being reachable; there is no offline fallback.
- Infisical Cloud can read the values (not end-to-end encrypted); self-hosting removes that.
- bordod's database encryption key is deliberately not moved yet: losing it would orphan stored data.
  A later change should add a reviewed export/import path.
- The plugin and `varlock install-plugin` / image builds were not exercised against a live Infisical or a
  Docker daemon when this was written; the schemas are validated against the real Varlock with a stub
  provider.
