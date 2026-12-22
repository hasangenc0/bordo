# Removing a server

Removing a server stops its charges and deletes everything on it. There is no undo and no automatic backup, so copy out anything you need first (see the [FAQ](faq.md)).

## From the app

App: open the server's settings and choose to remove it. The app is meant to delete the server, its firewall, the tunnel and the DNS record. It also deletes machines the agent added for your apps: every Hetzner server and firewall labelled `managed-by=bordo-app` and `bordo-parent=<this server's label>`, servers first and then their firewalls. Anything without both labels is left alone. Not yet verified against real Hetzner. This flow is not yet verified on a device; if it errors, use the CLI below, then check the list at the end.

## From the CLI

```bash
export HCLOUD_TOKEN=...            # Hetzner token for the project
export CLOUDFLARE_API_TOKEN=...    # only needed if the server has a tunnel
bordo provision destroy --name bordo
```

It deletes the server and its firewall, then the tunnel and DNS record that `bordo provision hetzner` created. It asks you to type the name first (`--yes` skips that) and refuses any server that was not created by `bordo provision`. A tunnel that is already gone is fine. It does not delete machines the agent added for your apps; delete those in the Hetzner console (look for the label `bordo-parent`).

## Servers you made by hand

`destroy` cannot find these. In each place, remove what you created:

- **Hetzner**: the server, then its Cloud Firewall (a firewall in use cannot be deleted first). Also any volumes or floating IPs you attached.
- **Cloudflare Tunnel**: Zero Trust, Networks, Tunnels, delete the tunnel.
- **Cloudflare DNS**: the CNAME for the agent hostname (and any app hostnames).
- **Cloudflare Access**: the applications, policies and service tokens, if you added them.
- **Cloudflare API tokens**: tokens you created for Bordo (My Profile, API Tokens), and the Connected Application (My Profile, Access Management, Connected Applications).
- **Infisical**: the project or secrets, if you used the Infisical backend ([secrets.md](secrets.md)).
- **LLM keys**: revoke or rotate the key you gave the server, since it was in the boot data.
- **Your phone**: remove the server in the app; the device token dies with the server.
