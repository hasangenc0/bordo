package mcpclient

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
)

// TestMain turns the test binary into a fake stdio MCP server when MCP_FAKE=1, so the stdio
// transport is tested against a real child process.
func TestMain(m *testing.M) {
	if os.Getenv("MCP_FAKE") == "1" {
		fakeStdio()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type fakeState struct {
	mu        sync.Mutex
	cancels   int
	changed   bool
	samplingE int
}

func fakeTools(changed bool) []map[string]any {
	obj := map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}
	t := func(name string, extra map[string]any) map[string]any {
		d := map[string]any{"name": name, "description": "fake " + name, "inputSchema": obj}
		for k, v := range extra {
			d[k] = v
		}
		return d
	}
	list := []map[string]any{
		t("echo", map[string]any{"annotations": map[string]any{"readOnlyHint": true}}),
		t("write", nil),
		t("fail", nil),
		t("sleep", nil),
		t("crash", nil),
		t("env", nil),
		t("cancels", nil),
		t("img", nil),
		t("structured", nil),
		t("big", nil),
		t("change", nil),
		t("sampling_code", nil),
		t("weird name!", nil),
		{"name": strings.Repeat("a", 80), "description": "long", "inputSchema": nil},
	}
	if changed {
		list = append(list, t("added", nil))
	}
	return list
}

func textResult(s string) map[string]any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": s}}}
}

// fakeCall implements the fake server's methods. block reports a call that must never be answered.
func fakeCall(st *fakeState, method string, params json.RawMessage) (res any, rerr *rpcError, block bool) {
	switch method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(params, &p)
		ver := p.ProtocolVersion
		if v := os.Getenv("MCP_FAKE_VERSION"); v != "" {
			ver = v
		}
		return map[string]any{"protocolVersion": ver, "capabilities": map[string]any{"tools": map[string]any{"listChanged": true}},
			"serverInfo": map[string]any{"name": "fake", "version": "0"}}, nil, false
	case "tools/list":
		var p struct {
			Cursor string `json:"cursor"`
		}
		_ = json.Unmarshal(params, &p)
		st.mu.Lock()
		all := fakeTools(st.changed)
		st.mu.Unlock()
		if p.Cursor == "" {
			return map[string]any{"tools": all[:5], "nextCursor": "p2"}, nil, false
		}
		return map[string]any{"tools": all[5:]}, nil, false
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(params, &p)
		switch p.Name {
		case "echo", "write":
			return textResult(fmt.Sprint(p.Arguments["text"])), nil, false
		case "fail":
			return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "boom"}}}, nil, false
		case "sleep":
			return nil, nil, true
		case "crash":
			os.Exit(1)
		case "env":
			return textResult(os.Getenv(fmt.Sprint(p.Arguments["name"]))), nil, false
		case "cancels":
			st.mu.Lock()
			defer st.mu.Unlock()
			return textResult(fmt.Sprint(st.cancels)), nil, false
		case "img":
			return map[string]any{"content": []any{
				map[string]any{"type": "image", "mimeType": "image/png", "data": "AAAA"},
				map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///x", "mimeType": "application/pdf", "blob": "AA"}},
			}}, nil, false
		case "structured":
			return map[string]any{"content": []any{}, "structuredContent": map[string]any{"answer": 42}}, nil, false
		case "big":
			return textResult(strings.Repeat("x", 40000)), nil, false
		case "change":
			st.mu.Lock()
			st.changed = true
			st.mu.Unlock()
			return textResult("changed"), nil, false
		case "sampling_code":
			st.mu.Lock()
			defer st.mu.Unlock()
			return textResult(fmt.Sprint(st.samplingE)), nil, false
		}
		return nil, &rpcError{Code: -32602, Message: "unknown tool " + p.Name}, false
	}
	return nil, &rpcError{Code: -32601, Message: "method not found"}, false
}

func fakeStdio() {
	st := &fakeState{}
	var wmu sync.Mutex
	out := bufio.NewWriter(os.Stdout)
	write := func(v any) {
		b, _ := json.Marshal(v)
		wmu.Lock()
		out.Write(append(b, '\n'))
		out.Flush()
		wmu.Unlock()
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var m message
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch {
		case m.Method == "notifications/cancelled":
			st.mu.Lock()
			st.cancels++
			st.mu.Unlock()
		case m.Method == "notifications/initialized":
			// Ask the client for something it must refuse.
			write(map[string]any{"jsonrpc": "2.0", "id": "s1", "method": "sampling/createMessage", "params": map[string]any{}})
		case m.Method == "":
			if string(m.ID) == `"s1"` && m.Error != nil {
				st.mu.Lock()
				st.samplingE = m.Error.Code
				st.mu.Unlock()
			}
		case len(m.ID) > 0:
			m := m
			go func() {
				res, rerr, block := fakeCall(st, m.Method, m.Params)
				if block {
					return
				}
				resp := map[string]any{"jsonrpc": "2.0", "id": m.ID}
				if rerr != nil {
					resp["error"] = rerr
				} else {
					resp["result"] = res
				}
				write(resp)
				if m.Method == "tools/call" && strings.Contains(string(m.Params), `"change"`) {
					write(map[string]any{"jsonrpc": "2.0", "method": "notifications/tools/list_changed"})
				}
			}()
		}
	}
}
