package hetzner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeAPI is an in-memory Hetzner Cloud API.
type fakeAPI struct {
	mu        sync.Mutex
	token     string
	servers   map[int64]*Server
	firewalls map[int64]*Firewall
	attached  map[int64]int64 // firewall id -> server id
	next      int64
	// requests records "METHOD path" for assertions; bodies of the last create calls are kept.
	requests       []string
	lastServerBody CreateServerReq
	lastFWBody     map[string]any
	fwDeleteBusy   int // refuse this many firewall deletes with resource_in_use
	runAfterGets   int // a new server reports "starting" for this many GETs
	gets           map[int64]int
}

func newFake(t *testing.T, token string) (*fakeAPI, *Client) {
	t.Helper()
	f := &fakeAPI{token: token, servers: map[int64]*Server{}, firewalls: map[int64]*Firewall{}, attached: map[int64]int64{}, gets: map[int64]int{}, next: 100}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := New(token)
	c.BaseURL = srv.URL
	return f, c
}

func (f *fakeAPI) count(prefix string) (n int) {
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return
}

func (f *fakeAPI) reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (f *fakeAPI) apiErr(w http.ResponseWriter, code int, c, m string) {
	f.reply(w, code, map[string]any{"error": map[string]string{"code": c, "message": m}})
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		f.apiErr(w, 401, "unauthorized", "unable to authenticate")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.Split(path, "/")
	id := int64(0)
	if len(parts) > 1 {
		id, _ = strconv.ParseInt(parts[1], 10, 64)
	}
	switch {
	case path == "servers" && r.Method == "GET":
		var out []*Server
		for _, s := range f.servers {
			if s.Name == r.URL.Query().Get("name") {
				out = append(out, s)
			}
		}
		f.reply(w, 200, map[string]any{"servers": out})
	case path == "servers" && r.Method == "POST":
		json.NewDecoder(r.Body).Decode(&f.lastServerBody)
		f.next++
		s := &Server{ID: f.next, Name: f.lastServerBody.Name, Status: "initializing", Labels: f.lastServerBody.Labels}
		s.PublicNet.IPv4.IP = "203.0.113." + strconv.FormatInt(f.next%250, 10)
		f.servers[s.ID] = s
		for _, ref := range f.lastServerBody.Firewalls {
			f.attached[ref.Firewall] = s.ID
		}
		f.reply(w, 201, map[string]any{"server": s})
	case parts[0] == "servers" && len(parts) == 2 && r.Method == "GET":
		s := f.servers[id]
		if s == nil {
			f.apiErr(w, 404, "not_found", "server not found")
			return
		}
		f.gets[id]++
		if f.gets[id] > f.runAfterGets {
			s.Status = "running"
		}
		f.reply(w, 200, map[string]any{"server": s})
	case parts[0] == "servers" && len(parts) == 2 && r.Method == "DELETE":
		if f.servers[id] == nil {
			f.apiErr(w, 404, "not_found", "server not found")
			return
		}
		delete(f.servers, id)
		for fw, sv := range f.attached {
			if sv == id {
				delete(f.attached, fw)
			}
		}
		f.reply(w, 200, map[string]any{})
	case path == "firewalls" && r.Method == "GET":
		var out []*Firewall
		for _, fw := range f.firewalls {
			if fw.Name == r.URL.Query().Get("name") {
				out = append(out, fw)
			}
		}
		f.reply(w, 200, map[string]any{"firewalls": out})
	case path == "firewalls" && r.Method == "POST":
		f.lastFWBody = map[string]any{}
		json.NewDecoder(r.Body).Decode(&f.lastFWBody)
		f.next++
		fw := &Firewall{ID: f.next, Name: f.lastFWBody["name"].(string), Labels: map[string]string{}}
		for k, v := range f.lastFWBody["labels"].(map[string]any) {
			fw.Labels[k] = v.(string)
		}
		for _, r := range f.lastFWBody["rules"].([]any) {
			b, _ := json.Marshal(r)
			var rule Rule
			json.Unmarshal(b, &rule)
			fw.Rules = append(fw.Rules, rule)
		}
		f.firewalls[fw.ID] = fw
		f.reply(w, 201, map[string]any{"firewall": fw})
	case parts[0] == "firewalls" && len(parts) == 4 && parts[3] == "set_rules":
		var body struct{ Rules []Rule }
		json.NewDecoder(r.Body).Decode(&body)
		f.firewalls[id].Rules = body.Rules
		f.reply(w, 201, map[string]any{})
	case parts[0] == "firewalls" && len(parts) == 2 && r.Method == "DELETE":
		if f.firewalls[id] == nil {
			f.apiErr(w, 404, "not_found", "firewall not found")
			return
		}
		if _, busy := f.attached[id]; busy || f.fwDeleteBusy > 0 {
			if f.fwDeleteBusy > 0 {
				f.fwDeleteBusy--
			}
			f.apiErr(w, 409, "resource_in_use", "firewall is still applied to resources")
			return
		}
		delete(f.firewalls, id)
		f.reply(w, 200, map[string]any{})
	default:
		f.apiErr(w, 404, "not_found", "no such route "+r.Method+" "+path)
	}
}

func (f *fakeAPI) countExact(req string) (n int) {
	for _, r := range f.requests {
		if r == req {
			n++
		}
	}
	return
}
