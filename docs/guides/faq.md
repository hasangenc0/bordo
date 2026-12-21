# FAQ

**What does it cost?** Bordo is free. You pay Hetzner for the server (the default `cx23` is a few euros a month; check their prices), your registrar for the domain, and your LLM provider per use. Cloudflare Tunnel is free. The LLM is the part that varies most: set a spending limit.

**Which regions?** Hetzner locations: `fsn1`, `nbg1`, `hel1`, `ash`, `hil`, `sin` (`--location`). Pick one near you. The default type needs 4 GB RAM and 40 GB disk or more.

**Can I use another cloud?** Not yet. Provisioning is Hetzner only. You can run Bordo on any Linux machine you set up yourself (see [running-with-the-cli.md](running-with-the-cli.md)), but that path is not the phone flow.

**What if the server dies?** The agent, your projects and chat history are on that server. If it is gone, they are gone. Create a new one and pair again; apps whose code is in Git can be rebuilt.

**Are there backups?** No automated backup yet. Hetzner offers paid server backups and snapshots in its console; turn them on if the data matters. Do not rely on Bordo for this today.

**Where does my data live?**
- Server: chats, projects, app data, the secret store (encrypted at rest, key on the same machine).
- Your phone: Cloudflare and Hetzner tokens (Keychain) and your device token.
- Cloudflare: the tunnel, DNS records and your domain.
- Your LLM provider: whatever you send the agent.
- Third-party databases or storage you connect: wherever they are.
- Bordo's authors: nothing.

**Is it safe?** Read the [security model](security.md), including the boot data note.

**The phone setup does not work.** It is new and untested on a device. Use the [terminal path](getting-started.md#the-terminal-path); the result is the same server.

**How do I remove it?** [removing-a-server.md](removing-a-server.md).
