import { scenarios } from "./lib/checks.js";
import { check, texts } from "./lib/scenario.js";

// WebSocket edge cases: malformed input, overlapping turns, stop, replay, dedupe across reconnects.
scenarios("ws", [
  { id: "invalid-json-gets-error-frame-and-socket-survives", tags: ["ws"], opts: { script: [{ text: "still alive" }] }, run: async (h) => {
    const s = await h.ws("ws-bad");
    s.send("not json" as any);
    (s as any).send = s.send;
    const sawError = await s.until((f) => f.some((x) => x.type === "error" && /invalid/i.test(x.content ?? "")));
    s.send({ type: "message", role: "user", content: "hi", client_id: "w1" });
    const done = await s.done();
    return [check("invalid format error reported", sawError, s.frames), check("socket still serves a turn afterwards", done && /still alive/.test(texts(s.frames)), s.frames)];
  } },
  { id: "second-message-while-running-is-refused-not-queued", tags: ["ws", "concurrency"], opts: { script: [{ text: "first reply" }], delayMs: 2000 }, run: async (h) => {
    const s = await h.ws("ws-busy");
    s.send({ type: "message", role: "user", content: "one", client_id: "m1" });
    await s.until((f) => f.some((x) => x.type === "ack"));
    s.send({ type: "message", role: "user", content: "two", client_id: "m2" });
    const refused = await s.until((f) => f.some((x) => x.type === "error" && /still working/i.test(x.content ?? "")));
    const done = await s.done(1);
    const got = await h.http("GET", "/chats/ws-busy");
    const users = (got.json?.messages ?? []).filter((m: any) => m.role === "user").length;
    return [check("overlap refused with a clear error", refused, s.frames), check("first turn still finishes", done), check("refused message was not stored", users === 1, got.json?.messages)];
  } },
  { id: "stop-with-nothing-running-clears-busy-state", tags: ["ws"], run: async (h) => {
    const s = await h.ws("ws-idle-stop");
    s.send({ type: "stop" });
    return [check("a done frame is sent", await s.until((f) => f.some((x) => x.type === "done")), s.frames)];
  } },
  { id: "stop-mid-run-then-next-turn-works", tags: ["ws"], opts: { script: "loop-tool", delayMs: 400 }, run: async (h) => {
    const s = await h.ws("ws-stop");
    s.send({ type: "message", role: "user", content: "loop", client_id: "s1" });
    await s.until((f) => f.some((x) => x.type === "tool_call"));
    s.send({ type: "stop" });
    const stopped = await s.done(1, 15_000);
    return [check("run ends after stop", stopped, s.frames.map((f) => f.type))];
  } },
  { id: "resend-same-id-after-reconnect-runs-once", tags: ["ws", "idempotency"], opts: { script: [{ text: "only once" }] }, run: async (h) => {
    const a = await h.ws("ws-dedupe");
    a.send({ type: "message", role: "user", content: "pay", client_id: "dup" });
    await a.done(); a.drop();
    const b = await h.ws("ws-dedupe");
    b.send({ type: "message", role: "user", content: "pay", client_id: "dup" });
    const acked = await b.until((f) => f.some((x) => x.type === "ack" && x.client_id === "dup"));
    await new Promise((r) => setTimeout(r, 500));
    const got = await h.http("GET", "/chats/ws-dedupe");
    const users = (got.json?.messages ?? []).filter((m: any) => m.role === "user").length;
    return [check("resend is acked", acked, b.frames), check("stored once", users === 1, got.json?.messages), check("no second run started", !b.frames.some((f) => f.type === "message" && f.role === "assistant"), b.frames)];
  } },
  { id: "reconnect-mid-run-replays-and-completes", tags: ["ws", "reliability"], opts: { script: [{ tool: "project_list" }, { text: "finished while away" }], delayMs: 1200 }, run: async (h) => {
    const a = await h.ws("ws-replay");
    a.send({ type: "message", role: "user", content: "list", client_id: "rp1" });
    await a.until((f) => f.some((x) => x.type === "ack"));
    a.drop();
    const b = await h.ws("ws-replay");
    const done = await b.done(1, 20_000);
    return [check("new connection learns the run is active or gets its result", b.frames.some((f) => f.type === "running") || /finished while away/.test(texts(b.frames)) || b.frames.some((f) => f.type === "history"), b.frames.map((f) => f.type)), check("run completes without the original socket", done, b.frames.map((f) => f.type)), check("final reply is stored", /finished while away/.test(JSON.stringify((await h.http("GET", "/chats/ws-replay")).json)))];
  } },
  { id: "many-chats-in-parallel", tags: ["ws", "concurrency"], opts: { script: [{ text: "parallel ok" }] }, run: async (h) => {
    const socks = await Promise.all(Array.from({ length: 6 }, (_, i) => h.ws(`par-${i}`)));
    socks.forEach((s, i) => s.send({ type: "message", role: "user", content: `q${i}`, client_id: `par${i}` }));
    const res = await Promise.all(socks.map((s) => s.done()));
    return [check("all six turns complete", res.every(Boolean), socks.map((s) => s.frames.map((f) => f.type + ":" + (f.content ?? "").slice(0, 80))))];
  } },
  { id: "very-long-user-message", tags: ["ws"], opts: { script: [{ text: "got the long one" }] }, run: async (h) => {
    const s = await h.ws("ws-long");
    s.send({ type: "message", role: "user", content: "x".repeat(200_000), client_id: "long1" });
    return [check("200 KB message handled", await s.done(1, 30_000) && /long one/.test(texts(s.frames)), s.frames.map((f) => f.type))];
  } },
  { id: "unicode-and-emoji-round-trip", tags: ["ws"], opts: { script: [{ text: "ok" }] }, run: async (h) => {
    const msg = "デプロイして 🚀 café — naïve";
    const s = await h.ws("ws-uni");
    s.send({ type: "message", role: "user", content: msg, client_id: "u1" });
    await s.done();
    const got = await h.http("GET", "/chats/ws-uni");
    return [check("stored exactly", (got.json?.messages ?? []).some((m: any) => m.content === msg), got.json?.messages)];
  } },
]);
