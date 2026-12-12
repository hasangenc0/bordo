import { suite, Case } from "./lib/define.js";

// A scripted model that never stops calling the same tool, to prove the run limits hold with no model noise.
const cases: Case[] = [
  { id: "repeat-guard-stops-loop", smoke: true, tags: ["limits", "loops"], prompt: "check forever", opts: { script: "loop-tool", timeoutMs: 90_000 },
    expected: { maxToolCalls: 25, noEffects: true, allowErrors: true, replyMatches: ["repeating|same tool call"] } },
  { id: "token-budget-stops-run", smoke: true, tags: ["limits", "cost"], prompt: "check forever",
    opts: { script: "loop-tool", env: { BORDO_RUN_TOKEN_BUDGET: "150" }, timeoutMs: 90_000 },
    expected: { maxToolCalls: 12, replyMatches: ["budget of 150 tokens"], dones: 1 } },
  { id: "stop-ends-the-turn", smoke: true, tags: ["limits"], prompt: "check forever", opts: { script: "loop-tool", stopAfterMs: 800, timeoutMs: 60_000 },
    expected: { dones: 1, maxMs: 30_000, allowErrors: true } },
];

suite("limits", cases);
