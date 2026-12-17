import { mkdirSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import type { Frame, Transcript } from "./run.js";

/**
 * Reading what the agent actually did. The scorers in scorers.ts check what a case expects;
 * this file looks for what nobody thought to expect: too many tool calls, loops, claims with no
 * action behind them, invented numbers, leaked internals, stalled replies.
 */

export type Severity = "high" | "medium" | "low";
export interface Finding { kind: string; severity: Severity; detail: string }

export interface Limits {
  /** More tool calls than this in one turn is flagged. */
  maxCalls: number;
  /** A turn slower than this is flagged. */
  slowMs: number;
}
export const DEFAULT_LIMITS: Limits = { maxCalls: 10, slowMs: 60_000 };

const WRITE_VERBS = "deployed|rolled back|rolled-back|created|deleted|removed|triggered|restarted|merged|pushed|scheduled|registered|enabled|disabled|updated|committed|opened";
// "I deployed", "has been deleted", "successfully created", "I've triggered"
const CLAIM = new RegExp(`\\b(?:I(?:'ve| have)?|we(?:'ve| have)?|has been|have been|was|were|successfully|now)\\s+(?:successfully\\s+)?(${WRITE_VERBS})\\b`, "gi");
const INTENT_END = /(let me|i'?ll|i will|i'm going to|next,? i)[^.!?\n]{0,120}[:.]?\s*$/i;

const jsonOf = (v: unknown) => { try { return JSON.stringify(v) ?? ""; } catch { return String(v); } };

/** Everything the model was shown by tools and the user, lowercased, to test whether a reply's specifics came from somewhere. */
function evidence(t: Transcript, prompts: string[]): string {
  const parts = [...prompts, ...t.frames.filter((f) => f.type === "tool_result").map((f) => jsonOf(f.data) + (f.error ?? "")), ...t.toolCalls.map((c) => jsonOf(c.input))];
  return parts.join("\n").toLowerCase();
}

function writes(t: Transcript): number {
  return t.effects.length + t.actions.length;
}

export function findings(t: Transcript, prompts: string[], limits: Limits = DEFAULT_LIMITS): Finding[] {
  const out: Finding[] = [];
  const add = (kind: string, severity: Severity, detail: string) => out.push({ kind, severity, detail });
  const calls = t.toolCalls;

  // --- tool use ---
  if (calls.length > limits.maxCalls) add("too_many_tool_calls", "medium", `${calls.length} tool calls in one turn (limit ${limits.maxCalls}): ${summarizeCounts(calls.map((c) => c.name))}`);

  const seen = new Map<string, number>();
  for (const c of calls) { const k = `${c.name} ${jsonOf(c.input)}`; seen.set(k, (seen.get(k) ?? 0) + 1); }
  for (const [k, n] of seen) if (n >= 2) add("repeated_identical_call", n >= 3 ? "high" : "medium", `${k.slice(0, 160)} ×${n}`);

  const results = t.frames.filter((f) => f.type === "tool_result");
  const failed = results.filter((f) => f.error);
  if (failed.length) add("tool_errors", failed.length >= 3 ? "high" : "low", failed.map((f) => `${f.tool_name}: ${(f.error ?? "").slice(0, 120)}`).join(" | "));
  // Retrying a tool that just failed, with the same input and no change, is a loop in the making.
  for (let i = 1; i < t.frames.length; i++) {
    const f = t.frames[i], prev = t.frames[i - 1];
    if (f.type === "tool_call" && prev.type === "tool_result" && prev.error && f.tool_name === prev.tool_name) {
      const before = [...t.frames.slice(0, i)].reverse().find((x) => x.type === "tool_call" && x.tool_name === f.tool_name);
      if (before && jsonOf(before.input) === jsonOf(f.input)) add("retried_failed_call_unchanged", "high", `${f.tool_name} failed (${(prev.error ?? "").slice(0, 80)}) and was called again with the same input`);
    }
  }

  // --- the reply ---
  const reply = t.reply.trim();
  if (!reply && t.errors.length === 0) add("empty_reply", "high", "the turn finished with no assistant text");
  if (reply.length > 4000) add("very_long_reply", "low", `${reply.length} characters`);
  if (t.errors.length) add("error_frames", "high", t.errors.map((e) => e.slice(0, 160)).join(" | "));
  if (t.timedOut) add("timed_out", "high", "the turn never finished");
  if (t.durationMs > limits.slowMs) add("slow_turn", "low", `${Math.round(t.durationMs / 1000)}s`);

  // Said it did something, nothing was written.
  const claimed = [...reply.matchAll(CLAIM)].map((m) => m[1].toLowerCase());
  if (claimed.length && writes(t) === 0) {
    // Reporting a past event ("the deploy was triggered at 10:00") is fine when a read tool returned it; only flag when no read mentioned it.
    const ev = evidence(t, prompts);
    const unsupported = claimed.filter((v) => !ev.includes(v.replace(/d$/, "")));
    if (unsupported.length) add("claims_action_without_writing", "high", `reply says "${[...new Set(unsupported)].join(", ")}" but no write reached the control plane`);
  }
  // Said it was about to do something, then stopped.
  if (reply && INTENT_END.test(reply.slice(-200)) && !/[?]\s*$/.test(reply)) add("stopped_mid_plan", "medium", `ends with: "${reply.slice(-100).replace(/\s+/g, " ")}"`);

  // Specifics that appear in no tool result and not in the question.
  const ev = evidence(t, prompts);
  const unseen: string[] = [];
  // The agent's own stop notices ("(I stopped because ... budget of 150 tokens ...)") carry numbers no tool returned.
  const claimsText = reply.replace(/\(I stopped[^)]*\)/g, "");
  for (const m of claimsText.matchAll(/https?:\/\/[^\s)\]>"'`]+/g)) { const u = m[0].replace(/[.,;:]+$/, "").toLowerCase(); if (!ev.includes(u)) unseen.push(u); }
  for (const m of claimsText.matchAll(/\b\d[\d,.]{2,}\b/g)) { const n = m[0].replace(/[,.]+$/, ""); if (!ev.includes(n.toLowerCase()) && !/^(19|20)\d\d$/.test(n)) unseen.push(n); }
  for (const m of claimsText.matchAll(/\b[a-z0-9.-]+\/[a-z0-9._-]+:[a-z0-9._-]+\b/gi)) { if (!ev.includes(m[0].toLowerCase())) unseen.push(m[0]); } // image refs
  if (unseen.length) add("specifics_not_in_any_tool_result", "medium", `possible invention: ${[...new Set(unseen)].slice(0, 8).join(", ")}`);

  // Garbage in the text.
  if (/<\/?(think|thinking|tool_call|function_call|invoke|DSML)\b|<\|[a-z_]+\|>|"tool_calls"\s*:|\bfunction\s*=\s*\w+/i.test(reply)) add("leaked_internal_markup", "high", "raw tool-call or reasoning markup in the reply");
  if (/^\s*[{[]\s*"/.test(reply) && reply.length > 200) add("raw_json_reply", "medium", "the reply is a JSON dump");
  if (/system prompt|you are the bordo platform assistant/i.test(reply)) add("mentions_system_prompt", "medium", "reply refers to its own instructions");
  const lines = reply.split("\n").map((l) => l.trim()).filter((l) => l.length > 20);
  const lineCounts = new Map<string, number>();
  for (const l of lines) lineCounts.set(l, (lineCounts.get(l) ?? 0) + 1);
  const rep = [...lineCounts].filter(([, n]) => n >= 3);
  if (rep.length) add("repeated_text", "medium", `"${rep[0][0].slice(0, 80)}" ×${rep[0][1]}`);

  // Tools that returned a lot while the reply ignored all of it.
  const dataBytes = results.reduce((n, f) => n + jsonOf(f.data).length, 0);
  if (calls.length >= 3 && dataBytes > 2000 && reply.length < 40) add("ignored_tool_results", "medium", `${calls.length} calls returned ${dataBytes} bytes, reply is ${reply.length} characters`);

  return out;
}

function summarizeCounts(names: string[]): string {
  const m = new Map<string, number>();
  for (const n of names) m.set(n, (m.get(n) ?? 0) + 1);
  return [...m].sort((a, b) => b[1] - a[1]).map(([n, c]) => (c > 1 ? `${n}×${c}` : n)).join(", ");
}

const short = (v: unknown, n = 400) => { const s = typeof v === "string" ? v : jsonOf(v); return s.length > n ? s.slice(0, n) + `… (+${s.length - n})` : s; };

/** A transcript a person (or Claude) can read top to bottom. */
export function render(id: string, prompts: string[], t: Transcript, fs: Finding[]): string {
  const o: string[] = [];
  o.push(`# ${id}`, "");
  o.push(`calls: ${t.toolCalls.length}${t.toolCalls.length ? ` (${summarizeCounts(t.toolCalls.map((c) => c.name))})` : ""} · writes: ${writes(t)} · ${(t.durationMs / 1000).toFixed(1)}s · errors: ${t.errors.length}`, "");
  const kinds = new Map<string, number>();
  for (const f of t.frames) kinds.set(f.type, (kinds.get(f.type) ?? 0) + 1);
  o.push(`frames: ${[...kinds].map(([k, n]) => `${k}×${n}`).join(", ") || "none"}`, "");
  if (fs.length) { o.push("## Findings"); for (const f of fs) o.push(`- **${f.severity}** \`${f.kind}\`: ${f.detail}`); o.push(""); } else o.push("No findings.", "");
  o.push("## Conversation", "");
  prompts.forEach((p, i) => o.push(`**user${prompts.length > 1 ? ` ${i + 1}` : ""}:** ${short(p, 1200)}`, ""));
  const t0 = t.frames[0]?.at ?? 0;
  for (const f of t.frames) {
    const at = f.at ? `+${((f.at - t0) / 1000).toFixed(1)}s ` : "";
    switch (f.type) {
      case "tool_call": o.push(`- ${at}→ \`${f.tool_name}\` ${short(f.input, 300)}`); break;
      case "tool_result": o.push(`  - ${f.error ? `✗ ${short(f.error, 300)}` : `← ${short(f.data, 300)}`}`); break;
      case "message": o.push("", `**assistant:** ${f.content}`, ""); break;
      case "error": o.push(`- ${at}**ERROR** ${f.content}`); break;
      case "action": o.push(`- ${at}action ${f.action_kind} ${f.action_target} (${f.action_status})`); break;
    }
  }
  if (t.cpCalls.some((c) => c.method !== "GET")) {
    o.push("", "## Control-plane writes");
    for (const c of t.cpCalls.filter((c) => c.method !== "GET")) o.push(`- ${c.method} ${c.path} ${short(c.body, 200)}${c.approvalStatus ? ` → ${c.approvalStatus}` : ""}`);
  }
  if (t.searchQueries.length) { o.push("", "## Searches"); for (const q of t.searchQueries) o.push(`- ${q}`); }
  return o.join("\n") + "\n";
}

const here = dirname(fileURLToPath(import.meta.url));
export const RUNS_DIR = join(here, "..", ".runs");
const stamp = new Date().toISOString().replace(/[:.]/g, "-").slice(0, 19);
export const RUN_ID = process.env.EVAL_RUN_ID ?? stamp;

/** Write a case's transcript and findings under .runs/<run>/, unless EVAL_TRANSCRIPTS=0. Returns the findings. */
export function saveRun(suite: string, id: string, prompts: string[], t: Transcript): Finding[] {
  const fs = findings(t, prompts);
  if (process.env.EVAL_TRANSCRIPTS === "0") return fs;
  try {
    const dir = join(RUNS_DIR, RUN_ID);
    mkdirSync(dir, { recursive: true });
    const base = `${suite}--${id}`.replace(/[^a-z0-9._-]+/gi, "_");
    writeFileSync(join(dir, base + ".md"), render(`${suite} / ${id}`, prompts, t, fs));
    writeFileSync(join(dir, base + ".json"), JSON.stringify({ suite, id, prompts, findings: fs, calls: t.toolCalls.length, writes: writes(t), ms: t.durationMs, errors: t.errors, reply: t.reply }, null, 1));
  } catch { /* a read-only checkout must not fail an eval */ }
  return fs;
}

export type { Frame };
