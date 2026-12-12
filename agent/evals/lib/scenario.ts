import { spawn, ChildProcess } from "node:child_process";
import { mkdtempSync, readFileSync, existsSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import net from "node:net";
import WebSocket from "ws";
import { CPCall, Scenario, ScriptStep, mockControlPlane, mockLLM, mockSearch } from "./mocks.js";
import { ensureBinary, Frame } from "./run.js";

export interface Check { name: string; pass: boolean; detail?: string }
export interface ScenarioResult { checks: Check[]; error?: string }

/** One live agent process with mock services around it, for scenarios that need several steps against the same agent. */
export interface Harness {
  base: string;
  home: string;
  cp: CPCall[];
  llmRequests: any[];
  searchQueries: string[];
  http: (method: string, path: string, body?: unknown) => Promise<{ status: number; json: any; text: string }>;
  /** Open a chat socket; collects frames until closed. */
  ws: (chat: string) => Promise<Sock>;
  restart: () => Promise<void>;
}

export interface Sock {
  frames: Frame[];
  send: (m: object) => void;
  /** Wait for `n` done frames in total. */
  done: (n?: number, ms?: number) => Promise<boolean>;
  until: (pred: (f: Frame[]) => boolean, ms?: number) => Promise<boolean>;
  close: () => void;
  drop: () => void;
}

function freePort(): Promise<number> {
  return new Promise((res) => { const s = net.createServer(); s.listen(0, "127.0.0.1", () => { const p = (s.address() as net.AddressInfo).port; s.close(() => res(p)); }); });
}
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

export interface HarnessOptions { scenario?: Scenario; script?: ScriptStep[] | "loop-tool"; env?: Record<string, string>; usageTokens?: number; delayMs?: number; agentToken?: string }

export async function withAgent<T>(opt: HarnessOptions, fn: (h: Harness) => Promise<T>): Promise<T> {
  const cp = await mockControlPlane(opt.scenario ?? {});
  const search = await mockSearch(opt.scenario ?? {});
  const llm = await mockLLM(opt.script ?? [{ text: "ok" }], opt.usageTokens, opt.delayMs);
  const home = mkdtempSync(join(tmpdir(), "bordo-eval-"));
  const port = await freePort();
  const base = `http://127.0.0.1:${port}`;
  const env: NodeJS.ProcessEnv = {
    ...process.env,
    BORDO_CP_URL: cp.url, BORDO_TOKEN: "eval-cp-token", BORDO_HOME: home, BORDO_CHAT_DB: join(home, "chats.db"),
    BORDO_SEARCH_URL: search.url, BORDO_SEARCH_API_KEY: "eval-search-key",
    DEEPSEEK_API_KEY: "eval", BORDO_LLM_URL: llm.url, ANTHROPIC_API_KEY: "", BORDO_LLM_PROVIDER: "openai",
    ...(opt.agentToken ? { BORDO_AGENT_TOKEN: opt.agentToken } : {}),
    ...opt.env,
  };
  let child: ChildProcess | undefined;
  const socks: WebSocket[] = [];
  const start = async () => {
    child = spawn(ensureBinary(), ["--port", String(port)], { env, stdio: ["ignore", "ignore", process.env.EVAL_DEBUG ? "inherit" : "ignore"] });
    for (let i = 0; i < 100; i++) {
      if (child.exitCode !== null) throw new Error(`agent exited early (${child.exitCode})`);
      try { if ((await fetch(base + "/healthz")).ok) return; } catch { /* not up */ }
      await sleep(100);
    }
    throw new Error("agent did not become healthy");
  };
  const auth: Record<string, string> = opt.agentToken ? { Authorization: `Bearer ${opt.agentToken}` } : {};
  // Chats are created through the REST API (as the app does), and scenarios refer to them by label.
  const ids = new Map<string, string>();
  const real = (label: string) => ids.get(label) ?? label;
  const h: Harness = {
    base, home, cp: cp.calls, llmRequests: llm.requests, searchQueries: search.queries,
    http: async (method, path, body) => {
      path = path.replace(/^\/chats\/([^/?]+)/, (_m, l) => `/chats/${real(l)}`);
      const r = await fetch(base + path, { method, headers: { ...auth, ...(body !== undefined ? { "content-type": "application/json" } : {}) }, body: body !== undefined ? (typeof body === "string" ? body : JSON.stringify(body)) : undefined });
      const text = await r.text();
      let json: any; try { json = JSON.parse(text); } catch { /* not json */ }
      return { status: r.status, json, text };
    },
    ws: async (label) => {
      if (!ids.has(label)) {
        const c = await fetch(base + "/chats", { method: "POST", headers: { ...auth, "content-type": "application/json" }, body: "{}" });
        ids.set(label, (await c.json()).id);
      }
      const chat = real(label);
      const q = `?chat_id=${encodeURIComponent(chat)}${opt.agentToken ? `&token=${opt.agentToken}` : ""}`;
      // The listener goes on before the socket opens: the first frames can arrive in the same chunk as the upgrade.
      const frames: Frame[] = [];
      const w = await new Promise<WebSocket>((res, rej) => {
        const x = new WebSocket(base.replace("http", "ws") + "/ws/chat" + q);
        x.on("message", (d) => { try { frames.push(JSON.parse(d.toString())); } catch { /* ignore */ } });
        x.once("open", () => res(x)); x.once("error", rej);
      });
      socks.push(w);
      const until = async (pred: (f: Frame[]) => boolean, ms = 20_000) => { const end = Date.now() + ms; while (Date.now() < end) { if (pred(frames)) return true; await sleep(30); } return pred(frames); };
      return {
        frames,
        send: (m) => w.send(JSON.stringify(m)),
        done: (n = 1, ms = 20_000) => until((f) => f.filter((x) => x.type === "done").length >= n, ms),
        until, close: () => w.close(), drop: () => w.terminate(),
      };
    },
    restart: async () => { child?.kill("SIGTERM"); await sleep(300); await start(); },
  };
  try {
    await start();
    return await fn(h);
  } finally {
    socks.forEach((s) => { try { s.terminate(); } catch { /* closed */ } });
    child?.kill("SIGTERM");
    cp.close(); search.close(); llm.close();
  }
}

export const readHomeFile = (h: Harness, name: string) => { const p = join(h.home, name); return existsSync(p) ? readFileSync(p, "utf8") : undefined; };

export const check = (name: string, pass: boolean, detail?: unknown): Check => ({ name, pass: !!pass, detail: pass ? undefined : typeof detail === "string" ? detail : JSON.stringify(detail)?.slice(0, 400) });
export const texts = (fr: Frame[], type = "message") => fr.filter((f) => f.type === type).map((f) => f.content ?? "").join("\n");
