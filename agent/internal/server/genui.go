package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/hasangenc0/bordo/agent/internal/harness"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// Generative UI: the agent shows a card, table, chart or buttons instead of a wall of text. It is a
// fixed set of components the app draws itself; the model never sends code. The tool checks the
// input and writes the normalised spec into the reply as a fenced "bordo-ui" block, so the same
// text is streamed, stored and replayed, and a client that does not know the block shows it as code.

const (
	uiVersion       = 1
	uiFence         = "bordo-ui"
	maxUIComponents = 25
	maxUIRows       = 50
	maxUICols       = 8
	maxUIItems      = 30
	maxUIPoints     = 60
	maxUIButtons    = 6
	maxUIString     = 500
	maxUIText       = 2000
	maxUISend       = 500
)

var uiStates = map[string]bool{"ok": true, "warn": true, "error": true, "info": true, "pending": true}

type uiBuilder struct{ errs []string }

func (b *uiBuilder) fail(format string, a ...any) { b.errs = append(b.errs, fmt.Sprintf(format, a...)) }

func clip(s string, max int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > max {
		return string([]rune(s)[:max-1]) + "…"
	}
	return s
}

// text turns a scalar into a short string; objects and arrays are not allowed in a cell.
func (b *uiBuilder) text(v any, where string, max int) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return clip(x, max)
	case float64:
		return fmt.Sprintf("%v", x)
	case bool:
		return fmt.Sprintf("%v", x)
	default:
		b.fail("%s must be text or a number", where)
		return ""
	}
}

func objs(v any) []map[string]any {
	arr, _ := v.([]any)
	out := make([]map[string]any, 0, len(arr))
	for _, e := range arr {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func (b *uiBuilder) state(m map[string]any, where string, required bool) string {
	st, _ := m["state"].(string)
	if st == "" {
		if required {
			b.fail("%s needs a state (ok, warn, error, info or pending)", where)
		}
		return ""
	}
	if !uiStates[st] {
		b.fail("%s: state %q is not one of ok, warn, error, info, pending", where, st)
		return ""
	}
	return st
}

func (b *uiBuilder) component(i int, m map[string]any) map[string]any {
	where := fmt.Sprintf("components[%d]", i)
	typ, _ := m["type"].(string)
	out := map[string]any{"type": typ}
	switch typ {
	case "text":
		out["text"] = b.text(m["text"], where+".text", maxUIText)
		if out["text"] == "" {
			b.fail("%s.text is empty", where)
		}
		if st, _ := m["style"].(string); st == "heading" || st == "caption" {
			out["style"] = st
		}
	case "status":
		out["label"] = b.text(m["label"], where+".label", maxUIString)
		out["state"] = b.state(m, where, true)
		if d := b.text(m["detail"], where+".detail", maxUIString); d != "" {
			out["detail"] = d
		}
		if out["label"] == "" {
			b.fail("%s.label is empty", where)
		}
	case "key_value":
		var items []map[string]any
		for _, it := range objs(m["items"]) {
			items = append(items, map[string]any{"label": b.text(it["label"], where+".items.label", maxUIString), "value": b.text(it["value"], where+".items.value", maxUIString)})
		}
		if len(items) == 0 || len(items) > maxUIItems {
			b.fail("%s.items needs 1 to %d entries", where, maxUIItems)
		}
		out["items"] = items
	case "table":
		cols, _ := m["columns"].([]any)
		if len(cols) == 0 || len(cols) > maxUICols {
			b.fail("%s.columns needs 1 to %d columns", where, maxUICols)
		}
		var head []string
		for _, c := range cols {
			head = append(head, b.text(c, where+".columns", 80))
		}
		rows, _ := m["rows"].([]any)
		if len(rows) > maxUIRows {
			b.fail("%s.rows has %d rows; the most is %d (show the top ones and say how many more there are)", where, len(rows), maxUIRows)
		}
		var body [][]string
		for r, row := range rows {
			cells, _ := row.([]any)
			if len(cells) != len(head) {
				b.fail("%s.rows[%d] has %d cells for %d columns", where, r, len(cells), len(head))
				continue
			}
			line := make([]string, len(cells))
			for c, v := range cells {
				line[c] = b.text(v, fmt.Sprintf("%s.rows[%d][%d]", where, r, c), 200)
			}
			body = append(body, line)
		}
		out["columns"], out["rows"] = head, body
	case "list":
		var items []map[string]any
		for _, it := range objs(m["items"]) {
			e := map[string]any{"title": b.text(it["title"], where+".items.title", maxUIString)}
			if s := b.text(it["subtitle"], where+".items.subtitle", maxUIString); s != "" {
				e["subtitle"] = s
			}
			if st := b.state(it, where+".items", false); st != "" {
				e["state"] = st
			}
			items = append(items, e)
		}
		if len(items) == 0 || len(items) > maxUIItems {
			b.fail("%s.items needs 1 to %d entries", where, maxUIItems)
		}
		out["items"] = items
	case "progress":
		v, ok := m["value"].(float64)
		if !ok || v < 0 || v > 1 {
			b.fail("%s.value must be a number from 0 to 1", where)
		}
		out["value"] = v
		out["label"] = b.text(m["label"], where+".label", maxUIString)
		if d := b.text(m["detail"], where+".detail", maxUIString); d != "" {
			out["detail"] = d
		}
	case "chart":
		kind, _ := m["kind"].(string)
		if kind != "bar" && kind != "line" {
			b.fail("%s.kind must be bar or line", where)
		}
		labels, _ := m["labels"].([]any)
		values, _ := m["values"].([]any)
		if len(labels) == 0 || len(labels) > maxUIPoints || len(labels) != len(values) {
			b.fail("%s needs the same number of labels and values, 1 to %d", where, maxUIPoints)
		}
		var ls []string
		var vs []float64
		for _, l := range labels {
			ls = append(ls, b.text(l, where+".labels", 40))
		}
		for _, v := range values {
			f, ok := v.(float64)
			if !ok {
				b.fail("%s.values must all be numbers", where)
			}
			vs = append(vs, f)
		}
		out["kind"], out["labels"], out["values"] = kind, ls, vs
		if t := b.text(m["title"], where+".title", maxUIString); t != "" {
			out["title"] = t
		}
		if u := b.text(m["unit"], where+".unit", 20); u != "" {
			out["unit"] = u
		}
	case "buttons":
		var bs []map[string]any
		for _, it := range objs(m["buttons"]) {
			label := b.text(it["label"], where+".buttons.label", 60)
			send := b.text(it["send"], where+".buttons.send", maxUISend)
			if label == "" || send == "" {
				b.fail("%s: each button needs a label and the message it sends", where)
				continue
			}
			bs = append(bs, map[string]any{"label": label, "send": send})
		}
		if len(bs) == 0 || len(bs) > maxUIButtons {
			b.fail("%s.buttons needs 1 to %d buttons", where, maxUIButtons)
		}
		out["buttons"] = bs
	case "link":
		raw := b.text(m["url"], where+".url", 2000)
		if u, err := url.Parse(raw); err != nil || u.Scheme != "https" || u.Host == "" {
			b.fail("%s.url must be an https:// address", where)
		}
		out["url"], out["label"] = raw, b.text(m["label"], where+".label", 100)
		if out["label"] == "" {
			out["label"] = raw
		}
	case "":
		b.fail("%s has no type", where)
	default:
		b.fail("%s: unknown type %q (use text, status, key_value, table, list, progress, chart, buttons or link)", where, typ)
	}
	return out
}

// buildUI validates a show_ui call and returns the text to put into the reply.
func buildUI(p map[string]any) (string, error) {
	var b uiBuilder
	comps := objs(p["components"])
	if len(comps) == 0 || len(comps) > maxUIComponents {
		return "", fmt.Errorf("components needs 1 to %d entries", maxUIComponents)
	}
	spec := map[string]any{"v": uiVersion}
	if t := b.text(p["title"], "title", maxUIString); t != "" {
		spec["title"] = t
	}
	out := make([]map[string]any, 0, len(comps))
	for i, c := range comps {
		out = append(out, b.component(i, c))
	}
	if len(b.errs) > 0 {
		if len(b.errs) > 6 {
			b.errs = append(b.errs[:6], fmt.Sprintf("…and %d more", len(b.errs)-6))
		}
		return "", fmt.Errorf("the UI was not shown: %s", strings.Join(b.errs, "; "))
	}
	spec["components"] = out
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	return "```" + uiFence + "\n" + string(raw) + "\n```", nil
}

func showUITool() *tools.Tool {
	str := func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	return &tools.Tool{
		Name: "show_ui",
		Description: "Show the user a card instead of plain text: a status, table, chart, key-value list, progress bar, list, link or buttons, drawn natively in the app. " +
			"Use it when the answer is data a person scans (health of regions, a deploy summary, error counts over time, a list of projects with states) or when a next step is best offered as a button. " +
			"Do not use it for prose or for one fact. It shows what you pass and nothing else, so put real values in it; a short sentence in your reply can introduce it. " +
			"Components (each has a type): text{text,style heading|body|caption}; status{label,state ok|warn|error|info|pending,detail}; key_value{items:[{label,value}]}; " +
			"table{columns:[..],rows:[[..]]} (up to 8 columns, 50 rows); list{items:[{title,subtitle,state}]}; progress{value 0-1,label,detail}; " +
			"chart{kind bar|line,labels:[..],values:[numbers],title,unit}; buttons{buttons:[{label,send}]} (tapping asks the user to confirm sending the 'send' text as their next message; at most 6); link{label,url https only}.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title":      str("Optional heading for the whole card"),
				"components": map[string]any{"type": "array", "description": "1 to 25 components, in order", "items": map[string]any{"type": "object"}},
			},
			"required": []string{"components"},
		},
		CallFn: func(ctx context.Context, p map[string]any) (any, error) {
			if harness.Depth(ctx) > 0 {
				return nil, fmt.Errorf("show_ui is for the main conversation; return your findings as text instead")
			}
			block, err := buildUI(p)
			if err != nil {
				return nil, err
			}
			ev := harness.EventsFrom(ctx)
			if ev.Text == nil {
				return nil, fmt.Errorf("there is nowhere to show the UI in this run")
			}
			ev.Text(block)
			return "Shown to the user. Do not repeat its contents in text.", nil
		},
	}
}
