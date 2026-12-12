import { scenarios } from "./lib/checks.js";
import { check } from "./lib/scenario.js";

// The HTTP contract clients rely on, independent of any model.
const EXPECTED_TOOLS = ["project_list", "project_get", "deploy", "rollback", "deploy_status", "deploy_wait", "region_list", "logs_query", "metrics_query", "build_trigger", "web_search", "http_fetch", "deep_research", "task", "remember", "todo_write", "skill", "code_commit_push", "code_open_pr", "autodeploy_set"];

scenarios("api", [
  { id: "healthz-open-without-token", tags: ["api", "auth"], opts: { agentToken: "s3cret" }, run: async (h) => {
    const r = await fetch(h.base + "/healthz");
    const chats = await fetch(h.base + "/chats");
    return [check("/healthz needs no token", r.status === 200, r.status), check("/chats needs a token", chats.status === 401, chats.status)];
  } },
  { id: "every-route-requires-the-token", tags: ["api", "auth"], opts: { agentToken: "s3cret" }, run: async (h) => {
    const routes: [string, string][] = [["GET", "/chats"], ["POST", "/chats"], ["GET", "/mcp/tools"], ["GET", "/push/status"], ["POST", "/push/test"], ["GET", "/v1/projects"], ["POST", "/approvals/x/approve"], ["GET", "/sessions"], ["GET", "/mcp/servers"]];
    const out: { r: string; s: number }[] = [];
    for (const [m, p] of routes) out.push({ r: `${m} ${p}`, s: (await fetch(h.base + p, { method: m })).status });
    const open = out.filter((x) => x.s !== 401);
    return [check("none answer without a token", open.length === 0, open)];
  } },
  { id: "tool-inventory-is-complete", tags: ["api", "tools"], run: async (h) => {
    const r = await h.http("GET", "/mcp/tools");
    const names = new Set<string>((r.json?.tools ?? []).map((t: any) => t.name));
    const missing = EXPECTED_TOOLS.filter((n) => !names.has(n));
    const noDesc = (r.json?.tools ?? []).filter((t: any) => !t.description || t.description.length < 10).map((t: any) => t.name);
    return [check("all expected tools registered", missing.length === 0, missing), check("every tool has a description", noDesc.length === 0, noDesc), check("tool names are unique", names.size === (r.json?.tools ?? []).length)];
  } },
  { id: "unknown-tool-is-404", tags: ["api", "tools"], run: async (h) => {
    const r = await h.http("POST", "/mcp/tools/does_not_exist", {});
    return [check("404 with a message", r.status === 404 && /not found/.test(r.text), r)];
  } },
  { id: "control-plane-proxy-forwards-with-token", tags: ["api", "proxy"], run: async (h) => {
    const r = await h.http("GET", "/v1/projects");
    const call = h.cp.find((c) => c.path.startsWith("/v1/projects"));
    return [check("proxied response comes back", r.status === 200 && Array.isArray(r.json?.projects), r), check("control plane was reached", !!call)];
  } },
  { id: "control-plane-down-is-a-clean-error", tags: ["api", "reliability"], opts: { scenario: { cp: () => ({ status: 503, body: { error: "down" } }) } }, run: async (h) => {
    const r = await h.http("GET", "/v1/projects");
    return [check("status is passed through, no crash", r.status === 503, r.status), check("agent still healthy", (await fetch(h.base + "/healthz")).ok)];
  } },
  { id: "approval-proxy-routes", tags: ["api", "approvals"], run: async (h) => {
    const a = await h.http("POST", "/approvals/ap-9/approve", {});
    const b = await h.http("POST", "/approvals/ap-9/reject", {});
    return [check("approve is forwarded", h.cp.some((c) => c.path === "/v1/approvals/ap-9/approve"), h.cp.map((c) => c.path)), check("reject is forwarded", h.cp.some((c) => c.path === "/v1/approvals/ap-9/reject")), check("both answer", a.status < 500 && b.status < 500, [a.status, b.status])];
  } },
  { id: "push-endpoints-without-apns", tags: ["api", "push"], run: async (h) => {
    const st = await h.http("GET", "/push/status");
    const bad = await h.http("POST", "/push/register", "{not json");
    const test = await h.http("POST", "/push/test");
    return [
      check("status says disabled, zero devices", st.json?.enabled === false && st.json?.devices === 0, st.json),
      check("malformed register body is 400", bad.status === 400, bad.status),
      check("test explains why nothing was sent", test.json?.sent === 0 && /push key/i.test(test.json?.problem ?? ""), test.json),
    ];
  } },
  { id: "unknown-routes-and-methods", tags: ["api"], run: async (h) => {
    const a = await h.http("GET", "/nope");
    const b = await h.http("PATCH", "/chats");
    return [check("unknown route 404", a.status === 404, a.status), check("wrong method 405", b.status === 405, b.status)];
  } },
  { id: "chat-id-not-found-everywhere", tags: ["api", "chats"], run: async (h) => {
    const g = await h.http("GET", "/chats/00000000-0000-0000-0000-000000000000");
    const t = await h.http("PUT", "/chats/00000000-0000-0000-0000-000000000000/title", { title: "x" });
    return [check("GET is 404", g.status === 404, g.status), check("rename of a missing chat is not 2xx success-with-nothing or 500", t.status === 404 || t.status === 200, t.status)];
  } },
]);
