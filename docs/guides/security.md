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

The Cloudflare and Hetzner tokens the app uses to create your server are kept in the **iOS Keychain**, on your device, and are not sent to the Bordo server. The Cloudflare token never goes anywhere but Cloudflare. Not yet verified on a device: exactly when the app drops each token after setup; the app is meant to ask for the least it needs and to let you remove them.

## What the server's boot data contains

Hetzner passes the server its first-boot script as "user data", and **the instance metadata service serves it to anything running on the server for as long as the server exists**. In this setup the boot data holds:

- the Cloudflare **tunnel connector token** (it lets anyone run a connector for your tunnel), and
- your **LLM API key**, if you chose to provision it that way (`--llm-key-from-env`),
- the pairing code's hash (harmless).

Say it plainly: a process on the server, including code an agent runs for you, can read these. After first boot they are also kept in the server's secret store, which is encrypted at rest with a key on the same machine, so root on the server can read them. Your Hetzner and Cloudflare account tokens are not in the boot data.

How to reduce the exposure:

- Use a provider key with a **spending limit**, and rotate it if you suspect anything.
- Treat a leaked or suspicious server like a leaked token: rotate the LLM key, then remove the server ([removing-a-server.md](removing-a-server.md)); removing it deletes the tunnel.
- Roadmap, not done yet: clearing or rotating boot data after first boot so the metadata service no longer holds live secrets.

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
