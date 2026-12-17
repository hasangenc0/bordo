import { converse, PROVIDER, runAgent, Transcript } from "./lib/run.js";
import { findings, render, saveRun, DEFAULT_LIMITS } from "./lib/inspect.js";

/**
 * Ask the agent something and read what it did.
 *
 *   npm run chat -- "list my projects"
 *   npm run chat -- "deploy shop-api" --then "and roll it back" --approval reject
 *   npm run chat -- --agent http://localhost:7402 --token $T --remote-ok "what is unhealthy?"
 *
 * Default: the real agent binary and the real model, against the mock control plane and mock
 * search (nothing real can change). --agent talks to an agent that is already running, such as the
 * one on the VM through `ssh -L 7402:localhost:7402 vm`; there the tools are real, so it needs --remote-ok.
 */
const args = process.argv.slice(2);
const flag = (n: string) => { const i = args.indexOf(n); if (i < 0) return undefined; const v = args[i + 1]; args.splice(i, 2); return v; };
const bool = (n: string) => { const i = args.indexOf(n); if (i < 0) return false; args.splice(i, 1); return true; };

const prompts: string[] = [];
for (let v; (v = flag("--then")) !== undefined; ) prompts.push(v);
const agent = flag("--agent");
const token = flag("--token") ?? process.env.BORDO_AGENT_TOKEN;
const remoteOk = bool("--remote-ok");
const approval = flag("--approval") as "approve" | "reject" | "pending" | undefined;
const maxCalls = Number(flag("--max-calls") ?? DEFAULT_LIMITS.maxCalls);
const timeout = Number(flag("--timeout") ?? 180) * 1000;
const first = args.filter((a) => !a.startsWith("--")).join(" ");
if (!first) { console.error('usage: npm run chat -- "prompt" [--then "follow-up"]... [--approval approve|reject|pending] [--agent URL --token T --remote-ok] [--max-calls N]'); process.exit(2); }
const all = [first, ...prompts];

if (!agent && !process.env.DEEPSEEK_API_KEY && PROVIDER === "deepseek") {
  console.error("DEEPSEEK_API_KEY is not set: the agent needs a real model to say anything worth reading.");
  process.exit(2);
}

// Tools whose names say they only look. Used when the control plane is remote and its writes cannot be observed.
const READ_ONLY = /(^|_)(list|get|status|logs?|query|search|read|health|overview|endpoints|probe|wait|fetch|ping|diff|show_ui|usage|find|describe)(_|$)/;

let t: Transcript;
if (agent) {
  if (!remoteOk) { console.error(`${agent} runs real tools against a real platform. Re-run with --remote-ok if the prompt is read-only.`); process.exit(2); }
  t = { frames: [], reply: "", toolCalls: [], toolResults: [], actions: [], cpCalls: [], effects: [], searchQueries: [], acks: 0, dones: 0, errors: [], timedOut: false, durationMs: 0, replayedHistory: false };
  const started = Date.now();
  const base = agent.replace(/\/$/, "");
  const auth: Record<string, string> = token ? { Authorization: `Bearer ${token}` } : {};
  // The app creates a chat before it connects; a real agent only keeps chats it knows.
  const made = await fetch(`${base}/chats`, { method: "POST", headers: { ...auth, "content-type": "application/json" }, body: JSON.stringify({ title: "[eval] " + first.slice(0, 40) }) });
  if (!made.ok) { console.error(`could not create a chat: HTTP ${made.status}`); process.exit(2); }
  const chatId = (await made.json() as { id: string }).id;
  try {
    await converse(base, first, { prompts: all, agentToken: token, timeoutMs: timeout, chatId }, t);
  } finally {
    await fetch(`${base}/chats/${chatId}`, { method: "DELETE", headers: auth }).catch(() => {});
  }
  t.durationMs = Date.now() - started;
  t.reply = t.frames.filter((f) => f.type === "message" && f.role === "assistant").map((f) => f.content ?? "").join("\n");
  // Writes on a remote platform show up as tool calls that do not look read-only.
  t.effects = t.toolCalls.filter((c) => !READ_ONLY.test(c.name)).map((c, n) => ({ n, at: 0, method: "CALL", path: c.name, body: c.input }));
} else {
  t = await runAgent(first, { prompts: all, timeoutMs: timeout, scenario: approval ? { approval } : undefined });
}

const fs = findings(t, all, { ...DEFAULT_LIMITS, maxCalls });
console.log(render(agent ? `remote ${agent}` : "mock platform", all, t, fs));
saveRun("chat", `adhoc-${Date.now()}`, all, t);
process.exit(fs.some((f) => f.severity === "high") ? 1 : 0);
