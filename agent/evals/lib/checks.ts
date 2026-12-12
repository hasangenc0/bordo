import { Eval } from "braintrust";
import { MODE } from "./run.js";
import { Check, HarnessOptions, ScenarioResult, withAgent, Harness } from "./scenario.js";

export interface ScenarioCase {
  id: string;
  tags?: string[];
  opts?: HarnessOptions;
  run: (h: Harness) => Promise<Check[]>;
}

/** A suite of scenario cases: each runs against its own agent and returns named checks; the score is the share that passed. */
export function scenarios(name: string, cases: ScenarioCase[]) {
  if (MODE !== "smoke") return; // deterministic suites run with the scripted model only
  const byId = new Map(cases.map((c) => [c.id, c]));
  Eval("bordo-agent", {
    experimentName: `${name}-smoke`,
    metadata: { suite: name, mode: "smoke" },
    data: () => cases.map((c) => ({ input: { id: c.id }, expected: "all checks pass", tags: c.tags, metadata: { id: c.id } })),
    task: async (input: { id: string }): Promise<ScenarioResult> => {
      const c = byId.get(input.id)!;
      try {
        const checks = await withAgent(c.opts ?? {}, c.run);
        for (const k of checks.filter((x) => !x.pass)) console.error(`  FAIL ${name}/${c.id}: ${k.name} :: ${k.detail ?? ""}`);
        return { checks };
      } catch (e: any) {
        return { checks: [{ name: "scenario ran", pass: false, detail: String(e?.message ?? e) }], error: String(e?.message ?? e) };
      }
    },
    scores: [({ output }: { output: ScenarioResult }) => {
      const failed = output.checks.filter((c) => !c.pass);
      return { name: "checks_passed", score: output.checks.length ? 1 - failed.length / output.checks.length : 0, metadata: { failed, total: output.checks.length } };
    }] as any,
    maxConcurrency: 4,
    timeout: 120_000,
  }, { noSendLogs: !process.env.BRAINTRUST_API_KEY });
}
