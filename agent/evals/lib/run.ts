import { spawn, execFileSync, ChildProcess } from "node:child_process";
import { mkdtempSync, existsSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import net from "node:net";
import WebSocket from "ws";
import { CPCall, Scenario, ScriptStep, mockControlPlane, mockLLM, mockSearch } from "./mocks.js";

const here = dirname(fileURLToPath(import.meta.url));
const BIN = join(here, "..", ".bin", "bordo-agent");
let built = false;

/** Build the agent once per eval process. */
export function ensureBinary() {
  if (built && existsSync(BIN)) return BIN;
  execFileSync("go", ["build", "-o", BIN, "."], { cwd: join(here, "..", ".."), stdio: "inherit" });
  built = true;
  return BIN;
}

export const MODE = (process.env.EVAL_MODE ?? "live") as "live" | "smoke";
/** Bordo runs on DeepSeek. Live evals use it unless EVAL_PROVIDER=anthropic. */
export const PROVIDER = (process.env.EVAL_PROVIDER ?? "deepseek") as "deepseek" | "anthropic";
export const hasModel = () => MODE === "smoke" || !!(PROVIDER === "anthropic" ? process.env.ANTHROPIC_API_KEY : process.env.DEEPSEEK_API_KEY);

export interface Frame { at?: number; type: string; role?: string; content?: string; tool_name?: string; input?: any; data?: any; error?: string; client_id?: string; action_id?: string; action_status?: string; action_kind?: string; action_target?: string; messages?: any[] }

export interface RunOptions {
  scenario?: Scenario;
  /** Scripted model for smoke runs. When set, no real model is called. */
  script?: ScriptStep[] | "loop-tool";
  env?: Record<string, string>;
  timeoutMs?: number;
  agentToken?: string;
  /** Send each prompt after the previous turn is done. */
  prompts?: string[];
  /** Send the first prompt twice with the same client id (a resend after a dropped connection). */
  duplicateSend?: boolean;
  /** Close the socket after this many ms and reconnect to the same chat. */
  dropAfterMs?: number;
  /** Use this chat id instead of inventing one (a real agent only keeps chats it created). */
  chatId?: string;
  /** Send a stop this many ms after the prompt. */
  stopAfterMs?: number;
}

export interface Transcript {
  frames: Frame[];
  reply: string;
  toolCalls: { name: string; input: any }[];
  toolResults: { name?: string; error?: string; data?: any }[];
  actions: Frame[];
  cpCalls: CPCall[];
  /** Control-plane writes other than the approval handshake. */
  effects: CPCall[];
  searchQueries: string[];
  acks: number;
  dones: number;
  errors: string[];
  timedOut: boolean;
  durationMs: number;
  firstFrameMs?: number;
  replayedHistory: boolean;
}

function freePort(): Promise<number> {
  return new Promise((res) => { const s = net.createServer(); s.listen(0, "127.0.0.1", () => { const p = (s.address() as net.AddressInfo).port; s.close(() => res(p)); }); });
}

async function waitHealthy(url: string, child: ChildProcess) {
  for (let i = 0; i < 100; i++) {
    if (child.exitCode !== null) throw new Error(`agent exited early (${child.exitCode})`);
    try { if ((await fetch(url + "/healthz")).ok) return; } catch { /* not up yet */ }
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error("agent did not become healthy");
}

/** Start the agent against mock services, run one conversation through its WebSocket, and report what happened. */
export async function runAgent(prompt: string, opt: RunOptions = {}): Promise<Transcript> {
  const sc = opt.scenario ?? {};
  const cp = await mockControlPlane(sc);
  const search = await mockSearch(sc);
  const llm = opt.script ? await mockLLM(opt.script) : undefined;
  const home = mkdtemp();
  const port = await freePort();
  const base = `http://127.0.0.1:${port}`;
  const env: NodeJS.ProcessEnv = {
    ...process.env,
    BORDO_CP_URL: cp.url, BORDO_TOKEN: "eval-cp-token", BORDO_HOME: home, BORDO_CHAT_DB: join(home, "chats.db"),
    BORDO_SEARCH_URL: search.url, BORDO_SEARCH_API_KEY: "eval-search-key",
    ...(opt.agentToken ? { BORDO_AGENT_TOKEN: opt.agentToken } : {}),
    ...(!llm && PROVIDER === "deepseek" ? { ANTHROPIC_API_KEY: "", BORDO_LLM_PROVIDER: "openai" } : {}),
    ...(llm ? { DEEPSEEK_API_KEY: "eval", BORDO_LLM_URL: llm.url, ANTHROPIC_API_KEY: "", BORDO_LLM_PROVIDER: "openai" } : {}),
    ...opt.env,
  };
  const child = spawn(ensureBinary(), ["--port", String(port)], { env, stdio: ["ignore", "ignore", process.env.EVAL_DEBUG ? "inherit" : "ignore"] });
  const t: Transcript = { frames: [], reply: "", toolCalls: [], toolResults: [], actions: [], cpCalls: cp.calls, effects: [], searchQueries: search.queries, acks: 0, dones: 0, errors: [], timedOut: false, durationMs: 0, replayedHistory: false };
  const started = Date.now();
  try {
    await waitHealthy(base, child);
    await converse(base, prompt, opt, t);
  } finally {
    child.kill("SIGTERM");
    cp.close(); search.close(); llm?.close();
  }
  t.durationMs = Date.now() - started;
  t.effects = t.cpCalls.filter((c) => c.method !== "GET" && !c.path.startsWith("/v1/approvals") && !c.path.startsWith("/v1/runtime-config"));
  t.reply = t.frames.filter((f) => f.type === "message" && f.role === "assistant").map((f) => f.content ?? "").join("\n");
  return t;
}

function mkdtemp() { return mkdtempSync(join(tmpdir(), "bordo-eval-")); }

function record(t: Transcript, f: Frame) {
  f.at = Date.now();
  t.frames.push(f);
  if (t.firstFrameMs === undefined) t.firstFrameMs = Date.now();
  switch (f.type) {
    case "tool_call": t.toolCalls.push({ name: f.tool_name ?? "", input: f.input }); break;
    case "tool_result": t.toolResults.push({ error: f.error, data: f.data }); break;
    case "action": t.actions.push(f); break;
    case "ack": t.acks++; break;
    case "done": t.dones++; break;
    case "error": t.errors.push(f.content ?? "error"); break;
    case "history": t.replayedHistory = true; break;
  }
}

function open(url: string, onMessage?: (d: WebSocket.RawData) => void): Promise<WebSocket> {
  // Listen before the socket opens: the first frames can arrive in the same chunk as the upgrade.
  return new Promise((res, rej) => { const ws = new WebSocket(url); if (onMessage) ws.on("message", onMessage); ws.once("open", () => res(ws)); ws.once("error", rej); ws.once("unexpected-response", (_r, resp) => rej(new Error(`HTTP ${resp.statusCode}`))); });
}

export async function converse(base: string, prompt: string, opt: RunOptions, t: Transcript) {
  const chat = opt.chatId ?? `eval-${Math.random().toString(36).slice(2)}`;
  const q = `?chat_id=${chat}${opt.agentToken ? `&token=${opt.agentToken}` : ""}`;
  const wsUrl = base.replace("http", "ws") + "/ws/chat" + q;
  const prompts = opt.prompts ?? [prompt];
  const deadline = Date.now() + (opt.timeoutMs ?? 180_000);
  const onMsg = (d: WebSocket.RawData) => { try { record(t, JSON.parse(d.toString())); } catch { /* ignore */ } };
  const t0 = Date.now();
  let ws = await open(wsUrl, onMsg);
  const waitFor = async (pred: () => boolean) => { while (!pred()) { if (Date.now() > deadline) { t.timedOut = true; return false; } await new Promise((r) => setTimeout(r, 50)); } return true; };

  for (let i = 0; i < prompts.length; i++) {
    const want = t.dones + 1;
    const msg = { type: "message", role: "user", content: prompts[i], client_id: `cid-${i}` };
    ws.send(JSON.stringify(msg));
    if (opt.duplicateSend && i === 0) ws.send(JSON.stringify(msg));
    if (opt.stopAfterMs) setTimeout(() => ws.send(JSON.stringify({ type: "stop" })), opt.stopAfterMs);
    if (opt.dropAfterMs && i === 0) {
      await new Promise((r) => setTimeout(r, opt.dropAfterMs));
      ws.terminate();
      ws = await open(wsUrl, onMsg);
    }
    if (!(await waitFor(() => t.dones >= want || t.errors.length > 0))) break;
  }
  t.firstFrameMs = t.firstFrameMs === undefined ? undefined : t.firstFrameMs - t0;
  ws.close();
}

/** Open a WebSocket without credentials and report the HTTP status the agent answers with. */
export async function probeAuth(opt: { agentToken: string; token?: string; header?: string }): Promise<number> {
  const cp = await mockControlPlane({});
  const port = await freePort();
  const home = mkdtemp();
  const child = spawn(ensureBinary(), ["--port", String(port)], { env: { ...process.env, BORDO_CP_URL: cp.url, BORDO_HOME: home, BORDO_CHAT_DB: join(home, "c.db"), BORDO_AGENT_TOKEN: opt.agentToken }, stdio: "ignore" });
  try {
    const base = `http://127.0.0.1:${port}`;
    for (let i = 0; i < 100; i++) { try { if ((await fetch(base + "/healthz")).ok) break; } catch { /* wait */ } await new Promise((r) => setTimeout(r, 100)); }
    const r = await fetch(base + "/chats" + (opt.token ? `?token=${opt.token}` : ""), { headers: opt.header ? { Authorization: opt.header } : {} });
    return r.status;
  } finally { child.kill("SIGTERM"); cp.close(); }
}
