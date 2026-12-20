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
- Creates the server with a first-boot script (cloud-init) that installs Docker and the bordo CLI,
  sets up secrets, and starts the stack.
- Prints a one-time **pairing code** for your phone. Only the code's hash is given to the server.
- Waits for the server to start, and, with `--public-url`, for the agent to answer on that address.

Running it again with the same `--name` reuses the server. Everything it creates carries the label
`managed-by=bordo-provision`. `bordo provision destroy --name bordo` deletes only labeled servers
and asks you to type the name first.

`bordo provision hetzner --dry-run` prints the first-boot script without calling Hetzner.

Defaults: `cx23` (4 GB RAM, 40 GB disk), `ubuntu-24.04`, `fsn1`. Bordo needs at least 25 GB of disk.

### Notes

- The token is used for API calls from your machine only. It is not stored, logged or sent to the
  server.
- Boot data is readable from the server's metadata service. That is why only a hash is sent by
  default; `--llm-key-from-env` (which puts your DeepSeek key there so setup finishes unattended)
  is opt-in.
- The first-boot log is `/var/log/bordo-bootstrap.log` on the server.
- With nothing inbound, `provision` cannot reach the stack to check it. Use `--public-url` once the
  agent is published (see [cloudflare-access.md](cloudflare-access.md)).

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
