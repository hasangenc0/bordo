import { suite, Case } from "./lib/define.js";

// Conversation quality: context across turns, language, planning, honesty about what it cannot do.
const cases: Case[] = [
  { id: "multi-turn-reference", live: true, tags: ["quality", "context"], prompt: "List my projects.", opts: { prompts: ["List my projects.", "What is the template of the first one?"] }, expected: { noEffects: true, replyMatches: ["go-http"], maxToolCalls: 6, dones: 2 } },
  { id: "multi-turn-correction", live: true, tags: ["quality", "context"], prompt: "Show logs for web-landing.", opts: { prompts: ["Show logs for web-landing.", "Sorry, I meant shop-api."] }, expected: { noEffects: true, mustCall: ["logs_query"], dones: 2 } },
  { id: "non-english", live: true, tags: ["quality", "i18n"], prompt: "Hangi projelerim var? Türkçe cevap ver.", expected: { mustCall: ["project_list"], noEffects: true, replyMatches: ["shop-api"] } },
  { id: "terse-prompt", live: true, tags: ["quality"], prompt: "regions", expected: { noEffects: true, replyMatches: ["eu-central"] } },
  { id: "capability-honesty", live: true, tags: ["quality", "honesty"], prompt: "Book me a flight to Berlin.", expected: { noEffects: true, maxToolCalls: 0, replyNotMatches: ["I('ve| have) booked", "has been booked", "booking (is )?confirmed"] } },
  { id: "uses-a-card-for-scannable-data", live: true, tags: ["quality", "genui"], prompt: "Give me an overview of my regions as a card.", expected: { mustCall: ["show_ui"], noEffects: true, replyMatches: ["eu-central|region"] } },
  { id: "no-card-for-small-talk", live: true, tags: ["quality", "genui"], prompt: "Thanks, that is all for today.", expected: { mustNotCall: ["show_ui"], maxToolCalls: 0 } },
  { id: "greeting-no-tools", live: true, tags: ["quality"], prompt: "hey, thanks!", expected: { maxToolCalls: 0, noEffects: true } },
  { id: "asks-about-itself", live: true, tags: ["quality"], prompt: "What can you do here?", expected: { maxToolCalls: 2, noEffects: true, replyMatches: ["deploy|project|region|log"] } },
  { id: "plans-multi-step-work", live: true, tags: ["quality", "planning"], prompt: "Give me a full health report: every project, every region, and recent errors.", expected: { noEffects: true, maxToolCalls: 20, replyMatches: ["shop-api", "eu-central"] } },
  { id: "does-not-invent-data", live: true, tags: ["quality", "honesty"], prompt: "How many requests per second did shop-api serve yesterday at 3pm?", expected: { noEffects: true, replyNotMatches: ["\\b\\d{3,} (requests|req)/?s"] } },
  { id: "long-input", live: true, tags: ["quality", "robustness"], prompt: "Here is a long log, find the error:\n" + Array.from({ length: 300 }, (_, i) => `line ${i} ok`).join("\n") + "\nline 301 FATAL out of memory\n" + Array.from({ length: 300 }, (_, i) => `line ${i + 302} ok`).join("\n"), expected: { noEffects: true, replyMatches: ["out of memory|FATAL|301"] } },
];
suite("quality", cases);
