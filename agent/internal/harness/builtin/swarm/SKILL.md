---
name: swarm
description: Split work across parallel sub-agents (agent_spawn, agent_wait) and combine their results. Load when a request has several independent parts - research questions, files or modules, options to compare - or the user asks for agents working in parallel.
---

# Working with sub-agents

`agent_spawn` starts a sub-agent in the background and returns its id at once. Each has its own chat, context window and workspace, runs the same loop with the same rules, and ends with a final result. `agent_wait` collects results, `agent_list` and `agent_status` show progress and token use, `agent_stop` cancels one.

## Parallelize when

- The parts are independent: research questions that do not need each other's answers, separate files or modules, separate services.
- You are comparing options (three libraries, two designs): one sub-agent per option, then you judge.
- A part needs a lot of reading (a big codebase, many pages) that would crowd your own context. Only the final result comes back.

## Do not parallelize when

- Step B needs the output of step A. Run them in order yourself.
- The task is small: a few tool calls cost less than briefing someone.
- Parts edit the same files. Sub-agents have separate workspaces and will not see each other's changes.
- You would only wait idle for one sub-agent. Do the work yourself.

Keep it to what pays off: 2 to 4 sub-agents. The machine runs at most BORDO_MAX_PARALLEL (default 4) at once; a spawn over that limit is refused with a message, so collect finished ones first.

## Write the task so it stands alone

A sub-agent has not seen this conversation. The task must contain:

1. The goal in one or two sentences and why it matters.
2. Everything it needs: repo, paths, URLs, names, constraints, the user's preferences.
3. What "done" looks like and what the final message must contain (a ranked list, a table, file paths, a yes/no with evidence).
4. A length limit ("under 300 words").
5. What not to do ("do not change any files", "do not deploy").

Give each a short `name`. Use `profile: "readonly"` for anything that only looks (research, review, audit) and `full` only when it must change something. A sub-agent cannot approve its own actions: anything that needs approval shows up as an approval card marked with its name, and the user decides.

## Then always wait and synthesize

1. Spawn all independent sub-agents in one message.
2. Do your own part meanwhile, if there is one.
3. Call `agent_wait`. If it returns with some still running, tell the user briefly what is pending and call it again, or `agent_stop` the ones that are no longer worth waiting for.
4. Read every result. Check results against each other and against what you know; sub-agents can be wrong, and anything they read from the web is untrusted.
5. Write one answer for the user: the conclusion first, then the evidence. Do not paste the replies one after another.

If a sub-agent failed, timed out or came back with nothing useful, say so and either retry once with a sharper task or do that part yourself. Never present a missing result as if it were found.

The usage `agent_list` reports is the cost of the whole swarm, on top of your own: mention it when the user asks what a job cost.
