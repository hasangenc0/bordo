# Provisioning a server and pairing your phone

`bordo provision hetzner` creates a Bordo server for you. You never SSH in.

## Create the server

1. In your Hetzner Cloud project, create an API token with read and write access
   (Security, then API tokens).
2. Run:

   ```bash
   export HCLOUD_TOKEN=...            # or omit it and paste when asked (input is hidden)
   bordo provision hetzner --name bordo --location fsn1 --public-url https://agent.example.com
   ```

What it does:

- Creates a Cloud Firewall with **no inbound rules**. The server reaches out (for example to a
  Cloudflare Tunnel) and nothing listens to the internet. `--allow-ssh` adds TCP 22 only.
- Creates the server with boot data (cloud-init): a small static script that installs Docker and the
  bordo CLI, and a JSON file of settings. The script then runs `bordo boot`, which sets up secrets
  and starts the stack. The format is the same one the phone app emits, so a server made from the
  app and one made here boot identically (see `docs/internal/boot-contract.md`).
- Prints a one-time **pairing code** (16 characters) for your phone. Only the code's hash is given
  to the server.
- Waits for the server to start, and, with `--public-url`, for the agent to answer on that address.

Running it again with the same `--name` reuses the server. Everything it creates carries the label
`managed-by=bordo-provision`. `bordo provision destroy --name bordo` deletes only labeled servers
and asks you to type the name first.

`bordo provision hetzner --dry-run` prints the boot data, decoded and with secrets shown as
`<redacted>`, without calling Hetzner.

Flags: `--name`, `--location`, `--type`, `--image`, `--allow-ssh`, `--ssh-key`, `--public-url`,
`--cloudflare-hostname`, `--cli-version` (pin the CLI release installed on the server),
`--llm-key-from-env` with `--llm-provider deepseek|anthropic`, `--timeout`, `--dry-run`.

**Removed:** `--secrets-script` (a shell snippet that replaced the secrets step). The first-boot
script is now static and the logic lives in `bordo boot`, so there is nothing to splice into. If you
need other secrets on the server, add them afterwards with `bordo secrets set`.

Defaults: `cx23` (4 GB RAM, 40 GB disk), `ubuntu-24.04`, `fsn1`. Bordo needs at least 25 GB of disk.

### Notes

- The token is used for API calls from your machine only. It is not stored, logged or sent to the
  server.
- Boot data is readable from the server's metadata service. That is why only a hash is sent by
  default; `--llm-key-from-env` (which puts your DeepSeek or Anthropic key there so setup finishes
  unattended) is opt-in. The settings file is deleted (overwritten, then removed) once first boot
  succeeds, but the metadata service keeps serving the original user data.
- The first-boot log is `/var/log/bordo-bootstrap.log` on the server. If a step fails, it ends with a
  `bordo boot: FAILED` line; fix the cause and run `bordo boot --config /etc/bordo/boot.json` again
  (it is safe to repeat).
- With nothing inbound, `provision` cannot reach the stack to check it. Use `--public-url` once the
  agent is published (see [cloudflare-access.md](cloudflare-access.md)).

## Reach the server without opening any port (Cloudflare Tunnel)

```bash
export HCLOUD_TOKEN=...
export CLOUDFLARE_API_TOKEN=...    # or omit it and paste when asked (input is hidden)
bordo provision hetzner --name bordo --cloudflare-hostname agent.example.com
```

`--cloudflare-hostname` must be a bare hostname in a zone your Cloudflare account owns (no scheme,
port or path, at most 63 characters). It implies `--public-url https://agent.example.com`. The
Cloudflare token needs Cloudflare Tunnel: Edit, DNS: Edit and Zone: Read.

Order of events:

1. A named tunnel and the DNS record for the hostname are created, pointing at the agent
   (`http://bordo-agent:7402` on the stack's network).
2. The server is created. The tunnel's connector token goes into its boot data.
3. On first boot `bordo boot` reads the token from `/etc/bordo/boot.json` (root only, mode 0600),
   stores it in the stack's secret store as `CLOUDFLARE_TUNNEL_TOKEN`, deletes the file, and the
   stack starts with the compose `cloudflare` profile (`COMPOSE_PROFILES=cloudflare,supervisor` in `bordo.conf`; the supervisor lets the phone update the stack).
4. When the agent answers at `https://agent.example.com/healthz`, the command prints the pairing
   code and a `bordo://pair?host=...&code=...` link (the code is also printed right after the server
   is created, because it exists nowhere else).

If server creation fails, the tunnel and DNS record are deleted again. `bordo provision destroy`
deletes the server, then the tunnel and DNS record it created (their ids are kept in server labels
`bordo-cf-*`; none is a secret). It needs `CLOUDFLARE_API_TOKEN` only for servers that have a tunnel,
asks before deleting anything, and does not mind a tunnel that is already gone. Re-running with the
same `--name` reuses the server and does not touch the tunnel.

`--dry-run` shows the boot data with the token replaced by `<redacted>`.

### Security model

- **What is exposed.** The agent API on `https://agent.example.com`, and only that. The server has
  no inbound ports; cloudflared connects outward. The hostname is deliberately **not** behind
  Cloudflare Access, so the phone app can reach it without a browser login.
- **What protects it.** Every request needs a bearer token. A phone gets its own device token by
  trading the one-time pairing code (valid 24 hours after first boot, works once, only its hash is on
  the server) at `/pair/complete`, which is rate limited with per-address backoff. Device tokens are
  stored as hashes and can be revoked (`DELETE /devices/{id}`). Anyone who can reach the URL can try
  to pair, so the code is the secret: do not share the link or the output of this command.
- **Where the connector token lives.** It is in the server's boot data, which the instance metadata
  service serves to anything running on the server, and in the secret store afterwards. Anyone with
  the token can run a connector for your tunnel, so treat a leaked server like a leaked token: run
  `bordo provision destroy`. Your Cloudflare API token is used only from your machine and is never
  written to disk, logged or sent to the server.
- **Access in front (optional).** Add a Cloudflare Access application for the hostname, with a
  Service Auth policy, to require a Cloudflare service token on every request. The phone app must
  then send that token, which is a different setup from the one above; see
  [cloudflare-access.md](cloudflare-access.md). Access in front of pairing alone is not enough, as the
  phone could not complete it.

## Pair a phone

Pairing replaces typing the long-lived `BORDO_AGENT_TOKEN` into the app.

```bash
bordo pair --host https://agent.example.com
```

prints an 8-character code (works once, expires in 10 minutes) and a link
`bordo://pair?host=...&code=...` the app opens. The app exchanges the code at
`POST /pair/complete` for a token of its own. Each phone gets its own token, stored on the server
only as a hash.

Manage phones on the agent: `GET /devices` lists name, created and last-seen (never tokens);
`DELETE /devices/{id}` revokes one immediately. The old `BORDO_AGENT_TOKEN` keeps working.

Guessing is limited: a global rate limit, per-address backoff, and every outstanding code is
cancelled after a run of wrong guesses. Codes are never logged.

### Behind Cloudflare Access

`/pair/complete` is called by a phone that has no credentials yet, so it must be reachable without
an Access login. Add an Access policy with action **Bypass** for exactly the path
`agent.example.com/pair/complete`; leave the rest of the host protected. The code and the rate
limits are what protect that one route.
