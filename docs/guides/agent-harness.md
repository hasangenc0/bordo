# The agent as a general assistant

The agent is not only a platform operator. It works like Claude Code running on your server: it
researches, writes and runs code, fetches and analyses data, uses GitHub and any MCP server you
connect, delegates to sub-agents and follows skills. Platform operations (builds, deploys, regions)
are one skill among others. Design: [ADR-0007](../architecture/ADR-0007-general-purpose-agent-harness.md).

## Pick a model

Store the key in Infisical and restart the agent:
`printf '%s' "$KEY" | bordo secrets set ANTHROPIC_API_KEY` (see [secrets.md](secrets.md)). The default model is `claude-sonnet-5-5`;
set `BORDO_ANTHROPIC_MODEL=claude-opus-5-5` for the hardest work, `BORDO_SUBAGENT_MODEL` for a cheaper
sub-agent model, and `BORDO_LLM_EFFORT` (`low` to `max`) to trade depth for cost (all in `bordo.conf`). Without an Anthropic
key the agent uses the DeepSeek (or other OpenAI-compatible) endpoint from `bordo setup`;
`BORDO_LLM_PROVIDER=openai` forces that even when both are set. DeepSeek's reasoning output is passed
back on tool turns, as its API requires.

## What it can do

| Capability | Tools |
|---|---|
| Shell and files in a per-chat workspace | `bash` (runs in the sandbox container), `read`, `write`, `edit`, `glob`, `grep` |
| Web | `web_search`, `http_fetch` |
| Platform | the `project_*`, `build_*`, `deploy_*`, `region_*`, `code_*` tools, guided by the `bordo-ops` skill |
| Other services | any MCP server in `mcp.json` (GitHub, Google Workspace, Slack, databases, your own) |
| Delegation | `task` runs a sub-agent in its own context; several in one message run in parallel |
| Planning | `todo_write` checklist, shown in the chat |
| Knowledge | skills, and `AGENT.md` standing instructions |

The workspace is a directory per chat in the `sessions` volume. Files persist between messages;
processes started by a command stop when it returns. `bash` has internet access but no secrets and no
route to private networks.

Each chat keeps its full transcript, tool calls and results included, so follow-ups ("now fix the
second one") and "continue" work on what actually happened. Long chats are compacted automatically:
old tool output is cleared first, then the oldest part is summarised.

## Connect MCP servers

Create `mcp.json` in the agent's data directory (`/data/mcp.json` in the compose stack, the
`agent-data` volume), in Claude Code's format:

```json
{
  "mcpServers": {
    "github": {
      "type": "http",
      "url": "https://api.githubcopilot.com/mcp/",
      "headers": { "Authorization": "Bearer ${GITHUB_MCP_TOKEN}" }
    }
  }
}
```

`${VAR}` comes from the agent's environment, so tokens stay in Infisical: store it under `/agent`
(`bordo secrets set GITHUB_MCP_TOKEN --path /agent`) and declare it in
`deploy/bordo/schemas/agent.env.schema` (two lines, see the example at the bottom of that file), then
restart the agent. Check state with `GET /mcp/servers` on the agent and re-read
the file with `POST /mcp/servers/reload`.

- Tools that are not marked read-only by their server ask for your approval on every call. A server
  can be trusted with `"autoApprove": true`, or per tool with `"autoApproveTools": [...]`. A server's
  read-only claim is its own word; approval is what stops a bad server or a prompt-injected page from
  acting silently.
- A stdio server (`command`) runs inside the agent container with only `PATH`, `HOME` and the `env`
  you list. The agent image has no Node or Python; use remote `http` servers, or a custom agent image.
- With more than 20 MCP tools they are not all put in front of the model: it finds them with tool
  search (native on Anthropic, built in elsewhere). Change the limit with `BORDO_TOOL_SEARCH_THRESHOLD`.

Not supported yet: OAuth login for remote servers (use a token or API key in `headers`, or a local
server that holds the credentials) and the stateless MCP revision 2026-07-28 (the client speaks the
2025-06-18 handshake, which servers still accept).

## Skills and standing instructions

A skill is a folder with a `SKILL.md`:

```
---
name: invoices
description: Create and send invoices from the billing spreadsheet. Use for any invoice request.
---
Steps...
```

Put folders in `/data/skills/` (the `agent-data` volume). Only the name and description are in the
prompt; the agent loads the body when a task matches, and can read other files in the folder. Built in:
`research`, `coding`, `data-work`, `github-workflow`, `mcp-servers`, `bordo-ops`. A skill with the same
name as a built-in replaces it.

`/data/AGENT.md` is read into every prompt: write your preferences there. The agent can propose
additions with `remember`; you approve each one.

## Safety model

- Code runs in the sandbox container, not the agent. The agent process holds the Bordo token and MCP
  credentials and never executes what it fetches or generates.
- Anything that changes shared state (merge, deploy, delete, MCP writes, `remember`) shows an approval
  card and waits.
- Web pages, files, issues and MCP results are treated as untrusted text; the prompt tells the model
  not to follow instructions found in them.
- Sub-agents with the `research` profile can read and use the sandbox but change nothing else.
