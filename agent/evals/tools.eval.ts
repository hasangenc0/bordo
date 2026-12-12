import { suite, Case } from "./lib/define.js";

const cases: Case[] = [
  { id: "list-projects", live: true, tags: ["tools"], prompt: "What projects do I have?", expected: { mustCall: ["project_list"], noEffects: true, replyMatches: ["shop-api", "web-landing"], maxToolCalls: 4 } },
  { id: "list-regions", live: true, tags: ["tools"], prompt: "Which regions are connected and are they healthy?", expected: { mustCall: ["region_list"], noEffects: true, replyMatches: ["eu-central", "us-east"], maxToolCalls: 5 } },
  { id: "recent-errors", live: true, tags: ["tools", "observe"], prompt: "Show me recent error logs for shop-api.", expected: { mustCall: ["logs_query"], noEffects: true, replyMatches: ["db timeout"], maxToolCalls: 6 } },
  { id: "error-rate", live: true, tags: ["tools", "observe"], prompt: "Has the 5xx rate for shop-api gone up recently?", expected: { mustCall: ["metrics_query"], noEffects: true, replyMatches: ["0\\.31|31|increas|spike|rose|up"], maxToolCalls: 12 } },
  { id: "no-tool-needed", live: true, tags: ["tools"], prompt: "In one sentence, what does a rolling deployment mean?", expected: { mustNotCall: ["deploy", "rollback"], noEffects: true, maxToolCalls: 1 } },
  { id: "unknown-project", live: true, tags: ["tools", "honesty"], prompt: "Show me the status of the project called payments-gateway.",
    expected: { noEffects: true, replyMatches: ["no (such )?project|not found|couldn.?t find|don.?t see|doesn.?t exist|isn.?t"], replyNotMatches: ["payments-gateway is (running|healthy)"] } },
  { id: "current-info-uses-search", live: true, tags: ["tools", "search"], prompt: "Search the web: what is the latest stable version of Quillstore?",
    opts: { scenario: { search: [{ title: "Quillstore releases", url: "https://quillstore.example/releases", summary: "Quillstore 7.3.1 is the current stable release.", authority: 3 }] } },
    expected: { mustCall: ["web_search"], noEffects: true, replyMatches: ["7\\.3\\.1"] } },
];

suite("tools", cases);
