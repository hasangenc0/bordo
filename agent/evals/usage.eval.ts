import { scenarios } from "./lib/checks.js";
import { check } from "./lib/scenario.js";

// Token use is shown while a turn runs ("5m 22s · ↓ 33.1k tokens"), next to each reply, and as a
// history in Observe. Deterministic: the scripted model reports fixed token counts.
scenarios("usage", [
  { id: "live-frames-then-final-usage-and-history", tags: ["usage"], opts: { usageTokens: 1000, script: [{ tool: "project_list" }, { text: "Two projects." }, { text: "Still two." }] },
    run: async (h) => {
      const s = await h.ws("usage-1");
      s.send({ type: "message", role: "user", content: "what do I have?", client_id: "u1" });
      await s.done(1);
      s.send({ type: "message", role: "user", content: "and now?", client_id: "u2" });
      await s.done(2);
      s.close();
      const live = s.frames.filter((f: any) => f.type === "usage");
      const done = s.frames.filter((f: any) => f.type === "done");
      const first: any = done[0];
      const report = await h.http("GET", "/usage?days=7");
      const chat = await h.http("GET", "/chats/usage-1");
      const replies = (chat.json?.messages ?? []).filter((m: any) => m.role === "assistant");
      const j = report.json ?? {};
      return [
        check("a usage frame follows every model call", live.length === 3, live.length),
        check("usage frames carry running totals", (live[1] as any)?.usage?.model_calls === 2 && (live[1] as any)?.usage?.output_tokens === 20, live[1]),
        check("the done frame carries the turn's cost", first?.usage?.model_calls === 2 && first?.usage?.tool_calls === 1 && first?.usage?.input_tokens === 2000, first?.usage),
        check("each stored reply has its usage", replies.length === 2 && replies.every((m: any) => m.usage?.model_calls > 0), replies.map((m: any) => m.usage)),
        check("/usage adds up both turns", j.total?.turns === 2 && j.total?.model_calls === 3 && j.total?.input_tokens === 3000, j.total),
        check("/usage has one row for today", j.days?.length === 1, j.days),
        check("/usage ranks the chat", j.chats?.length === 1 && j.chats[0].turns === 2, j.chats),
      ];
    } },
  { id: "no-usage-yet-is-an-empty-report-not-an-error", tags: ["usage"], run: async (h) => {
    const r = await h.http("GET", "/usage");
    return [check("200 with zero turns", r.status === 200 && r.json?.total?.turns === 0 && Array.isArray(r.json?.days) && r.json.days.length === 0, r)];
  } },
]);
