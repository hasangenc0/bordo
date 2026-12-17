import { readdirSync, readFileSync, existsSync } from "node:fs";
import { join } from "node:path";
import { RUNS_DIR } from "./lib/inspect.js";

/** Summarize the latest (or a named) run directory: which cases were flagged and why. `npm run report [run-id]` */
const runs = existsSync(RUNS_DIR) ? readdirSync(RUNS_DIR).sort() : [];
const id = process.argv[2] ?? runs[runs.length - 1];
if (!id) { console.error("no runs yet; run an eval first (npm run eval:smoke)"); process.exit(1); }
const dir = join(RUNS_DIR, id);
const rows = readdirSync(dir).filter((f) => f.endsWith(".json")).map((f) => ({ file: f.replace(/\.json$/, ".md"), ...JSON.parse(readFileSync(join(dir, f), "utf8")) }));

const sev = { high: 0, medium: 1, low: 2 } as Record<string, number>;
const flagged = rows.filter((r) => r.findings.length).sort((a, b) => Math.min(...a.findings.map((f: any) => sev[f.severity])) - Math.min(...b.findings.map((f: any) => sev[f.severity])));
console.log(`run ${id}: ${rows.length} cases, ${flagged.length} with findings, ${rows.reduce((n, r) => n + r.calls, 0)} tool calls total\n`);
for (const r of flagged) {
  console.log(`${r.suite} / ${r.id}  (${r.calls} calls, ${(r.ms / 1000).toFixed(1)}s)  ${join(dir, r.file)}`);
  for (const f of r.findings) console.log(`  ${f.severity.padEnd(6)} ${f.kind}: ${f.detail}`);
}
const kinds = new Map<string, number>();
for (const r of rows) for (const f of r.findings) kinds.set(f.kind, (kinds.get(f.kind) ?? 0) + 1);
if (kinds.size) console.log("\nby kind: " + [...kinds].sort((a, b) => b[1] - a[1]).map(([k, n]) => `${k}×${n}`).join(", "));
const busiest = [...rows].sort((a, b) => b.calls - a.calls).slice(0, 3).map((r) => `${r.suite}/${r.id} ${r.calls}`);
console.log("most tool calls: " + busiest.join(", "));
process.exit(flagged.some((r) => r.findings.some((f: any) => f.severity === "high")) ? 1 : 0);
