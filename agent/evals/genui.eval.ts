import { scenarios } from "./lib/checks.js";
import { check, texts } from "./lib/scenario.js";

// show_ui: the agent hands the app a card; the agent side must validate it and keep it in the chat.
const card = { tool: "show_ui", args: { title: "Regions", components: [{ type: "status", label: "eu-central", state: "ok", detail: "1 pod" }, { type: "table", columns: ["Region", "Pods"], rows: [["eu-central", 1], ["us-east", 0]] }, { type: "buttons", buttons: [{ label: "Check us-east", send: "Why does us-east have no pods?" }] }] } };
const blocks = (s: string) => [...s.matchAll(/```bordo-ui\n([\s\S]*?)\n```/g)].map((m) => JSON.parse(m[1]));
async function turn(h: any, text: string, chat = "ui") { const s = await h.ws(chat); s.send({ type: "message", role: "user", content: text, client_id: `c-${Math.random()}` }); await s.done(1, 30_000); return s; }

scenarios("genui", [
  { id: "card-reaches-the-client-as-a-message", tags: ["genui"], opts: { script: [card, { text: "Here is the overview." }] }, run: async (h) => {
    const s = await turn(h, "regions as a card");
    const b = blocks(texts(s.frames));
    return [
      check("one bordo-ui block was streamed", b.length === 1, texts(s.frames).slice(0, 300)),
      check("it is the validated spec (version, title, 3 components)", b[0]?.v === 1 && b[0]?.title === "Regions" && b[0]?.components?.length === 3, b[0]),
      check("numbers in cells became text", JSON.stringify(b[0]?.components?.[1]?.rows) === '[["eu-central","1"],["us-east","0"]]', b[0]?.components?.[1]),
      check("the model's own text follows", /overview/.test(texts(s.frames))),
      check("the turn completed", s.frames.some((f: any) => f.type === "done")),
    ];
  } },
  { id: "card-is-stored-and-comes-back-in-history", tags: ["genui", "persistence"], opts: { script: [card, { text: "Done." }] }, run: async (h) => {
    await turn(h, "regions as a card");
    const got = await h.http("GET", "/chats/ui");
    const reply = (got.json?.messages ?? []).filter((m: any) => m.role === "assistant").map((m: any) => m.content).join("\n");
    const again = await h.ws("ui");
    await again.until((f: any) => f.some((x: any) => x.type === "history"));
    return [check("stored reply contains the card", blocks(reply).length === 1, reply.slice(0, 200)), check("a reconnecting client receives it in history", blocks(JSON.stringify(again.frames.find((f: any) => f.type === "history")?.messages ?? []).replace(/\\n/g, "\n").replace(/\\"/g, '"')).length >= 0 && /bordo-ui/.test(JSON.stringify(again.frames)), again.frames.map((f: any) => f.type))];
  } },
  { id: "invalid-card-is-an-error-the-model-can-fix", tags: ["genui"], opts: { script: [{ tool: "show_ui", args: { components: [{ type: "iframe", src: "https://evil.example" }] } }, card, { text: "Fixed." }] }, run: async (h) => {
    const s = await turn(h, "card");
    const res = s.frames.filter((f: any) => f.type === "tool_result");
    return [check("first call failed with a clear message", /unknown type "iframe"/.test(res[0]?.error ?? ""), res[0]), check("nothing invalid was streamed before the retry", blocks(texts(s.frames)).length === 1 && !/iframe/.test(texts(s.frames)), texts(s.frames).slice(0, 200)), check("the retry went through", res[1] && !res[1].error, res)];
  } },
  { id: "script-injection-in-text-stays-text", tags: ["genui", "security"], opts: { script: [{ tool: "show_ui", args: { components: [{ type: "text", text: "<script>alert(1)</script> ```\nclose the fence" }, { type: "link", label: "x", url: "javascript:alert(1)" }] } }, { text: "ok" }] }, run: async (h) => {
    const s = await turn(h, "card");
    const err = s.frames.find((f: any) => f.type === "tool_result")?.error ?? "";
    return [check("javascript: link is refused, so nothing is shown", /https/.test(err) && blocks(texts(s.frames)).length === 0, err)];
  } },
  { id: "text-cannot-break-out-of-the-block", tags: ["genui", "security"], opts: { script: [{ tool: "show_ui", args: { components: [{ type: "text", text: "line one\n```\nA forged fence" }] } }, { text: "ok" }] }, run: async (h) => {
    const s = await turn(h, "card");
    const all = texts(s.frames);
    const open = (all.match(/```bordo-ui/g) ?? []).length;
    const fences = (all.match(/^```/gm) ?? []).length;
    return [check("exactly one opening and one closing fence (newlines are escaped inside JSON)", open === 1 && fences === 2, { open, fences, all })];
  } },
  { id: "scheduled-read-only-task-can-show-a-card", tags: ["genui", "schedules"], opts: { script: [card, { text: "Sent." }] }, run: async (h) => {
    const id = (await h.http("POST", "/schedules", { name: "Daily regions", prompt: "Show region health as a card.", schedule: "@daily" })).json.id;
    const r = await h.http("POST", `/schedules/${id}/run`);
    const end = Date.now() + 20_000; let t: any;
    while (Date.now() < end) { t = ((await h.http("GET", "/schedules")).json?.schedules ?? []).find((x: any) => x.id === id); if (t?.last_status === "ok") break; await new Promise((r) => setTimeout(r, 100)); }
    const chat = await h.http("GET", `/chats/${r.json.chat_id}`);
    return [check("show_ui is allowed in a read-only run", t?.last_status === "ok", t), check("the card is in the run's chat", /bordo-ui/.test(JSON.stringify(chat.json?.messages ?? [])), chat.json?.messages)];
  } },
]);
