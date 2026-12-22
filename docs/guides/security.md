# Security model

What protects a Bordo server, what does not, and what you can do about the gaps. This describes the `bordo provision hetzner` setup, which is the tested path. Where the phone app behaves differently, it is marked as not yet verified on a device.

## Nothing listens to the internet

- The server's Hetzner Cloud Firewall has **no inbound rules**. `--allow-ssh` adds TCP 22 and nothing else; the default adds nothing.
- The server reaches you through an **outbound** Cloudflare Tunnel (`cloudflared`) that runs on your own Cloudflare account. No port is opened for it.
- The agent's hostname (for example `agent.example.com`) is public DNS, so anyone can find it. It is not behind Cloudflare Access by default, so the phone can reach it without a browser login. **Every request still needs a bearer token**; without one the agent refuses it.

## Pairing a phone

- A first **pairing code** is generated on the machine that runs the provisioning (your phone or your laptop). It is 16 characters from an alphabet without look-alike letters, single use, valid for 24 hours after the server first boots. The server is given only its **hash**.
- The phone trades the code at `/pair/complete` for a **device token** of its own. The server stores only a hash of that token too, so a copy of the server's files yields nothing a client can present.
- Guessing is limited: a global rate limit, per-address backoff, and every outstanding code is cancelled after a run of wrong guesses. Codes are never logged.
- Because the code is the secret, do not share the pairing link or paste it into chats.

## What stays on your phone

The Cloudflare and Hetzner tokens the app uses to create your server are kept in the **iOS Keychain**, on your device. The Cloudflare token never goes anywhere but Cloudflare. If you let the app pass your Hetzner token on, the server also keeps a copy (next section). Not yet verified on a device: exactly when the app drops each token after setup; the app is meant to ask for the least it needs and to let you remove them.

## What the server's boot data contains

Hetzner passes the server its first-boot data as "user data", and **Hetzner's metadata service (169.254.169.254) keeps serving it for as long as the server exists; it cannot be edited or cleared afterwards**. In this setup the boot data holds:

- the Cloudflare **tunnel connector token** (it lets anyone run a connector for your tunnel),
- the Cloudflare API token the agent uses for domains, and the optional Hetzner token (below),
- your **LLM API key**, if you gave one during setup,
- the pairing code's hash (harmless).

What first boot does about it, once the server has finished provisioning:

- **Containers cannot read it.** Before any container starts, a small systemd unit (`bordo-metadata-guard`) adds one firewall rule (`DOCKER-USER`: drop traffic to 169.254.169.254). Code the agent runs in the sandbox, and every other container, can no longer ask the metadata service for the boot data. It follows Docker restarts and reboots.
- **The copies on disk are removed.** `/etc/bordo/boot.json` is overwritten and deleted; cloud-init's copies of the user data (`user-data.txt`, `cloud-config.txt`, the pickled datasource, its scripts, and the sensitive instance data under `/run`) are overwritten and deleted; and the tokens are blanked out of cloud-init's and Bordo's logs. This happens only after a successful boot, because a re-run after a failure still needs them.

What this does **not** fix, plainly:

- **Anything running as a process on the server itself (root, or a service outside a container) can still read the boot data from the metadata service**, because the rule covers containers only. Anyone with root can also read the secret store, which holds the same values: it is encrypted with a key on the same machine.
- The user data is still held by Hetzner for the life of the server. Anyone with access to your Hetzner project can use their own means to reach the server, and your Hetzner token is a full key to that project.
- Overwriting a file is best effort on a journaling or copy-on-write disk, and the blanking of logs only catches the tokens and the encoded boot file as they were written; it cannot recognise a value that was transformed.
- Both steps are best effort. If one fails, boot logs a warning in `/var/log/bordo-bootstrap.log` and carries on, so check that log if you rely on this. This was tested with fakes, not yet on a real Hetzner server.

## The Hetzner token on the server (adding machines)

If the server has a Hetzner token (`HCLOUD_TOKEN`, optional), the agent can add and remove deploy machines itself (`region_add_machine`, `region_remove_machine`). Be clear about what that means:

- The token sits in the server's local secret store, so **root on the server can read it**, and so can any process on the host that reads the boot data from the metadata service (above; containers are blocked from it). Anyone holding it can **create and delete servers, firewalls and other resources in that Hetzner project**, not only the ones Bordo made. Use a token from a project that holds only Bordo's servers, and rotate it if you suspect anything.
- The agent never prints it: it is scrubbed from every tool error and result. Creating or deleting a machine is **approval-gated**: the app shows a card saying what will be created or deleted, and for a new server that it costs money. Deletion only touches servers and firewalls that carry Bordo's labels for that region and your server.
- To let a new machine join, the agent adds a Cloudflare Tunnel route that exposes only the four node-facing control-plane paths on the agent's hostname: `/fleet/redeem`, `/fleet/register`, `/fleet/desired-state` and `/fleet/status`. Each requires a single-use join token or a per-region cluster token; the admin API is not routed. The join token is also in the new machine's boot data, is single-use and expires within minutes.
- Removing the server from the app also deletes the machines the agent added for it.
- No Hetzner token on the server? Nothing changes for you: the agent falls back to giving you a join command to run yourself.

How to reduce the exposure:

- Use a provider key with a **spending limit**, and rotate it if you suspect anything.
- Treat a leaked or suspicious server like a leaked token: rotate the LLM key, then remove the server ([removing-a-server.md](removing-a-server.md)); removing it deletes the tunnel.
- Rotate the tunnel token and the keys if you want the copy Hetzner holds to be useless: the metadata service cannot be cleared, so only rotation makes it harmless.

## Updates and the Docker socket

A phone-made server runs a small supervisor that can update the stack from the app. It mounts the Docker
socket, which is root-equivalent on the host, so it only talks to the agent over a private network, only
accepts a token, and only pulls images listed in the release manifest (`bordo-release.json`): Bordo's own
repositories under `ghcr.io/hasangenc0/`, pinned by digest, one repository per service. The agent can never
trigger an update or restart: those endpoints are not tools and need your device token, so a prompt-injected
page or file cannot change what the server runs. If you do not want this trade-off, remove `supervisor` from
`COMPOSE_PROFILES` in `bordo.conf` and update over SSH instead.

## Revoking a device

Each phone has its own token. The agent lists paired devices (`GET /devices`: name, created, last seen, never tokens) and revokes one at once (`DELETE /devices/{id}`). Revoking one phone does not affect others. A "revoke" button in the app is not yet verified. The older `BORDO_AGENT_TOKEN` keeps working until you rotate it (`bordo secrets init --rotate` on the server).

## Adding Cloudflare Access in front

You can require a Cloudflare Access login or service token for the agent hostname in addition to the bearer token. Be careful: the phone has to be able to complete pairing and send Access credentials, so an Access policy on the whole hostname will lock the app out unless the app sends a service token. Access must **bypass** exactly `agent.example.com/pair/complete`. See [cloudflare-access.md](cloudflare-access.md) and the Access section of [provisioning.md](provisioning.md).

## Cloudflare permissions the app asks for

The app signs in to Cloudflare with OAuth (client id `ed02269e4e5b954a3faf77a28a0f51b8`, which is public) and asks for these scopes:

| Scope | Why |
|---|---|
| `offline_access` | to refresh the login so setup does not stop halfway |
| `teams-connectors.write` | to create the Cloudflare Tunnel |
| `dns.write` | to create the DNS record for the agent hostname |
| `zone.write` | the app only needs to list your domains so you can pick one. Cloudflare's narrower read-only permission is planned to replace this one; until then it is broader than necessary |
| `access-app.write` | to create Access applications (the optional protection above) |
| `access-service-token.write` | to create Access service tokens |
| `user-api-tokens.write` | to create a narrow API token the server can use later, for example to publish apps on more hostnames; **optional**, you can decline it on the consent screen. This is the most sensitive scope, which is why it is the only one you may decline |

These are broad because Cloudflare scopes are broad. Bordo uses them only from your phone to your own account.

Cloudflare only accepts web redirect addresses, so the login returns to a tiny static page (`https://oauth.pairagent.com/callback`) that forwards to the app. It holds no secrets and keeps no state; its source is in [`deploy/oauth-bounce`](../../deploy/oauth-bounce/README.md). The authorization code passes through your browser to it, protected by PKCE, so the page alone cannot use it.

### Revoking Bordo from Cloudflare

In the Cloudflare dashboard: **My Profile, Access Management, Connected Applications**, then remove Bordo. Do this after setup if you do not want the app to keep access. Revoking does not delete the tunnel or server.

## Not covered

- Backups: none yet (see the [FAQ](faq.md)).
- A malicious or compromised template, MCP server or package the agent installs can act as the agent. Review what you connect.
- The device token is a bearer token: anyone holding it can act as that phone until you revoke it.
