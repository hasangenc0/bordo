# Secrets: local store by default, Infisical for teams (no .env)

Bordo keeps **no `.env` file with secrets**. `SECRETS_BACKEND` in `bordo.conf` picks where they live:

| Backend | Needs | Where the secrets are |
|---|---|---|
| `local` (default for new installs) | nothing: no account, no questions | `secrets/vault.enc`, AES-256-GCM, mode 0600; opened with the random master key `secrets/vault.key`, mode 0400 |
| `infisical` | an Infisical project and machine identity | the Infisical project (the rest of this page) |

An existing install that already has Infisical settings keeps `infisical`; nothing moves unless you ask.

## Local backend (zero accounts)

    bordo secrets init      # generates the master key, the service tokens and the console password
    bordo secrets status    # which secrets exist (names only, never values)
    printf '%s' "$KEY" | bordo secrets set ANTHROPIC_API_KEY
    bordo secrets get BORDO_CONSOLE_PASSWORD

`init` asks nothing and is safe to repeat: existing values are kept (`--rotate` replaces the internal and agent
tokens). Back up `secrets/vault.key`: without it the store cannot be read, and `init` refuses to create a new
key next to an existing store so it can never silently orphan your secrets. Every write replaces the file
atomically; tampering or the wrong key makes the store unreadable rather than returning wrong values.

Honest limit: this is encryption at rest with the key on the same host, so root on the server can read
everything, as with the Infisical bootstrap secret. What it removes is plaintext secrets in the store file, in
backups of it, in `docker compose config`, `docker inspect` and shell history.

How a container gets its secrets: `bordo-entrypoint` runs `bordo-secrets-env`, which opens the store with the
key (both mounted as Compose file secrets `bordo_vault` and `bordo_vault_key`), reads the service's own
`service.env.schema` to learn which variables it may have, exports only those and starts the service. The
schemas are shared with the Infisical backend, so both deliver identical variables. A missing store, key or
required secret stops the container.

Moving from Infisical: `bordo secrets migrate` copies every known secret into the local store (nothing is
deleted from Infisical, nothing printed); `bordo secrets migrate --activate` also sets `SECRETS_BACKEND=local`.
Going back is one line in `bordo.conf`.

## Infisical backend

Bordo keeps **no `.env` file with secrets**. Service tokens, the console password and API keys live in
an [Infisical](https://infisical.com) project. Each container starts under
[Varlock](https://varlock.dev), which logs in to Infisical, fetches only that service's secrets,
validates them against a schema and hands them to the process. Design:
[ADR-0008](../architecture/ADR-0008-secrets-with-varlock-and-infisical.md).

## What is where

| Where | What | Secret? |
|---|---|---|
| Infisical, folder `/shared` | `BORDO_INTERNAL_TOKEN`, `BORDO_AGENT_TOKEN` | yes |
| Infisical, `/console` | `BORDO_CONSOLE_PASSWORD` | yes |
| Infisical, `/agent` | `ANTHROPIC_API_KEY`, `DEEPSEEK_API_KEY` (both optional) | yes |
| Infisical, `/cloudflared` | `CLOUDFLARE_TUNNEL_TOKEN` (if you use the tunnel) | yes |
| Infisical, `/access` | `BORDO_CF_ACCESS_CLIENT_ID` and `_SECRET` (for CLI and nodes) | yes |
| `deploy/bordo/bordo.conf` | ports, bind address, domain, image tags, Infisical project/identity IDs | no |
| `deploy/bordo/secrets/infisical_client_secret` | the Infisical machine identity's client secret, mode 0400 | **yes, the one secret left on disk** |

Not moved: bordod's database encryption key (`secret.key`). Moving it needs a careful migration; if the
key is lost, the stored GitHub token and settings cannot be read. It is still on the data volume.

## Honest limits

- **A bootstrap secret remains.** Something on the server has to prove who it is to Infisical. Anyone who
  gets root on the VPS can read that file and fetch the secrets. What changes: no plaintext secrets in
  backups, disk snapshots, shell history or `docker inspect`; one revocable credential instead of many;
  per-secret audit and rotation in one place; validation and log redaction at start-up.
- **Infisical is not end-to-end encrypted.** Per its security docs, secrets are encrypted at rest (AES-256-GCM)
  but the server decrypts them to answer requests, so Infisical Cloud can read them. Self-host it (MIT
  licence, Docker) if that matters.
- **Start-up needs Infisical.** `varlock run` has no offline fallback: if Infisical cannot be reached when a
  container (re)starts, the container does not start, and the restart policy keeps retrying. Running
  containers are unaffected. Self-hosting on another machine in your network, or a short outage window,
  are the usual answers.
- **Plans.** Infisical's free cloud plan has 5 machine identities and 3 environments. IP allow-listing for
  an identity, secret versioning and audit-log retention are paid features there (check current pricing).

## Set up (about five minutes)

1. **Project.** In Infisical create a project (any name) and note its **project ID** (Project settings).
   The default environment slug is `prod`.
2. **Two machine identities** (Organization → Access Control → Machine Identities → Create, Universal Auth):
   - `bordo-seed`: used once, from your own machine or the install, to create the secrets. Give it write
     access to the project.
   - `bordo-runtime`: stays on the VPS. Give it **read-only** access to the project (restrict to the five
     folders above if your plan supports folder-level roles). Add both to the project under
     Access Control → Machine Identities.
   For each, create a **client secret** and note the **client ID**. If you want to start simpler you can use
   one identity; `bordo secrets init` then warns that the VPS holds a write-capable credential.
3. **Seed and install.** On the VPS:

       curl -fsSL https://raw.githubusercontent.com/hasangenc0/bordo/master/install.sh | bash

   It asks for the project ID and the identity credentials (the secret is typed hidden and passed over stdin,
   never on a command line), generates the Bordo tokens and console password, stores them in Infisical,
   writes `bordo.conf` and the 0400 client-secret file, and starts the stack. To do the seeding by hand:

       printf '%s' "$SEED_CLIENT_SECRET" | bordo secrets init --dir deploy/bordo \
         --project-id <id> --client-id <seed-client-id> --client-secret-file - \
         --runtime-client-id <runtime-client-id> --runtime-client-secret-file ./runtime.secret

4. **Check.** `bordo secrets status --dir deploy/bordo` reports which required secrets exist (never their
   values). `docker compose --env-file deploy/bordo/bordo.conf -f deploy/bordo/docker-compose.yml up -d`
   starts the stack.

## Day to day

    bordo secrets get BORDO_CONSOLE_PASSWORD --dir deploy/bordo      # print one
    printf '%s' "$KEY" | bordo secrets set ANTHROPIC_API_KEY          # add or change (stdin only)
    bordo secrets init --rotate ...                                   # new internal and agent tokens
    docker compose ... up -d --force-recreate                         # services pick up changes at start

Secrets are read when a container starts, so a changed secret takes effect after the service restarts.
After rotating `BORDO_AGENT_TOKEN`, update the CLI: `bordo config set agent_token <value>`.

## Restarting from the phone (optional supervisor)

Containers read their secrets when they start, so a changed secret needs a restart. To do that from the app
instead of a shell, enable the opt-in supervisor:

    docker compose --env-file deploy/bordo/bordo.conf -f deploy/bordo/docker-compose.yml --profile supervisor up -d

It holds the Docker socket, which is **root-equivalent on the host**, so it is off by default. What limits
it: it listens only on the compose network (nothing is published), needs its own token
(`BORDO_SUPERVISOR_TOKEN`, generated by `bordo secrets init`), can restart only `bordod`, `bordo-agent`,
`bordo-console` and `cloudflared`, performs no other Docker operation, and rate-limits restarts to one per
service every 10 seconds. See [no-ssh.md](no-ssh.md) and ADR-0009.

## Moving an existing install off `.env`

On a server that already has the bordo CLI (a `~/.bordo/deploy` stack) or the classic `/opt/bordo` install:

1. **Update the CLI** to a release that has `bordo secrets` (`curl -fsSL
   https://raw.githubusercontent.com/hasangenc0/bordo/master/install-cli.sh | sh`). Do not run
   `bordo upgrade` with the old CLI: it would pull the new images with the old compose file.
2. **Run `bordo secrets init`.** On a terminal it asks for the Infisical project ID and environment, then
   the seeding and read-only runtime identities (secrets typed hidden). It finds the old `.env`, offers to
   move it into Infisical **keeping your existing tokens and console password**, writes `bordo.conf`
   (moving the non-secret settings such as ports), stores the runtime secret in
   `secrets/infisical_client_secret` (0400), checks everything with `bordo secrets status`, and then
   offers to delete the old file (overwritten first). It will not offer to delete a `.env` that still holds
   `BORDO_SECRET_KEY`, because that key is not moved yet.
3. **Run `bordo upgrade`** (or `install.sh` for the classic install) to restart the stack on the new images.

Scripted use: `bordo secrets init --project-id ... --client-id ... --client-secret-file - --runtime-client-id ...
--runtime-client-secret-file FILE --from-env ~/.bordo/deploy/.env` (the seeding secret on stdin).
Old backups and shell history may still hold the previous values: rotate anything that was ever exposed.

## How a container starts

1. `tini` runs `bordo-entrypoint`, which validates the four non-secret settings (project ID, environment,
   client ID, site URL) against strict patterns and fails closed if one is missing.
2. It renders the service's `.env.schema` with those values and runs `varlock run -- <service>`.
3. Varlock reads the client secret from `/run/secrets/infisical_client_secret`, logs in to Infisical, fetches
   the service's secrets, validates types (for example a token must be 32+ characters), and starts the
   process with them in its environment. The client secret itself is marked internal and is **not** passed
   on to the process. Output that contains a secret value is redacted.
4. The Infisical plugin is installed into the image at build time, so a container never downloads code at
   start.

## Troubleshooting

- *Container exits at start with a validation error*: a required secret is missing or malformed. Run
  `bordo secrets status`; the message names the item, not its value.
- *Login fails*: check the client ID in `bordo.conf`, that the client secret file is current, that the
  identity is a member of the project, and any client-secret expiry or use limit you set in Infisical.
- *Self-hosted Infisical*: set `INFISICAL_SITE_URL` in `bordo.conf` (https, or http only for localhost).
