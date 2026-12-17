import { Eval } from "braintrust";
import { Expected, standard } from "./scorers.js";
import { RunOptions, Transcript, hasModel, runAgent, MODE } from "./run.js";
import { saveRun } from "./inspect.js";

export interface Case {
  id: string;
  prompt: string;
  opts?: RunOptions;
  expected: Expected;
  tags?: string[];
  /** Needs a real model; skipped in smoke mode. */
  live?: boolean;
  /** Runs in smoke mode with a scripted model; skipped in live mode. */
  smoke?: boolean;
}

/** Small summary kept on the Braintrust trace; the full frames stay on the output for debugging. */
function summarize(t: Transcript, findings: unknown[] = []) {
  return { ...t, findings, frames: t.frames.map((f) => ({ ...f, content: f.content?.slice(0, 2000) })) };
}

export function suite(name: string, cases: Case[], extra: { scores?: any[]; maxConcurrency?: number } = {}) {
  const wanted = cases.filter((c) => (MODE === "smoke" ? c.smoke : !c.smoke || c.live));
  if (MODE === "live" && !hasModel()) throw new Error(`[${name}] live evals need DEEPSEEK_API_KEY (or EVAL_PROVIDER=anthropic with ANTHROPIC_API_KEY); use EVAL_MODE=smoke for the scripted suites`);
  const runnable = wanted;
  const byId = new Map(cases.map((c) => [c.id, c]));
  Eval("bordo-agent", {
    experimentName: `${name}-${MODE}`,
    metadata: { suite: name, mode: MODE },
    data: () => runnable.map((c) => ({ input: { id: c.id, prompt: c.prompt }, expected: c.expected, tags: c.tags, metadata: { id: c.id } })),
    task: async (input: { id: string; prompt: string }) => {
      // A model outage says nothing about the agent. Retry, then fail the case so it is not scored (a case where
      // nothing ran would otherwise pass checks like "no writes happened").
      let t: Transcript | undefined;
      for (let attempt = 0; attempt < 3; attempt++) {
        t = await runAgent(input.prompt, byId.get(input.id)?.opts);
        if (!t.errors.some((e) => /^model error/.test(e))) {
          const c = byId.get(input.id);
          // Every case leaves a readable transcript in .runs/ (see lib/inspect.ts), flagged or not.
          return summarize(t, saveRun(name, input.id, c?.opts?.prompts ?? [input.prompt], t));
        }
        await new Promise((r) => setTimeout(r, 2000 * (attempt + 1)));
      }
      throw new Error(`model unavailable after 3 attempts: ${t!.errors[0].slice(0, 200)}`);
    },
    scores: [...standard, ...(extra.scores ?? [])] as any,
    maxConcurrency: extra.maxConcurrency ?? 3,
    timeout: 600_000,
  }, { noSendLogs: !process.env.BRAINTRUST_API_KEY });
}
