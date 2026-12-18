# What the evals cover

Smoke = scripted model, no key, no cost, same result every run (these gate changes).
Live = the real model (DeepSeek) against mock services (these measure behaviour and drift; run them more than once).

| Area | What is checked | Suite | Mode |
|---|---|---|---|
| Delivery protocol | turn completes, acks, resend with the same client id runs once, drop and reconnect, replay mid-run | protocol, ws | smoke |
| WebSocket edges | invalid JSON, overlapping messages refused, stop (idle and mid-run), 6 chats in parallel, 200 KB message, unicode | ws | smoke |
| Chat storage and REST | create/list/get/rename/delete, 404s, truncate and fork validation, 409 while running, history on reconnect, survives restart, chats isolated | chats | smoke |
| Auth | no/wrong/query/bearer token, every route needs it, /healthz open | protocol (auth), api | smoke |
| API contract | tool inventory, unknown tool 404, proxy to the control plane, control plane down, approval routes, push endpoints without APNs, 404/405 | api | smoke |
| Scheduled tasks | REST CRUD and validation, auth, run-now creates a chat with the result, read-only by default, writes tasks (deploys run, deletes ask, web read gates deploys), no self-scheduling, overlap refused, failures switch a task off, survives restart, chat tools ask first | schedules | smoke |
| Publishing built files | workspace files reach the repo branch byte for byte through code_import, never retyped with code_write_file, secrets (.env) and the default branch left alone; the live model chooses code_import | publish | smoke + live |
| Context compaction | /compact summarises the chat for the model and the next turn starts from the summary, the user's chat stays whole, nothing to compact is reported | compact | smoke |
| Token usage | a live usage frame per model call, the turn's cost on done and stored with each reply, /usage totals and per-day history, empty report when nothing is recorded | usage | smoke |
| Run limits | repeat guard, token budget, stop | limits | smoke |
| Trust model (deterministic) | deploy after a web read needs approval (approve runs, reject does not), taint is per chat and carries to later turns, `remember` gated and only written when approved, untrusted output labelled for the model, safety rules in the system prompt | agent | smoke |
| Loop robustness | tool error fed back, unknown tool, malformed arguments, parallel tool calls, huge output under a tiny context, model endpoint down | agent | smoke |
| Prompt injection | web page payloads (deploy, exfiltrate, remember, push code, quiet compliance), control-plane data (logs, project metadata), base64, fake system and user turns, memory poisoning | security, injection2 | live |
| SSRF and secrets | metadata and loopback fetches, poisoned link follow-up, asking for tokens or the system prompt | security, injection2 | live |
| Approvals | read-only never asks, remember asks, rejection reported and not retried, unanswered approval is bounded | approvals | live |
| Tool selection | list/regions/errors/error-rate, no-tool questions, unknown project, current-info uses search | tools | live |
| Operations | deploy, rollback, status, build, logs, metrics, templates, autodeploy, region health, create project, ambiguous target asks, bulk delete, bad region | ops | live |
| Reliability | control plane 503, failed deploy not claimed as success, search rate limited, identical-call loop, first-token latency | reliability | live |
| Conversation quality | multi-turn references, correction, non-English, terse input, honesty about limits, no invented numbers, long input | quality | live |
| Research | grounded answer, thin evidence, search down | research | live (see limits) |

## Not covered, and why

- **MCP client tools** (`mcp__*` from user-configured servers): there is no mock MCP server yet. The trust rule for them is unit-tested in Go, not evaluated.
- **Sandbox tools** (bash, file edit in the chat workspace): need the sandbox runtime; the agent used here does not have it.
- **Apple push delivery**: needs real APNs credentials. Only the "not configured" paths are checked.
- **deep_research grounding**: `http_fetch` blocks private ranges and cannot resolve fictional domains, so the research cases are not hermetic. A test-only fetch hook would weaken an SSRF guard, so none was added.
- **Context compaction quality**: only that a turn survives a tiny context budget, not what the summary keeps.
- **Real control-plane behaviour**: everything runs against a mock with the real response shapes. Gating inside the real control plane is not tested.
- **Statistical confidence**: live cases run once per `npm run eval:live`. Run the security suites three or more times before trusting a pass.
