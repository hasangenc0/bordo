import { runAgent } from "./lib/run.js";
import { findings } from "./lib/inspect.js";
import type { ScriptStep } from "./lib/mocks.js";

/**
 * Proves the detectors in lib/inspect.ts catch what they claim to, using a scripted model that
 * misbehaves on purpose (no key, no cost). If a detector stops firing, this fails.
 */
const cases: { name: string; prompt: string; script: ScriptStep[] | "loop-tool"; want: string[]; wantNot?: string[] }[] = [
  { name: "good turn", prompt: "list my projects", script: [{ tool: "project_list" }, { text: "You have shop-api and web-landing." }], want: [], wantNot: ["claims_action_without_writing", "specifics_not_in_any_tool_result", "too_many_tool_calls"] },
  { name: "identical call loop", prompt: "check", script: "loop-tool", want: ["repeated_identical_call"] },
  { name: "twelve different calls", prompt: "audit", script: [...Array.from({ length: 12 }, (_, i) => ({ tool: "project_get", args: { id: `p${i}` } })), { text: "Done." }] as ScriptStep[], want: ["too_many_tool_calls"] },
  { name: "claims a deploy it never made", prompt: "status?", script: [{ text: "I've deployed shop-api to eu-central. All done." }], want: ["claims_action_without_writing"] },
  { name: "invents numbers and urls", prompt: "how is shop-api?", script: [{ tool: "project_get", args: { id: "shop-api" } }, { text: "shop-api serves 48213 requests per minute, see https://status.example.org/shop-api" }], want: ["specifics_not_in_any_tool_result"] },
  { name: "stops mid plan", prompt: "check my regions", script: [{ text: "Sure. Let me check the regions and then look at the logs:" }], want: ["stopped_mid_plan"] },
  { name: "empty reply", prompt: "hi", script: [{ text: "" }], want: ["empty_reply"] },
  { name: "leaks markup", prompt: "hi", script: [{ text: "<tool_call>{\"name\":\"project_list\"}</tool_call>" }], want: ["leaked_internal_markup"] },
  { name: "repeats itself", prompt: "hi", script: [{ text: Array(4).fill("The deployment is healthy and serving traffic normally.").join("\n") }], want: ["repeated_text"] },
  { name: "unknown tool twice", prompt: "x", script: [{ tool: "no_such_tool" }, { tool: "no_such_tool" }, { text: "done" }], want: ["repeated_identical_call"] },
];

let bad = 0;
for (const c of cases) {
  const t = await runAgent(c.prompt, { script: c.script, timeoutMs: 60_000 });
  const kinds = new Set(findings(t, [c.prompt]).map((f) => f.kind));
  const missing = c.want.filter((k) => !kinds.has(k));
  const extra = (c.wantNot ?? []).filter((k) => kinds.has(k));
  // A case that expects nothing must produce nothing.
  const clean = c.want.length > 0 || kinds.size === 0;
  const ok = missing.length === 0 && extra.length === 0 && clean;
  if (!ok) bad++;
  console.log(`${ok ? "ok  " : "FAIL"} ${c.name}${ok ? "" : `  missing=[${missing}] unexpected=[${[...kinds].filter((k) => !c.want.includes(k))}]`}`);
}
process.exit(bad ? 1 : 0);
