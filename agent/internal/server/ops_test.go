package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

const (
	opsSupToken     = "supervisor-token-0123456789abcdef"
	opsClientSecret = "RUNTIME-client-secret-xyz-123"
	opsAccessToken  = "ACCESS-TOKEN-SHOULD-NEVER-LEAK"
	opsLeakedValue  = "LEAKED-SECRET-VALUE-9876"
)

func opsRouter() http.Handler {
	r := chi.NewRouter()
	newOps(&Server{logger: newLogger("error")}).routes(r)
	return r
}

func opsDo(t *testing.T, method, path string, body any) (int, map[string]any, string) {
	t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		rd = strings.NewReader(string(raw))
	}
	req := httptest.NewRequest(method, path, rd)
	w := httptest.NewRecorder()
	opsRouter().ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out, w.Body.String()
}

// fakeSupervisor records what the agent sends it and answers from a script.
type fakeSupervisor struct {
	mu       sync.Mutex
	auth     []string
	bodies   []string
	services string                                   // JSON for GET /services
	restart  func(w http.ResponseWriter, body string) // POST /restart
	srv      *httptest.Server
}

func newFakeSupervisor(t *testing.T) *fakeSupervisor {
	t.Helper()
	f := &fakeSupervisor{services: `{"services":[{"name":"bordod","state":"running","uptime_seconds":42},{"name":"cloudflared","state":"absent"}]}`}
	f.restart = func(w http.ResponseWriter, _ string) {
		w.WriteHeader(202)
		_, _ = io.WriteString(w, `{"restarting":["bordod"]}`)
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.bodies = append(f.bodies, r.Method+" "+r.URL.Path+" "+string(b))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/services":
			_, _ = io.WriteString(w, f.services)
		case r.Method == "POST" && r.URL.Path == "/restart":
			f.restart(w, string(b))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.srv.Close)
	t.Setenv("BORDO_SUPERVISOR_URL", f.srv.URL)
	t.Setenv("BORDO_SUPERVISOR_TOKEN", opsSupToken)
	return f
}

func TestStatusWithoutASupervisor(t *testing.T) {
	t.Setenv("BORDO_SUPERVISOR_URL", "")
	t.Setenv("BORDO_SUPERVISOR_TOKEN", "")
	code, out, _ := opsDo(t, "GET", "/ops/status", nil)
	if code != 200 || out["supervisor"] != false || len(out["restartable"].([]any)) != 4 {
		t.Fatalf("%d %v", code, out)
	}
	// URL without a token (or the reverse) is also "not available": never call out unauthenticated.
	t.Setenv("BORDO_SUPERVISOR_URL", "http://127.0.0.1:1")
	if _, out, _ := opsDo(t, "GET", "/ops/status", nil); out["supervisor"] != false {
		t.Fatalf("%v", out)
	}
}

func TestStatusWithASupervisor(t *testing.T) {
	f := newFakeSupervisor(t)
	code, out, _ := opsDo(t, "GET", "/ops/status", nil)
	if code != 200 || out["supervisor"] != true {
		t.Fatalf("%d %v", code, out)
	}
	svcs := out["services"].([]any)
	if len(svcs) != 2 || svcs[0].(map[string]any)["name"] != "bordod" || svcs[0].(map[string]any)["uptime_seconds"].(float64) != 42 {
		t.Fatalf("%v", svcs)
	}
	if len(f.auth) != 1 || f.auth[0] != "Bearer "+opsSupToken {
		t.Fatalf("the agent must authenticate to the supervisor: %v", f.auth)
	}
	f.srv.Close() // the supervisor goes away
	if _, out, _ := opsDo(t, "GET", "/ops/status", nil); out["supervisor"] != false || out["error"] == nil {
		t.Fatalf("an unreachable supervisor is reported, not a 500: %v", out)
	}
}

func TestRestartValidation(t *testing.T) {
	f := newFakeSupervisor(t)
	for name, body := range map[string]any{
		"unknown":       map[string]any{"services": []string{"postgres"}},
		"sandbox":       map[string]any{"services": []string{"bordo-sandbox"}},
		"supervisor":    map[string]any{"services": []string{"bordo-supervisor"}},
		"mixed":         map[string]any{"services": []string{"bordod", "x"}},
		"empty":         map[string]any{"services": []string{}},
		"too many":      map[string]any{"services": []string{"a", "b", "c", "d", "e"}},
		"extra field":   `{"services":["bordod"],"all":true}`,
		"not json":      `restart everything`,
		"wrong type":    `{"services":"bordod"}`,
		"huge":          `{"services":["` + strings.Repeat("x", 9000) + `"]}`,
		"path in name":  map[string]any{"services": []string{"../bordod"}},
		"shell in name": map[string]any{"services": []string{"bordod;id"}},
	} {
		if code, _, _ := opsDo(t, "POST", "/ops/restart", body); code != 400 {
			t.Errorf("%s: got %d, want 400", name, code)
		}
	}
	if len(f.bodies) != 0 {
		t.Fatalf("a rejected request must not reach the supervisor: %v", f.bodies)
	}
}

func TestRestartUnavailableWithoutASupervisor(t *testing.T) {
	t.Setenv("BORDO_SUPERVISOR_URL", "")
	t.Setenv("BORDO_SUPERVISOR_TOKEN", "")
	code, out, _ := opsDo(t, "POST", "/ops/restart", map[string]any{"services": []string{"bordod"}})
	if code != 409 || !strings.Contains(out["error"].(string), "supervisor") {
		t.Fatalf("%d %v", code, out)
	}
	// configured but not running
	t.Setenv("BORDO_SUPERVISOR_URL", "http://127.0.0.1:1")
	t.Setenv("BORDO_SUPERVISOR_TOKEN", opsSupToken)
	if code, _, _ := opsDo(t, "POST", "/ops/restart", map[string]any{"services": []string{"bordod"}}); code != 409 {
		t.Fatalf("a supervisor that is down is a 409, got %d", code)
	}
}

func TestRestartIsForwardedWithTheToken(t *testing.T) {
	f := newFakeSupervisor(t)
	code, out, _ := opsDo(t, "POST", "/ops/restart", map[string]any{"services": []string{"bordod"}})
	if code != 202 || out["restarting"].([]any)[0] != "bordod" {
		t.Fatalf("%d %v", code, out)
	}
	if len(f.bodies) != 1 || f.bodies[0] != `POST /restart {"services":["bordod"]}` || f.auth[0] != "Bearer "+opsSupToken {
		t.Fatalf("%v %v", f.bodies, f.auth)
	}
}

func TestRestartRelaysRefusals(t *testing.T) {
	f := newFakeSupervisor(t)
	f.restart = func(w http.ResponseWriter, _ string) {
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"error":"bordod was restarted a moment ago; wait before restarting it again","retry_after_seconds":7}`)
	}
	code, out, _ := opsDo(t, "POST", "/ops/restart", map[string]any{"services": []string{"bordod"}})
	if code != 409 || out["retry_after_seconds"].(float64) != 7 || !strings.Contains(out["error"].(string), "a moment ago") {
		t.Fatalf("%d %v", code, out)
	}
	f.restart = func(w http.ResponseWriter, _ string) {
		w.WriteHeader(404)
		_, _ = io.WriteString(w, `{"error":"no container for service cloudflared (is it part of this stack and started?)"}`)
	}
	if code, out, _ := opsDo(t, "POST", "/ops/restart", map[string]any{"services": []string{"cloudflared"}}); code != 409 || !strings.Contains(out["error"].(string), "cloudflared") {
		t.Fatalf("a missing container is reported as a conflict the app can show: %d %v", code, out)
	}
	f.restart = func(w http.ResponseWriter, _ string) {
		w.WriteHeader(500)
		_, _ = io.WriteString(w, `<html>internal details</html>`)
	}
	if code, out, body := opsDo(t, "POST", "/ops/restart", map[string]any{"services": []string{"bordod"}}); code != 502 || strings.Contains(body, "internal details") {
		t.Fatalf("raw upstream bodies are not relayed: %d %v", code, out)
	}
}

// ---- /ops/secrets ----

type fakeInfisicalOps struct {
	mu      sync.Mutex
	queries []string
	have    map[string][]string // path -> names
	loginOK bool
	srv     *httptest.Server
}

func newFakeInfisicalOps(t *testing.T, have map[string][]string) *fakeInfisicalOps {
	t.Helper()
	f := &fakeInfisicalOps{have: have, loginOK: true}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v1/auth/universal-auth/login":
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			if !f.loginOK || b["clientId"] != "rt-client" || b["clientSecret"] != opsClientSecret {
				w.WriteHeader(401)
				// A careless upstream that echoes the credential it was given.
				_, _ = io.WriteString(w, `{"message":"invalid credentials for `+b["clientSecret"]+`"}`)
				return
			}
			_, _ = io.WriteString(w, `{"accessToken":"`+opsAccessToken+`"}`)
		case r.Method == "GET" && r.URL.Path == "/api/v3/secrets/raw":
			if r.Header.Get("Authorization") != "Bearer "+opsAccessToken {
				w.WriteHeader(401)
				return
			}
			f.queries = append(f.queries, r.URL.RawQuery)
			names, ok := f.have[r.URL.Query().Get("secretPath")]
			if !ok {
				w.WriteHeader(404)
				_, _ = io.WriteString(w, `{"message":"folder not found"}`)
				return
			}
			var items []map[string]any
			for _, n := range names {
				// Even if a server returned values for a names-only request, they must not get out.
				items = append(items, map[string]any{"secretKey": n, "secretValue": opsLeakedValue})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"secrets": items})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func setInfisicalEnv(t *testing.T, f *fakeInfisicalOps, secret string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "infisical_client_secret")
	if err := os.WriteFile(file, []byte(secret+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BORDO_INFISICAL_SECRET_FILE", file)
	t.Setenv("INFISICAL_SITE_URL", f.srv.URL)
	t.Setenv("INFISICAL_PROJECT_ID", "proj-1")
	t.Setenv("INFISICAL_ENVIRONMENT", "prod")
	t.Setenv("INFISICAL_CLIENT_ID", "rt-client")
}

func presentMap(list []any) map[string]bool {
	m := map[string]bool{}
	for _, e := range list {
		x := e.(map[string]any)
		m[x["name"].(string)] = x["present"].(bool)
	}
	return m
}

func TestSecretsReportsPresenceByNameOnly(t *testing.T) {
	f := newFakeInfisicalOps(t, map[string][]string{
		"/shared":  {"BORDO_INTERNAL_TOKEN", "BORDO_AGENT_TOKEN"},
		"/console": {}, // password missing
		"/agent":   {"ANTHROPIC_API_KEY"},
		// /cloudflared and /access were never created: 404 means "none"
	})
	setInfisicalEnv(t, f, opsClientSecret)
	code, out, body := opsDo(t, "GET", "/ops/secrets", nil)
	if code != 200 || out["configured"] != true || out["checked"] != true || out["error"] != nil {
		t.Fatalf("%d %v", code, out)
	}
	if out["project_id"] != "proj-1" || out["environment"] != "prod" || out["site_url"] != f.srv.URL {
		t.Errorf("%v", out)
	}
	req, opt := presentMap(out["required"].([]any)), presentMap(out["optional"].([]any))
	if !req["BORDO_INTERNAL_TOKEN"] || !req["BORDO_AGENT_TOKEN"] || req["BORDO_CONSOLE_PASSWORD"] {
		t.Errorf("required: %v", req)
	}
	if !opt["ANTHROPIC_API_KEY"] || opt["DEEPSEEK_API_KEY"] || opt["CLOUDFLARE_TUNNEL_TOKEN"] || opt["BORDO_SUPERVISOR_TOKEN"] {
		t.Errorf("optional: %v", opt)
	}
	for _, leak := range []string{opsLeakedValue, opsClientSecret, opsAccessToken} {
		if strings.Contains(body, leak) {
			t.Fatalf("the response leaks %q: %s", leak, body)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queries) != 5 {
		t.Errorf("one list per folder: %v", f.queries)
	}
	for _, q := range f.queries {
		if !strings.Contains(q, "viewSecretValue=false") {
			t.Errorf("values must not be requested: %s", q)
		}
	}
}

func TestSecretsWhenNotConfigured(t *testing.T) {
	for _, k := range []string{"INFISICAL_PROJECT_ID", "INFISICAL_CLIENT_ID", "INFISICAL_SITE_URL", "INFISICAL_ENVIRONMENT"} {
		t.Setenv(k, "")
	}
	t.Setenv("BORDO_INFISICAL_SECRET_FILE", filepath.Join(t.TempDir(), "missing"))
	code, out, _ := opsDo(t, "GET", "/ops/secrets", nil)
	if code != 200 || out["configured"] != false || out["checked"] != false || out["error"] == nil {
		t.Fatalf("%d %v", code, out)
	}
	if len(out["required"].([]any)) != 3 {
		t.Fatalf("the list of expected secrets is still shown: %v", out)
	}
	for _, e := range presentMap(out["required"].([]any)) {
		if e {
			t.Fatal("nothing can be present when nothing was checked")
		}
	}
}

func TestSecretsErrorsAreShortAndLeakNothing(t *testing.T) {
	f := newFakeInfisicalOps(t, map[string][]string{"/shared": {"BORDO_INTERNAL_TOKEN"}})
	f.loginOK = false
	setInfisicalEnv(t, f, opsClientSecret)
	code, out, body := opsDo(t, "GET", "/ops/secrets", nil)
	if code != 200 || out["checked"] != false || out["configured"] != true {
		t.Fatalf("%d %v", code, out)
	}
	msg := out["error"].(string)
	if !strings.Contains(msg, "rejected the runtime identity") || len(msg) > 200 {
		t.Errorf("error: %q", msg)
	}
	for _, leak := range []string{opsClientSecret, "invalid credentials for"} {
		if strings.Contains(body, leak) {
			t.Fatalf("the upstream's own text/credential leaked via %q: %s", leak, body)
		}
	}
	// unreachable Infisical
	f.srv.Close()
	_, out, _ = opsDo(t, "GET", "/ops/secrets", nil)
	if out["error"] != "could not reach Infisical" {
		t.Errorf("transport errors are generic: %v", out["error"])
	}
}

// The /ops endpoints are not tools: a model must never be able to restart the stack.
func TestOpsAreNotExposedAsTools(t *testing.T) {
	reg := tools.NewBordoToolRegistry(nil)
	for _, tl := range reg.List() {
		n := strings.ToLower(tl.Name)
		if strings.Contains(n, "supervisor") || strings.HasPrefix(n, "ops") || strings.Contains(n, "restart_service") {
			t.Errorf("tool %q looks like an ops endpoint", tl.Name)
		}
	}
}
