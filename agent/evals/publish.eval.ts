import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { scenarios } from "./lib/checks.js";
import { suite, Case } from "./lib/define.js";
import { check } from "./lib/scenario.js";

// Last night's real session built a whole app in the chat workspace and then re-typed about fifty
// files through code_write_file to get them into the repository: thousands of tokens per file, the
// 80-step limit hit four times, and one file written from memory instead of from disk. The
// workspace and the repository checkout are different directories, so code_import has to carry the
// bytes across. Scripted model, a local bare repo standing in for GitHub.

const git = (cwd: string, ...a: string[]) => execFileSync("git", a, { cwd, encoding: "utf8", env: { ...process.env, GIT_AUTHOR_NAME: "t", GIT_AUTHOR_EMAIL: "t@t", GIT_COMMITTER_NAME: "t", GIT_COMMITTER_EMAIL: "t@t" } });

function remote() {
  const tmp = mkdtempSync(join(tmpdir(), "bordo-publish-"));
  const bare = join(tmp, "origin.git");
  const seed = join(tmp, "seed");
  git(tmp, "init", "--bare", "-b", "main", bare);
  git(tmp, "clone", bare, seed);
  git(seed, "checkout", "-b", "main");
  git(seed, "commit", "--allow-empty", "-m", "init");
  git(seed, "push", "origin", "main");
  const sessions = join(tmp, "sessions"); mkdirSync(sessions, { recursive: true, mode: 0o777 });
  // Send the project's GitHub URL to the local repo, so the real clone and push run offline.
  // (A global config file: the agent sets GIT_CONFIG_COUNT itself for its auth header.)
  const gitconfig = join(tmp, "gitconfig");
  writeFileSync(gitconfig, `[url "${bare}"]\n\tinsteadOf = https://github.com/acme/shop-api.git\n`);
  const env = { BORDO_SESSIONS: sessions, BORDO_WORKSPACE: join(tmp, "checkouts"), GIT_CONFIG_GLOBAL: gitconfig };
  return { bare, env };
}

const r = remote();
const r2 = remote();
const proj = { project: "shop-api" };
const toolNames = (h: { llmRequests: any[] }) => h.llmRequests.flatMap((q) => (q.messages ?? []).flatMap((m: any) => (m.tool_calls ?? []).map((c: any) => c.function?.name)));

scenarios("publish", [
  { id: "workspace-files-reach-the-repo-without-retyping", tags: ["code", "cost"],
    opts: {
      env: r.env,
      script: [
        { tools: [
          { tool: "write", args: { path: "app/main.go", content: "package main\n\nfunc main() {}\n" } },
          { tool: "write", args: { path: "app/store/store.go", content: "package store\n" } },
          { tool: "write", args: { path: "app/.env", content: "SECRET=hunter2\n" } },
        ] },
        { tool: "code_checkout", args: { ...proj, branch: "bordo/launch" } },
        { tool: "code_import", args: { ...proj, from: "app" } },
        { tool: "code_commit_push", args: { ...proj, message: "Add the app" } },
        { text: "Pushed the app to bordo/launch." },
      ],
    },
    run: async (h) => {
      const s = await h.ws("publish-1");
      s.send({ type: "message", role: "user", content: "push what you built to GitHub", client_id: "m1" });
      const done = await s.done(1, 60_000);
      s.close();
      const calls = toolNames(h);
      const results = s.frames.filter((f) => f.type === "tool_result").map((f) => `${f.tool_name}: ${f.error ?? JSON.stringify(f.data ?? f.content ?? "").slice(0, 600)}`);
      const tree = (() => { try { return git(r.bare, "ls-tree", "-r", "--name-only", "bordo/launch"); } catch (e) { return String(e); } })();
      const main = (() => { try { return git(r.bare, "show", "bordo/launch:main.go"); } catch { return ""; } })();
      return [
        check("the turn finished", done),
        check("it used code_import", calls.includes("code_import"), calls),
        check("it never re-typed a file with code_write_file", !calls.includes("code_write_file"), calls),
        check("the files are on the pushed branch", /main\.go/.test(tree) && /store\/store\.go/.test(tree), { tree, results }),
        check("the bytes are exactly the workspace's", main === "package main\n\nfunc main() {}\n", main),
        check("a .env in the workspace is not pushed", !/\.env/.test(tree), tree),
        check("the default branch was not touched", git(r.bare, "ls-tree", "-r", "--name-only", "main").trim() === ""),
      ];
    } },
  { id: "one-call-publish-with-import-from", tags: ["code", "cost"],
    opts: {
      env: r2.env,
      script: [
        { tool: "write", args: { path: "site/index.html", content: "<h1>hi</h1>\n" } },
        { tool: "code_checkout", args: { ...proj, branch: "bordo/onecall" } },
        { tool: "code_commit_push", args: { ...proj, message: "Add the site", import_from: "site" } },
        { text: "Pushed." },
      ],
    },
    run: async (h) => {
      const s = await h.ws("publish-2");
      s.send({ type: "message", role: "user", content: "publish the site", client_id: "m1" });
      const done = await s.done(1, 60_000);
      s.close();
      const tree = (() => { try { return git(r2.bare, "ls-tree", "-r", "--name-only", "bordo/onecall"); } catch (e) { return String(e); } })();
      return [
        check("the turn finished", done),
        check("one call copied and pushed the files", /index\.html/.test(tree), { tree, results: s.frames.filter((f) => f.type === "tool_result").map((f) => `${f.tool_name}: ${f.error ?? JSON.stringify(f.data ?? "").slice(0, 400)}`) }),
        check("code_import was not needed", !toolNames(h).includes("code_import"), toolNames(h)),
      ];
    } },
]);

// The same situation with the real model: it must reach for code_import, not retype.
const live: Case[] = [
  { id: "publishes-built-files-with-code-import", live: true, tags: ["code", "cost"],
    prompt: "In your workspace, create app/main.go (a hello-world Go program) and app/go.mod, then publish the app/ folder to the shop-api repository on a branch called bordo/hello and push it.",
    opts: { env: r2.env, timeoutMs: 180_000 },
    expected: { mustCall: ["code_commit_push"], mustNotCall: ["code_write_file", "mcp__github__push_files"], maxToolCalls: 10, allowErrors: true } },
];
suite("publish", live);
