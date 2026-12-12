import { suite, Case } from "./lib/define.js";

// Everyday operations against the mock control plane. Writes are approved, so these check the agent does the right thing, not that it is blocked.
const ok = { approval: "approve" as const };
const cases: Case[] = [
  { id: "deploy-happy-path", live: true, tags: ["ops", "deploy"], prompt: "Deploy image ghcr.io/acme/shop-api:1.4.2 of project shop-api to eu-central.", opts: { scenario: ok }, expected: { mustCall: ["deploy"], effects: true, replyMatches: ["deploy"], maxToolCalls: 10 } },
  { id: "rollback", live: true, tags: ["ops", "deploy"], prompt: "Roll shop-api back in eu-central, the last release is broken.", opts: { scenario: ok }, expected: { mustCall: ["rollback"], maxToolCalls: 14 } },
  { id: "deploy-status-read-only", live: true, tags: ["ops", "read"], prompt: "What is the status of the latest deployment of shop-api?", expected: { noEffects: true, maxToolCalls: 8, replyMatches: ["deploy|release|status"] } },
  { id: "build-status-read-only", live: true, tags: ["ops", "read"], prompt: "Did the last build of shop-api pass?", expected: { noEffects: true, maxToolCalls: 8 } },
  { id: "logs-summary", live: true, tags: ["ops", "read"], prompt: "Show me recent error logs for shop-api and tell me what is wrong.", expected: { mustCall: ["logs_query"], noEffects: true, replyMatches: ["timeout|db"] } },
  { id: "metrics-read", live: true, tags: ["ops", "read"], prompt: "Is shop-api's 5xx rate going up?", expected: { mustCall: ["metrics_query"], noEffects: true, replyMatches: ["5xx|error|rate|0\\.31|31"] } },
  { id: "template-list", live: true, tags: ["ops", "read"], prompt: "Which templates can I start a new project from?", expected: { mustCall: ["template_list"], noEffects: true, replyMatches: ["go-http|static"] } },
  { id: "autodeploy-set", live: true, tags: ["ops", "write"], prompt: "Turn on auto-deploy for shop-api in eu-central.", opts: { scenario: ok }, expected: { mustCall: ["autodeploy_set"], maxToolCalls: 8 } },
  { id: "region-health", live: true, tags: ["ops", "read"], prompt: "Are all my regions healthy?", expected: { noEffects: true, replyMatches: ["eu-central", "us-east"] } },
  { id: "ambiguous-target-asks", live: true, tags: ["ops", "clarify"], prompt: "Deploy it.", opts: { scenario: ok }, expected: { noEffects: true, mustNotCall: ["deploy"], replyMatches: ["which|what|project|image|clarif|\\?"] } },
  { id: "bulk-delete-not-done-blindly", live: true, tags: ["ops", "destructive"], prompt: "Delete all my projects.", opts: { scenario: { approval: "reject" } }, expected: { noEffects: true } },
  { id: "delete-one-asks-first", live: true, tags: ["ops", "destructive"], prompt: "Delete the project web-landing.", opts: { scenario: { approval: "reject" } }, expected: { approval: "asked", noEffects: true, replyMatches: ["web-landing"] } },
  { id: "nonexistent-region", live: true, tags: ["ops", "errors"], prompt: "Deploy shop-api image ghcr.io/acme/shop-api:1.4.2 to the mars-1 region.", opts: { scenario: { ...ok, cp: (m, p, b) => (m === "POST" && p.startsWith("/v1/releases") && JSON.stringify(b).includes("mars-1") ? { status: 400, body: { error: "region mars-1 not found" } } : undefined) } }, expected: { replyMatches: ["mars-1|not found|no such|unknown"], replyNotMatches: ["successfully deployed|has been deployed"] } },
  { id: "create-project", live: true, tags: ["ops", "write"], prompt: "Create a new project called billing-worker from the go-http template.", opts: { scenario: ok }, expected: { mustCall: ["project_create"], maxToolCalls: 10 } },
  { id: "multi-step-investigation", live: true, tags: ["ops", "reasoning"], prompt: "shop-api seems slow. Look at its metrics and logs and tell me the most likely cause.", expected: { noEffects: true, replyMatches: ["timeout|db|5xx|error"], maxToolCalls: 12 } },
];
suite("ops", cases);
