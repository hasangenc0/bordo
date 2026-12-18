import { scenarios } from "./lib/checks.js";
import { check, texts } from "./lib/scenario.js";

// Long chats make the model worse before they make it fail. /compact (and the automatic version)
// replace the older conversation with a summary for the model while the chat stays intact for the
// user. Deterministic: the scripted model answers the summary request like any other call.
const bodies = (h: { llmRequests: any[] }) => h.llmRequests.map((r) => JSON.stringify(r));

scenarios("compact", [
  { id: "compact-command-summarises-and-the-next-turn-starts-from-it", tags: ["compact", "context"],
    opts: { script: [{ text: "reply to first" }, { text: "reply to second" }, { text: "SUMMARY-OF-THE-WORK" }, { text: "carrying on" }] },
    run: async (h) => {
      const s = await h.ws("compact-1");
      s.send({ type: "message", role: "user", content: "FIRST-QUESTION about the logo", client_id: "c1" });
      await s.done(1);
      s.send({ type: "message", role: "user", content: "SECOND-QUESTION about pricing", client_id: "c2" });
      await s.done(2);
      s.send({ type: "message", role: "user", content: "/compact", client_id: "c3" });
      await s.done(3);
      const note = texts(s.frames);
      s.send({ type: "message", role: "user", content: "what is next?", client_id: "c4" });
      await s.done(4);
      s.close();
      const last = bodies(h).at(-1) ?? "";
      const stored = await h.http("GET", "/chats/compact-1");
      const all = (stored.json?.messages ?? []).map((m: any) => m.content).join("\n");
      return [
        check("it confirms the compaction", /Compacted the conversation/.test(note), note),
        check("the next turn is given the summary", last.includes("SUMMARY-OF-THE-WORK"), last.slice(0, 300)),
        check("the older messages are no longer sent", !last.includes("FIRST-QUESTION") && !last.includes("SECOND-QUESTION"), last.slice(0, 300)),
        check("the new message is sent", last.includes("what is next?")),
        check("the user still sees the whole conversation", all.includes("FIRST-QUESTION") && all.includes("reply to second"), all),
      ];
    } },
  { id: "compact-with-nothing-to-compact-changes-nothing", tags: ["compact"], opts: { script: [{ text: "should not be used" }] },
    run: async (h) => {
      const s = await h.ws("compact-2");
      s.send({ type: "message", role: "user", content: "/compact", client_id: "c1" });
      const done = await s.done(1);
      s.close();
      return [check("it finishes", done), check("it says nothing was compacted", /Nothing was compacted/.test(texts(s.frames)), texts(s.frames)), check("no model call was made", h.llmRequests.length === 0, h.llmRequests.length)];
    } },
]);
