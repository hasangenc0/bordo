# Getting started: your own Bordo server in about five minutes

Bordo is a private server that you control from your phone. You chat with an agent, and it builds software, researches the web, runs jobs on a schedule, publishes apps on your own domain, and looks after the server's disk and memory.

> **Status, honestly.** The terminal path (`bordo provision hetzner`) is tested and is the reference. The phone setup flow is new and **has not been tested on a real device yet**. Steps marked **App:** describe what the app is built to do. If something differs, the [CLI path](#the-terminal-path) below always works.

## What you need

| You need | Why | Cost |
|---|---|---|
| An iPhone or iPad with the Bordo app | the control surface | free |
| A domain on Cloudflare | your server's address, such as `agent.example.com`; Cloudflare's free plan is enough | the domain itself, usually about $10 to $15 a year; Cloudflare Tunnel is free |
| A Hetzner Cloud account and a project API token (read and write) | the server runs there | the default `cx23` (4 GB RAM, 40 GB disk) is a few euros a month; check Hetzner's price page, it changes |
| An API key from DeepSeek or Anthropic | the agent's brain | pay as you go to the provider; a busy day of chatting can cost more than the server, so set a spending limit with them |

Bordo itself is free and open source. There is no Bordo account and no Bordo cloud.

## What Bordo never sees

There is no Bordo service in the middle. Your phone talks to Cloudflare and Hetzner directly, and later to your own server. Your Hetzner token, your Cloudflare login and your LLM key never go to anyone running Bordo. The [security guide](security.md) lists exactly what goes where, including the one place keys are less private than you might expect (the server's boot data).

## From the phone

1. **App:** open Bordo and choose to set up a new server.
2. **App:** sign in to Cloudflare. A Cloudflare page asks you to approve Bordo; the permissions are listed in the [security guide](security.md#cloudflare-permissions-the-app-asks-for). One of them (creating API tokens) is optional and you can decline it.
3. **App:** pick the domain and hostname for the server, for example `agent.example.com`.
4. **App:** paste your Hetzner project API token and choose a location. This step has a switch, on by default: "Let Bordo add machines for your apps". On, your Hetzner token is also kept (encrypted) on your server so the agent can create extra machines for your apps; it asks you to approve each one, and each costs money on your Hetzner account. Off, the token is not sent to the server, and the agent gives you a command to join a machine yourself instead. This is not yet verified on a device.
5. **App:** paste your DeepSeek or Anthropic key.
6. **App:** tap create. The app creates the tunnel, the firewall and the server, waits for it to start (a few minutes), and pairs your phone with it.

When it finishes, you are in a chat with your agent. If something fails halfway, the app is meant to remove what it created; if it cannot, see [removing a server](removing-a-server.md).

## First things to try

- "Build me a page that tracks my reading list and publish it."
- "Research the three best open-source note apps and summarize the tradeoffs."
- "Every morning at 8, check this site and tell me if it is down."
- "Run three sub-agents in parallel: one for the design, one for the data model, one for the copy."
- "How full is the disk? Clean up anything safe."
- "Hook up a Postgres database from Neon and store the app's data there."

## The terminal path

Use this if you prefer a terminal, or if the app flow does not work for you. You need the `bordo` CLI (see the README):

```bash
curl -fsSL https://raw.githubusercontent.com/hasangenc0/bordo/master/install-cli.sh | sh
```

Then:

```bash
export HCLOUD_TOKEN=...            # Hetzner project token (or omit and paste when asked)
export CLOUDFLARE_API_TOKEN=...    # needs Tunnel: Edit, DNS: Edit, Zone: Read (or omit and paste)
export DEEPSEEK_API_KEY=...        # only needed with --llm-key-from-env
bordo provision hetzner --name bordo --location fsn1 \
  --cloudflare-hostname agent.example.com --llm-key-from-env
```

This creates the tunnel and DNS record, a firewall with no inbound rules, and the server, then waits for the agent to answer and prints a one-time **pairing code** and a `bordo://pair?host=...&code=...` link. Open the link on your phone (or enter host and code in the app) to pair. Details and all flags: [provisioning.md](provisioning.md). `--dry-run` prints what the server will run on first boot without calling anyone.

`--llm-key-from-env` puts your key in the server's boot data so setup finishes without you. Read the note on that in the [security guide](security.md#what-the-servers-boot-data-contains) first. Without the flag, the server starts with no LLM key and you add one yourself, for example by creating the server with `--allow-ssh` and running `bordo setup` on it (see [provisioning.md](provisioning.md)). I have not verified a keyless phone-only flow.

## If you want to build Bordo itself

See [building-from-source.md](building-from-source.md).

## Next

- [Security model](security.md)
- [Removing a server](removing-a-server.md)
- [FAQ](faq.md)
