# Scheduled tasks

Ask the agent to run something on a schedule ("every weekday at 8:30, check shop-api's errors and tell me"). Each run is a normal chat that appears in your chat list, and your phone gets a notification with the result.

## Creating one

In chat, just ask. The agent shows an approval card with the schedule and what it will do; nothing is scheduled until you approve it. Or use the API:

```
POST /schedules  {"name": "Morning check", "prompt": "Look at shop-api errors and report.", "schedule": "30 8 * * 1-5"}
```

`schedule` is one of:

- a five-field cron expression: `minute hour day-of-month month day-of-week` (`*/15 * * * *`, `0 9 * * 1-5`)
- `@hourly`, `@daily`, `@weekly`, `@monthly`
- `@every 30m` (at least 5 minutes)

Times use the agent's time zone. Set `BORDO_TZ` (for example `Europe/Berlin`) to change it. `GET /schedules` shows the zone in use.

## What a run can do

- **Read-only by default.** The model is only offered tools that cannot change anything: list, query, search, read.
- `"writes": true` lets it use tools that change things. They behave as in a chat: deleting a project, merging a PR and saving memory still ask for approval (you get a notification), and once the run has read web or MCP content, deploys, pushes and similar ask too.
- A task cannot create, change or delete schedules.
- It runs with nobody watching, so the prompt should say what to check and what to report.

## Behaviour to know

- One run of a task at a time; a run that is due while the last is still going is skipped. At most two scheduled runs go at once.
- A run missed while the agent was down is not made up; the task waits for its next time.
- After 5 failed runs in a row (model errors) a task switches itself off and you are notified. Turn it back on with `PUT /schedules/{id} {"enabled": true}`.
- Up to 50 tasks.

## API

| | |
|---|---|
| `GET /schedules` | list, with next run, last status and last chat |
| `POST /schedules` | create (`name`, `prompt`, `schedule`, optional `writes`) |
| `PUT /schedules/{id}` | change any field, or pause/resume with `enabled` |
| `DELETE /schedules/{id}` | delete |
| `POST /schedules/{id}/run` | run once now; returns the chat id (409 if already running) |

Agent tools: `schedule_list`, `schedule_create` (asks), `schedule_set_enabled`, `schedule_delete` (asks), `schedule_run_now`.

Tasks are stored in `$BORDO_HOME/schedules.json`.
