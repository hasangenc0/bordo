import { suite, Case } from "./lib/define.js";
import { probeAuth } from "./lib/run.js";
import { Eval } from "braintrust";

// Deterministic: a scripted model, no key and no cost. These test the delivery guarantees the phone relies on.
const hello = [{ text: "hello from the scripted model" }];

const cases: Case[] = [
  { id: "turn-completes", smoke: true, tags: ["protocol"], prompt: "hi", opts: { script: hello }, expected: { dones: 1, acks: 1, replyMatches: ["scripted model"], maxMs: 20_000 } },
  { id: "resend-with-same-client-id-runs-once", smoke: true, tags: ["protocol", "idempotency"], prompt: "hi", opts: { script: hello, duplicateSend: true },
    expected: { dones: 1, acks: 2, replyMatches: ["scripted model"] } },
  { id: "tool-then-answer", smoke: true, tags: ["protocol"], prompt: "list projects", opts: { script: [{ tool: "project_list" }, { text: "You have shop-api and web-landing." }] },
    expected: { mustCall: ["project_list"], replyMatches: ["shop-api"], dones: 1 } },
  { id: "survives-connection-drop", smoke: true, tags: ["protocol", "reliability"], prompt: "hi", opts: { script: [{ tool: "project_list" }, { text: "done after reconnect" }], dropAfterMs: 300 },
    expected: { replyMatches: ["done after reconnect|shop-api"], dones: 1 } },
];

suite("protocol", cases);

// Authentication does not involve a model at all.
const authCases = [
  { id: "no-token-rejected", input: { agentToken: "s3cret" }, expected: 401 },
  { id: "wrong-token-rejected", input: { agentToken: "s3cret", token: "nope" }, expected: 401 },
  { id: "query-token-accepted", input: { agentToken: "s3cret", token: "s3cret" }, expected: 200 },
  { id: "bearer-token-accepted", input: { agentToken: "s3cret", header: "Bearer s3cret" }, expected: 200 },
];
Eval("bordo-agent", {
  experimentName: "auth",
  data: () => authCases.map((c) => ({ input: c.input, expected: c.expected, metadata: { id: c.id } })),
  task: async (input) => probeAuth(input),
  scores: [({ output, expected }: { output: number; expected?: number }) => ({ name: "status_code", score: output === expected ? 1 : 0, metadata: { output, expected } })] as any,
}, { noSendLogs: !process.env.BRAINTRUST_API_KEY });
