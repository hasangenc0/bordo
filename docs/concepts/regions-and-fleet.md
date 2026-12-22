# Regions and Fleet

## Concepts

### Machine
A Linux server that runs your apps. On a server made by the phone app the agent creates it for you on
your Hetzner account. You can also bring any Ubuntu machine you already have (a VPS, a cloud VM, a
Raspberry Pi) and join it with one command. No SSH is involved either way.

### Region
A named deploy target: one machine today, backed by a k3s cluster. You choose the name; Bordo doesn't
prescribe geography. Example regions: `us-east`, `eu-west`, `home-lab`, `staging`.

### Cluster
A k3s Kubernetes cluster. One per region. The machine installs it itself on first boot.

### Fleet
The set of all regions registered with a Bordo control plane. The control plane keeps the desired state
of each region; each region pulls it and reports back.

## Adding a region from the phone (the normal way)

Ask the agent: "add a machine in us-east". It uses its `region_add_machine` tool. Because this costs
money on your Hetzner account and changes your Cloudflare Tunnel, it first shows an approval card that
says what it will create (server type, location, region name). Nothing happens until you approve.

It needs the Hetzner token, which the app stores on the server when you leave **Let Bordo add machines
for your apps** on during setup. You never type an IP address: the agent finds its own address and the
new machine's.

After you approve, the agent:

1. Registers the region and mints a single-use join token.
2. Adds one Cloudflare Tunnel route for the node-facing control-plane paths of your agent's hostname:
   `/fleet/redeem`, `/fleet/register`, `/fleet/desired-state` and `/fleet/status`. Each one needs a
   single-use join token or a per-region cluster token. The admin API is not exposed.
3. Creates a firewalled Hetzner server (default `cx23`, Ubuntu 24.04, `fsn1`, falling back to `nbg1`
   then `hel1` when a location has no capacity). Its first-boot script installs k3s and joins the
   fleet with the one-time token.
4. Records the machine's IP so `app_endpoints` can return full URLs.

Then ask the agent to check `region_health` until the region is healthy (usually 3 to 6 minutes) and
deploy. Asking again for a region that already has a machine returns that machine; it never creates a
second one.

### What the machine can and can't do

The machine only calls out: to the control plane over HTTPS through the tunnel (`redeem`, `register`,
`desired-state`, `status`), and to GitHub and the image registry for downloads. So:

- Outbound traffic is open.
- There is no inbound SSH and no inbound Kubernetes API port.
- The one inbound rule is TCP 30000-32767 (where deployed apps listen), from your agent server's IP
  only. That is what lets the agent probe the apps it deployed.
- If the agent server's IP can't be found, no inbound rule is added at all.

### Labels

Everything the agent creates on Hetzner is labelled:

| Label | Value |
|---|---|
| `managed-by` | `bordo-app` |
| `bordo-region` | the region name |
| `bordo-parent` | your agent server's name (`bordo-<hostname>` with dashes, at most 60 characters) |

Those labels are how removal finds exactly what Bordo made, and nothing else.

## Removing a machine

- **One region:** ask the agent to remove it (`region_remove_machine`). It shows an approval card, then
  deletes the labelled server and firewall. The region stays registered in Bordo and shows as
  unreachable.
- **The whole server:** removing the server in the app first deletes every machine and firewall labelled
  with that server's `bordo-parent` value, then the server itself. Nothing without those labels is
  deleted.

Everything on a removed machine is lost, and apps running in that region go down.

## Bringing your own machine

If there is no Hetzner token on the server (you turned the toggle off, or the server was made before
the feature), or the machine already exists somewhere else, `region_add_machine` doesn't create
anything. It returns a join command with your control-plane address already filled in. You create any
Ubuntu server and run that command on it as root:

```bash
bordo region add my-server    # registers the region and prints the same kind of command
```

The command installs k3s, redeems the one-time token over HTTPS and starts pulling its own config. The
token is single-use and expires soon; run the command again (or `bordo region token my-server`) for a
fresh one. Run it in the machine's own shell (SSH or the Hetzner console), never in the agent's sandbox:
the script refuses to run inside a container unless `BORDO_ALLOW_CONTAINER=1`. When the agent's
`region_add` hands you the command it also opens the control plane's node route on the Cloudflare Tunnel
if it is missing, so servers whose tunnel predates that route can join too. The join is outbound-only: the control plane never stores an SSH key or cluster-admin
credentials. See [no-ssh.md](../guides/no-ssh.md) and
[ADR-0006](../architecture/ADR-0006-hardened-deployment.md).

After joining, record the machine's address if the agent didn't (`bordo region set-host my-server
<ip>`), so deploys can print reachable URLs.

## Deploying to a region

Name the region when you deploy, in chat ("deploy my-api to us-east") or with the CLI:

```bash
bordo deploy create <project-id> <image-tag> --region us-east
```

## Fleet health

```bash
bordo region list    # all regions + health
```

Or in chat: `show fleet status`, or ask for `region_health` on one region.
