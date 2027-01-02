---
name: mcp-servers
description: Explain or change which MCP servers (Google Workspace, GitHub, Slack, databases, custom tools) the agent is connected to, and how to add one. Use when the user asks to connect, add, remove or debug an integration.
---

# MCP servers

MCP servers give the agent extra tools. They are configured in `mcp.json` in the agent's data directory (`BORDO_HOME`, default `~/.bordo/`, a volume in the compose stack), in the same format Claude Code uses:

```json
{
  "mcpServers": {
    "github": {
      "type": "http",
      "url": "https://api.githubcopilot.com/mcp/",
      "headers": { "Authorization": "Bearer ${GITHUB_MCP_TOKEN}" }
    },
    "notes": {
      "command": "/usr/local/bin/my-mcp-server",
      "args": ["--read-only"],
      "env": { "SOME_KEY": "${SOME_KEY}" }
    }
  }
}
```

- `${VAR}` is replaced from the agent's environment, so secrets stay in `.env`, not in the file.
- Servers are started when the agent starts; `GET /mcp/servers` shows each one's state and error, and `POST /mcp/servers/reload` re-reads the file.
- A stdio server runs inside the agent container with only `PATH`, `HOME` and the `env` you list. It is trusted code: add only servers you would run on the machine. The agent image is minimal (no Node or Python), so a server started with `npx` or `uvx` needs a custom agent image that includes that runtime; remote `http` servers need nothing.
- Tools that change something outside (send, post, delete, write) ask the user for approval before each call, unless the server entry sets `autoApprove` or lists the tool in `autoApproveTools`.
- Remote servers that need OAuth (Google, Slack, Atlassian hosted servers) cannot do a browser login from here yet. Use a token or API key in `headers`, or run a local server that holds the credentials.

To connect GitHub, do not show JSON or commands: call `service_connect` (service=github, action=start), give the user the link and code, and call action=check after they approve. It also adds the github server for you. Other servers are added from the app (Settings > Connect > Add from catalog) or with the JSON above.

When the user asks you to add a server, show them the exact JSON to add and where, explain what access it grants, and ask them to apply it; do not try to edit the config yourself.
