# ADR-0009: Managing integrations from the phone

**Status:** Accepted
**Date:** 2026-12-04

## Context

The goal is to run Bordo without opening a shell on the server. After ADR-0008 the secrets live in
Infisical and the server holds one bootstrap credential. What still needed a shell: signing in to GitHub
from the app, connecting MCP servers (some need OAuth, for example Google), seeing whether secrets are
configured, and restarting services so a changed secret applies.

## Decision

1. **GitHub** needs no new server code: the control plane already has a device flow and a personal-access-
   token route, reachable through the agent's `/v1` proxy. The iOS app gets a screen for them.
2. **MCP servers are managed through the agent's HTTP API**, not through tools. The model cannot add,
   remove or sign in a server; only the authenticated app can. Servers added this way are stored in
   `mcp-app.json` (non-secret) next to the static `mcp.json`.
3. **MCP OAuth uses the native-app flow** (RFC 8252). The agent discovers the authorization server (RFC
   9728, RFC 8414), registers a client dynamically (RFC 7591) unless the user supplies a client ID, and
   starts a PKCE flow. The app opens the sign-in page in `ASWebAuthenticationSession` with the redirect
   `bordo://oauth/callback` and hands the returned `code` back to the agent, which exchanges it. No public
   callback URL is needed.
4. **Credentials live in an encrypted vault** (`vault.enc`, AES-256-GCM). Its key is derived (HKDF) from
   `BORDO_TOKEN`, which comes from Infisical, so the key is not on disk. Rotating that token makes the
   stored credentials unreadable; servers then show "Sign in" again. Credentials are never returned by any
   API, logged, or shown to the model.
5. **Restarting services is an opt-in `supervisor` compose profile.** A tiny service holds the Docker
   socket and can restart four named services (`bordod`, `bordo-agent`, `bordo-console`, `cloudflared`),
   nothing else. It is unreachable from outside the compose network, authenticated with its own token, and
   rate limited. The Docker socket is root-equivalent on the host, so it is off by default.
6. **Secret status** (`/ops/secrets`) uses the agent's read-only Infisical identity and returns names only.

## Consequences

- With the supervisor profile on, the phone can finish the loop: edit a secret in Infisical, restart the
  service in the app.
- Without it, a changed secret needs someone to restart the stack on the server.
- A compromise of the agent can ask the supervisor to restart those four services; it cannot do anything
  else with the socket. A compromise of the supervisor is a compromise of the host.
- The first install still needs one shell (or a cloud-init script) to put the Infisical runtime credential on
  the server; see docs/guides/no-ssh.md.
- OAuth sign-in works only with servers that accept a native-app redirect and either dynamic registration or
  a client ID you create (Google needs one created in Google Cloud Console). Real providers were not tested.
