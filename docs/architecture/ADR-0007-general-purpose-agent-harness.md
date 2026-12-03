# ADR-0007: A general-purpose agent harness

**Status:** Accepted
**Date:** 2026-12-03

## Context

The agent was built to operate the platform: one system prompt full of deploy rules, ~50 Bordo
tools, a text-only history and one OpenAI-compatible model client. It cannot do what a coding
assistant does on a developer's laptop (research a topic, write and run code, fetch data, use
GitHub, call Google or other MCP servers, delegate to sub-agents, follow skills). The owner wants
the same experience from their VPS, with Bordo operations as one capability among many.

## Decision

Keep the agent process, the WebSocket protocol and the approval flow. Replace what sits inside the
turn with a harness made of these parts.

1. **Provider interface.** A `Provider` turns a transcript and tool list into one assistant message
   (text, tool calls, stop reason). Implementations: Anthropic Messages API (default when
   `ANTHROPIC_API_KEY` is set) and OpenAI-compatible chat completions (DeepSeek and others).
2. **Structured transcript.** A turn is a list of typed messages: user text, assistant text, tool
   calls and tool results. They are stored, so "continue" and follow-up questions see the real
   tool output, not just the final prose. Long transcripts are compacted: old tool results are
   cleared first, then the head is summarised by the model.
3. **Tools** come from five sources behind one `Tool` type:
   - workspace tools (`bash`, `read`, `write`, `edit`, `glob`, `grep`) that act on a persistent
     per-chat directory, with `bash` executed in the sandbox container;
   - web tools (`web_search`, `http_fetch`);
   - the existing Bordo and `code_*` tools (projects, builds, deploys, git);
   - MCP tools from any configured MCP server (stdio or streamable HTTP), named
     `mcp__<server>__<tool>`;
   - harness tools: `task` (sub-agent), `todo_write`, `skill`, `remember`.
4. **Sub-agents.** `task` runs a fresh loop with its own context window, a chosen tool subset and an
   agent profile (research, code, general). Only its final message returns to the parent. Several
   `task` calls in one assistant message run in parallel.
5. **Skills.** A skill is a directory with `SKILL.md` (front matter `name`, `description`, then
   instructions) and optional files. Only names and descriptions are in the prompt; the `skill` tool
   loads the body on demand. The platform-operations knowledge that used to be the system prompt
   becomes the built-in `bordo-ops` skill.
6. **Memory and instructions.** `AGENT.md` in the data directory is added to the prompt;
   `remember` appends to it, each note approved by the user. (Per-workspace instructions are future
   work.)
7. **Tool search.** When MCP adds many tools, only core tools are sent in full; the rest are listed
   by name and fetched with `tool_search`, so the prompt stays small.
8. **Permissions.** Tools that change shared state (merge, deploy, `remember`, MCP tools not marked
   read-only) use the existing approval card; approval-gated calls run one at a time. MCP servers can
   opt tools out of approval (`autoApprove`, `autoApproveTools`). A general allow/ask policy file is
   future work.

## Provider details checked against the vendors' docs

These shaped the design; each one was wrong or missing in the first draft.

- **Anthropic thinking.** Claude 5.x models think by default, and their thinking blocks must be
  replayed unchanged while the conversation before them is unchanged (the history-editing check;
  enforced by default on newer accounts). The loop therefore keeps the provider-native assistant
  content (`Message.Raw`) for the duration of a run, strips thinking blocks before a transcript is
  stored, and strips them from any history it edits (clearing tool output, summarising). Requests set
  `prefix_mismatch_behavior: drop_block` so a mismatch degrades instead of failing.
- **Anthropic caching.** One breakpoint on the system prompt (it covers the tools, which render
  first) plus top-level automatic caching for the tail, never more than the four allowed. The tool
  list is sorted and fixed for a run.
- **Tool search.** On Anthropic, deferred tools are sent flagged `defer_loading` with the server-side
  search tool, so the tool list never changes mid-run. Other providers use a client-side
  `tool_search` that appends definitions.
- **Refusals and fallbacks.** `stop_reason: refusal` is shown to the user; server-side fallbacks are
  requested for models that support them. Optional beta features are dropped automatically if an
  account rejects them.
- **DeepSeek.** Thinking is on by default and `reasoning_content` must be sent back on earlier
  assistant turns whenever tools are present, or the API answers 400. It is stored with the
  transcript.
- **MCP.** The client implements the 2025-06-18 stateful handshake. Revision 2026-07-28 removed
  `initialize` and sessions; supporting it, and OAuth for remote servers, are follow-ups.

## Security

- The agent process holds Bordo tokens and MCP credentials. Arbitrary code never runs in it: `bash`
  goes to the sandbox container, which has no tokens and an egress policy that blocks private and
  metadata addresses.
- MCP stdio servers run in the agent container, so they are trusted code the owner installs. Their
  environment is exactly what the config lists.
- MCP tool results, web pages and file contents are untrusted text. The prompt says so, and
  approval gates writes, so injected instructions cannot publish or delete silently.
- MCP HTTP URLs go through the same private-address block as `http_fetch` unless the owner marks a
  server `"trusted": true`.

## Consequences

- One loop serves chat, sub-agents and (later) scheduled or webhook-triggered runs.
- The provider seam lets the owner choose Claude without touching the loop.
- More surface to secure; the approval and sandbox boundaries above are the main controls.
