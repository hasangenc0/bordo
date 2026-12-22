# Bordo for iOS

Native SwiftUI client for Bordo. It does what the web console does (chat with the agent, apps, regions, observe) from an iPhone.

## Setting up a server from the phone

First launch walks you through it, and "Set up a new server" on the Servers screen does the same later. You sign in
to Cloudflare (OAuth, so the app never sees your password), pick a domain, paste a Hetzner project token and an LLM
key. The app creates the Cloudflare tunnel and DNS record, creates the Hetzner server with a small cloud-config
(`deploy/boot`) that installs Bordo, and pairs the phone with a one-time code over the tunnel. Removing a server
from its settings deletes the server, firewall, tunnel and DNS record again, plus any machines the agent added for
apps (found by the Hetzner labels `managed-by=bordo-app` and `bordo-parent=<this server>`, servers first, then firewalls).
The Hetzner step has a switch, on by default, that puts your Hetzner token in the server's boot data so the agent can
add those machines (you approve each one); off omits it. The choice is saved in the resumable setup state. See `docs/guides/getting-started.md`.

## How it connects (SSH servers)

Servers made by the setup above are reached over https through the tunnel. For servers you run yourself, the app can
still use SSH:

The agent's port (7402) is deliberately firewalled on the server. The app opens an SSH session to the host
(ed25519/RSA key or password), then forwards a loopback port on the phone to `127.0.0.1:7402` on the server
through an SSH `direct-tcpip` channel. HTTP and the `/ws/chat` WebSocket then run over that tunnel exactly as
the web console's BFF does. Nothing new needs to be exposed on the server.

- Host keys are pinned on first use (fingerprint shown for approval); a changed key is refused.
- SSH key, passphrase, password and agent token are stored in the Keychain.
- Paste the agent token (`BORDO_AGENT_TOKEN` from the server's deploy `.env`) once in the server form. The app never runs commands on the server.
- You can generate an ed25519 key in the app and copy its public key into `~/.ssh/authorized_keys`.

## Set up a server from the app

The app can create a server for you (Cloudflare sign-in, Hetzner token, LLM key) and pair itself with it. This flow is new and not yet tested on a device; the terminal path (`bordo provision hetzner`) is the reference. See [getting-started](../docs/guides/getting-started.md) and the [security model](../docs/guides/security.md). The Cloudflare login returns through the page in [`deploy/oauth-bounce`](../deploy/oauth-bounce/README.md).

## Updating a server from the phone

Server tab, Connect, **Updates** shows the Bordo version on the server and whether a newer release exists. **Update now** asks the server's update helper (the supervisor) to pull the release and restart the stack part by part; it rolls back by itself if the new version does not start, and **Go back to the previous version** reverses a finished update. The app polls `/ops/update/status` over a fresh connection each time and treats failed polls as the agent restarting. Servers without the helper show a plain "not switched on" message. Only the phone can start an update: the agent has no tool for it. Code: `Core/UpdateLogic.swift`, `Models/UpdateModels.swift`, `Views/UpdatesSection.swift`.

## Build

```
brew install xcodegen
cd ios && xcodegen generate && open Bordo.xcodeproj
```
Set your signing team in Xcode to run on a device. Requires iOS 17+.

## Tests

`ParsingTests` run anywhere. `TunnelIntegrationTests` start an in-process SSH server in front of a real agent:

```
(cd agent && go build -o /tmp/bordo-agent .)
BORDO_AGENT_TOKEN=testtoken BORDO_CHAT_DB=/tmp/chats.db /tmp/bordo-agent --port 17402 &
TEST_RUNNER_BORDO_TEST_AGENT_PORT=17402 xcodebuild test -project Bordo.xcodeproj -scheme Bordo \
  -destination 'platform=iOS Simulator,name=iPhone 17 Pro' CODE_SIGNING_ALLOWED=NO
```

## Not included yet

Env var editing, ECDSA keys, background connections (iOS suspends the SSH socket; the app reconnects on return).
