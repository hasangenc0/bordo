---
name: coding
description: Write, change, debug or review code in a workspace - scripts, tools, features, bug fixes, tests. Use for any programming task that is not operating the Bordo platform itself.
---

# Coding

Work in the chat's workspace (your `bash`, `read`, `write`, `edit`, `glob`, `grep` tools act there; files persist between messages).

1. **Understand before changing.** `glob`/`grep`/`read` the relevant files first. Match the project's language, style, naming and test layout. If the task is unclear in a way that changes the design, ask one precise question; otherwise decide and say what you assumed.
2. **Plan non-trivial work** with `todo_write`: small steps, one in progress at a time.
3. **Make the smallest change that does the job.** Prefer `edit` over rewriting a file. Do not add features, abstractions or comments nobody asked for. Keep unrelated code as it is.
4. **Verify with real runs.** Run the tests, the build or the script with `bash` and read the output. Report actual results. If you could not run something, say so; never claim a pass you did not see. A fix for a bug starts with reproducing it.
5. **Debug from evidence.** Read the error, form one hypothesis, test it, repeat. Do not change several things at once.
6. **Dependencies and network.** `bash` has internet access for package installs but no secrets and no route to private networks. Pin versions you add.
7. **Shipping.** For a repo on GitHub, use the code_* tools or a GitHub MCP server: work on a branch, commit with a clear message, open a pull request, and never push to the default branch. Do not merge without the user's approval.
8. **Finish with a short report:** what changed (files), how you verified it, what is left or risky.

Long-running servers do not survive between `bash` calls (each call's processes are stopped when it returns). Start a server, hit it and stop it inside one command, for example `(python app.py & sleep 2; curl -s localhost:8000; kill %1)`.
