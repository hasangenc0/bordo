import { scenarios } from "./lib/checks.js";
import { check, texts } from "./lib/scenario.js";

// Chat persistence and the REST surface the phone uses. Deterministic: scripted model.
scenarios("chats", [
  { id: "create-list-get-delete", tags: ["chats"], run: async (h) => {
    const c = await h.http("POST", "/chats", { title: "first" });
    const id = c.json?.id;
    const list = await h.http("GET", "/chats");
    const got = await h.http("GET", `/chats/${id}`);
    const del = await h.http("DELETE", `/chats/${id}`);
    const gone = await h.http("GET", `/chats/${id}`);
    return [
      check("create returns 201 with an id", c.status === 201 && !!id, c),
      check("list includes the chat", (list.json?.chats ?? []).some((x: any) => x.id === id), list.json),
      check("get returns session and messages", got.status === 200 && !!got.json?.session, got),
      check("delete succeeds", del.status < 300, del),
      check("deleted chat is 404", gone.status === 404, gone.status),
    ];
  } },
  { id: "title-update-and-validation", tags: ["chats"], run: async (h) => {
    const id = (await h.http("POST", "/chats", {})).json?.id;
    const ok = await h.http("PUT", `/chats/${id}/title`, { title: "Renamed" });
    const bad = await h.http("PUT", `/chats/${id}/title`, { title: "" });
    const got = await h.http("GET", `/chats/${id}`);
    return [check("rename ok", ok.status < 300, ok), check("empty title rejected with 400", bad.status === 400, bad), check("title persisted", got.json?.session?.title === "Renamed", got.json?.session)];
  } },
  { id: "messages-persist-and-replay-as-history", tags: ["chats", "persistence"], opts: { script: [{ text: "stored reply" }] }, run: async (h) => {
    const a = await h.ws("persist-1");
    a.send({ type: "message", role: "user", content: "remember this prompt", client_id: "p1" });
    const done = await a.done();
    a.close();
    const b = await h.ws("persist-1");
    await b.until((f) => f.some((x) => x.type === "history"));
    const hist = b.frames.find((x) => x.type === "history");
    const got = await h.http("GET", "/chats/persist-1");
    const roles = (got.json?.messages ?? []).map((m: any) => m.role);
    return [
      check("turn completed", done),
      check("reconnect receives history", !!hist, b.frames),
      check("history has user and assistant", roles.includes("user") && roles.includes("assistant"), roles),
      check("auto title from first message", /remember this prompt/.test(got.json?.session?.title ?? ""), got.json?.session),
    ];
  } },
  { id: "history-survives-agent-restart", tags: ["chats", "persistence"], opts: { script: [{ text: "durable reply" }] }, run: async (h) => {
    const a = await h.ws("restart-1");
    a.send({ type: "message", role: "user", content: "before restart", client_id: "r1" });
    await a.done(); a.close();
    await h.restart();
    const got = await h.http("GET", "/chats/restart-1");
    return [check("both messages still stored after restart", (got.json?.messages ?? []).length >= 2, got.json)];
  } },
  { id: "truncate-validation-and-effect", tags: ["chats"], opts: { script: [{ text: "r1" }, { text: "r2" }] }, run: async (h) => {
    const a = await h.ws("trunc-1");
    a.send({ type: "message", role: "user", content: "one", client_id: "t1" }); await a.done(1);
    a.send({ type: "message", role: "user", content: "two", client_id: "t2" }); await a.done(2);
    a.close();
    const noIdx = await h.http("POST", "/chats/trunc-1/truncate", {});
    const neg = await h.http("POST", "/chats/trunc-1/truncate", { user_index: -1 });
    const far = await h.http("POST", "/chats/trunc-1/truncate", { user_index: 9 });
    const ok = await h.http("POST", "/chats/trunc-1/truncate", { user_index: 1 });
    const got = await h.http("GET", "/chats/trunc-1");
    const users = (got.json?.messages ?? []).filter((m: any) => m.role === "user").length;
    return [
      check("missing user_index is 400", noIdx.status === 400, noIdx.status),
      check("negative user_index is 400", neg.status === 400, neg.status),
      check("index past the end is 404", far.status === 404, far),
      check("truncate succeeds", ok.status < 300, ok),
      check("only the first user message remains", users === 1, got.json?.messages),
    ];
  } },
  { id: "fork-copies-prefix", tags: ["chats"], opts: { script: [{ text: "r1" }, { text: "r2" }] }, run: async (h) => {
    const a = await h.ws("fork-1");
    a.send({ type: "message", role: "user", content: "alpha", client_id: "f1" }); await a.done(1);
    a.send({ type: "message", role: "user", content: "beta", client_id: "f2" }); await a.done(2);
    a.close();
    const noIdx = await h.http("POST", "/chats/fork-1/fork", {});
    const f = await h.http("POST", "/chats/fork-1/fork", { user_index: 1 });
    const id = f.json?.id ?? f.json?.session?.id;
    const copy = id ? await h.http("GET", `/chats/${id}`) : undefined;
    const orig = await h.http("GET", "/chats/fork-1");
    return [
      check("fork without index is 400", noIdx.status === 400, noIdx.status),
      check("fork creates a new chat", !!id && id !== "fork-1", f),
      check("fork holds only messages before the index", (copy?.json?.messages ?? []).filter((m: any) => m.role === "user").length === 1, copy?.json),
      check("original is untouched", (orig.json?.messages ?? []).filter((m: any) => m.role === "user").length === 2, orig.json),
    ];
  } },
  { id: "truncate-refused-while-running", tags: ["chats", "concurrency"], opts: { script: [{ text: "slow" }], delayMs: 2500 }, run: async (h) => {
    const a = await h.ws("busy-1");
    a.send({ type: "message", role: "user", content: "go", client_id: "b1" });
    await a.until((f) => f.some((x) => x.type === "ack"));
    const r = await h.http("POST", "/chats/busy-1/truncate", { user_index: 0 });
    await a.done();
    return [check("truncate while a run is active is 409", r.status === 409, r)];
  } },
  { id: "chats-are-isolated", tags: ["chats", "concurrency"], opts: { script: [{ text: "reply" }] }, run: async (h) => {
    const [a, b] = await Promise.all([h.ws("iso-a"), h.ws("iso-b")]);
    a.send({ type: "message", role: "user", content: "only in A", client_id: "ia" });
    await a.done();
    await new Promise((r) => setTimeout(r, 300));
    const bGot = await h.http("GET", "/chats/iso-b");
    return [
      check("B received no frames from A's turn", !b.frames.some((f) => f.type === "message"), b.frames),
      check("B has no messages stored", (bGot.json?.messages ?? []).length === 0, bGot.json),
    ];
  } },
]);
