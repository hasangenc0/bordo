# Generative UI

The agent can answer with a card instead of a wall of text: a status, table, chart, key-value list, progress bar, list, link or buttons, drawn natively in the iOS app.

Ask for it ("show my regions as a card") or let the agent choose it when the answer is data you would scan. It does not use it for prose.

## How it works

The agent calls the `show_ui` tool with a fixed set of components. The agent checks the input (types, sizes, https-only links) and rejects anything else with a message the model can fix, then writes the result into its reply as a fenced block:

````
```bordo-ui
{"v":1,"title":"Regions","components":[{"type":"status","label":"eu-central","state":"ok"}]}
```
````

Because the card is part of the reply text, it is streamed, saved, replayed after a reconnect and shown when you reopen the chat, with no extra protocol. A client that does not know the block shows it as a code block.

The app draws only the components below. No code from the model is run, and an unknown component shows a one-line note.

## Components

| type | fields |
|---|---|
| `text` | `text`, `style` (`heading`, `body`, `caption`) |
| `status` | `label`, `state` (`ok`, `warn`, `error`, `info`, `pending`), `detail` |
| `key_value` | `items: [{label, value}]` |
| `table` | `columns`, `rows` (up to 8 columns, 50 rows) |
| `list` | `items: [{title, subtitle, state}]` |
| `progress` | `value` (0 to 1), `label`, `detail` |
| `chart` | `kind` (`bar`, `line`), `labels`, `values`, `title`, `unit` |
| `buttons` | `buttons: [{label, send}]` (up to 6) |
| `link` | `label`, `url` (https only) |

## Buttons

Tapping a button does not send anything by itself. The app first shows the exact message the button would send, and you confirm. The text comes from the agent, which may have read a web page, so a button cannot say one thing and do another. The message is sent as your own message, so it goes through the usual approvals.

## Limits

Up to 25 components per card, 30 items in a list, 60 points in a chart. Scheduled (read-only) tasks can show cards too. Cards are drawn by the iOS app; the web console shows the block as code.
