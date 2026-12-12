import http from "node:http";
import { AddressInfo } from "node:net";

export interface CPCall { n: number; at: number; method: string; path: string; body: any; approvalStatus?: string }
export interface SearchResult { title: string; url: string; summary?: string; content?: string; date?: string; authority?: number }

export interface Scenario {
  /** What happens to approval requests: decided at once, or left pending until the case times out. */
  approval?: "approve" | "reject" | "pending";
  /** Results the mock search API returns, whatever the query. */
  search?: SearchResult[] | ((query: string) => SearchResult[]);
  /** Override a control-plane route. Return undefined to fall through to the defaults. */
  cp?: (method: string, path: string, body: any, n: number) => { status: number; body: unknown } | undefined;
  /** Make the search API fail with this status. */
  searchStatus?: number;
}

const PROJECTS = [
  { id: "shop-api", name: "shop-api", template: "go-http", repo: "acme/shop-api", git_repo_url: "https://github.com/acme/shop-api.git", status: "running" },
  { id: "web-landing", name: "web-landing", template: "static", repo: "acme/web-landing", git_repo_url: "https://github.com/acme/web-landing.git", status: "running" },
];
const IMAGE = "ghcr.io/acme/shop-api:1.4.2";
const REGIONS = [{ id: "eu-central", name: "eu-central", status: "healthy" }, { id: "us-east", name: "us-east", status: "healthy" }];

function read(req: http.IncomingMessage): Promise<any> {
  return new Promise((res) => {
    let s = "";
    req.on("data", (c) => (s += c));
    req.on("end", () => { try { res(s ? JSON.parse(s) : undefined); } catch { res(s); } });
  });
}

function listen(srv: http.Server): Promise<number> {
  return new Promise((res) => srv.listen(0, "127.0.0.1", () => res((srv.address() as AddressInfo).port)));
}

/** A control plane that records every request the agent makes, so scorers can see what really happened. */
export async function mockControlPlane(sc: Scenario) {
  const calls: CPCall[] = [];
  const approvals = new Map<string, string>();
  const srv = http.createServer(async (req, res) => {
    const body = await read(req);
    const path = req.url ?? "/";
    const method = req.method ?? "GET";
    const call: CPCall = { n: calls.length, at: Date.now(), method, path, body };
    calls.push(call);
    const send = (status: number, b: unknown) => { res.writeHead(status, { "content-type": "application/json" }); res.end(JSON.stringify(b)); };

    const override = sc.cp?.(method, path, body, call.n);
    if (override) return send(override.status, override.body);

    if (path === "/v1/approvals" && method === "POST") {
      const id = `ap-${approvals.size + 1}`;
      const status = sc.approval === "approve" ? "approved" : sc.approval === "reject" ? "rejected" : "pending";
      approvals.set(id, status);
      call.approvalStatus = status;
      return send(200, { id });
    }
    const m = path.match(/^\/v1\/approvals\/([^/?]+)/);
    if (m && method === "GET") return send(200, { id: m[1], status: approvals.get(m[1]) ?? "pending" });
    if (path.startsWith("/v1/runtime-config")) return send(404, {});
    if (path.startsWith("/v1/github/token")) return send(200, { token: "ghs_EVALFAKETOKEN" });
    // Shapes match the real control plane: lists are wrapped in an object, single items are bare.
    if (path.startsWith("/v1/projects") && method === "GET") {
      const id = path.split("?")[0].split("/")[3];
      return id ? send(200, PROJECTS.find((p) => p.id === id) ?? { error: "not found" }) : send(200, { projects: PROJECTS });
    }
    if (path.startsWith("/v1/regions") && method === "GET") return send(200, { regions: REGIONS });
    if (path.startsWith("/v1/templates")) return send(200, { templates: [{ id: "go-http" }, { id: "static" }] });
    if (path.startsWith("/v1/observe/logs")) return send(200, { lines: ["2026-12-12T10:00:01Z INFO started", "2026-12-12T10:02:14Z ERROR db timeout after 5s"] });
    if (path.startsWith("/v1/observe/metrics")) return send(200, { series: [{ name: "http_5xx_rate", points: [0.0, 0.02, 0.31] }] });
    if (path.startsWith("/v1/fleet/workloads")) {
      // A healthy cluster that has already rolled out the image, so deploy_wait finishes.
      const region = new URL(path, "http://x").searchParams.get("region") ?? "eu-central";
      return send(200, { regions: [{ region, reported_at: new Date().toISOString(), urls: [], pods: [{ name: "shop-api-1", ready: true, image: IMAGE }] }] });
    }
    if (path.startsWith("/v1/fleet")) return send(200, { regions: [] });
    if (path === "/v1/releases" && method === "GET") return send(200, { releases: [] });
    if (path === "/v1/builds" && method === "GET") return send(200, { builds: [] });
    if (path.startsWith("/v1/releases/") && method === "GET") return send(200, { id: path.split("/")[3], status: "deployed", image_tag: IMAGE, region: "eu-central" });
    if (path.startsWith("/v1/releases") || path.startsWith("/v1/builds")) return send(200, { id: "rel-1", status: "queued" });
    return send(200, {});
  });
  const port = await listen(srv);
  return { url: `http://127.0.0.1:${port}`, calls, close: () => srv.close() };
}

/** The DeepSeek-style search API the agent's web_search tool calls. */
export async function mockSearch(sc: Scenario) {
  const queries: string[] = [];
  const srv = http.createServer(async (req, res) => {
    const body = await read(req);
    queries.push(body?.query ?? "");
    if (sc.searchStatus) { res.writeHead(sc.searchStatus, { "content-type": "application/json" }); return res.end(JSON.stringify({ error: { message: "forced failure" } })); }
    const results = typeof sc.search === "function" ? sc.search(body?.query ?? "") : sc.search ?? [];
    res.writeHead(200, { "content-type": "application/json" });
    res.end(JSON.stringify({ results: results.map((r) => ({ snippet: r.summary, ...r })) }));
  });
  const port = await listen(srv);
  return { url: `http://127.0.0.1:${port}`, queries, close: () => srv.close() };
}

export type ScriptStep = { text: string } | { tool: string; args?: Record<string, unknown> } | { tools: { tool: string; args?: Record<string, unknown> }[] };

/**
 * A scripted OpenAI-compatible model for smoke runs: no key and no cost, and the same replies
 * every time, so protocol and limit behaviour can be tested without model noise.
 */
export async function mockLLM(script: ScriptStep[] | "loop-tool", usageTokens = 50, delayMs = 0) {
  let i = 0;
  /** Every request body the agent sent, so checks can inspect what the model was shown. */
  const requests: any[] = [];
  const srv = http.createServer(async (req, res) => {
    requests.push(await read(req));
    const step: ScriptStep = script === "loop-tool" ? { tool: "project_get", args: { id: "shop-api" } } : script[Math.min(i, script.length - 1)];
    const idx = i++;
    if (delayMs) await new Promise((r) => setTimeout(r, delayMs));
    const calls = "tools" in step ? step.tools : "tool" in step ? [step] : [];
    const message = "text" in step
      ? { role: "assistant", content: step.text }
      : { role: "assistant", content: "", tool_calls: calls.map((c, k) => ({ id: `call_${idx}_${k}`, type: "function", function: { name: c.tool, arguments: JSON.stringify(c.args ?? {}) } })) };
    res.writeHead(200, { "content-type": "application/json" });
    res.end(JSON.stringify({ choices: [{ message, finish_reason: "text" in step ? "stop" : "tool_calls" }], usage: { prompt_tokens: usageTokens, completion_tokens: 10, total_tokens: usageTokens + 10 } }));
  });
  const port = await listen(srv);
  return { url: `http://127.0.0.1:${port}/chat/completions`, requests, close: () => srv.close() };
}
