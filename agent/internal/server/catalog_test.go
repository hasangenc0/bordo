package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// useCatalog points the catalog at test servers for one test.
func useCatalog(t *testing.T, entries ...catalogEntry) {
	t.Helper()
	testCatalog = entries
	t.Cleanup(func() { testCatalog = nil })
}

// newOpenMCP is a fake MCP server that needs no credentials.
func newOpenMCP(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		if len(m.ID) == 0 {
			rw.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch m.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "open", "version": "1"}}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{{"name": "search", "description": "s", "inputSchema": map[string]any{"type": "object"}, "annotations": map[string]any{"readOnlyHint": true}}}}
		default:
			result = map[string]any{}
		}
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
	}))
	t.Cleanup(srv.Close)
	return srv
}

var bearer = &catalogToken{Header: "Authorization", Prefix: "Bearer ", Label: "Token", Placeholder: "tok…", CreateURL: "https://example.com/tokens", Help: "Create one."}

func TestEmbeddedCatalogIsValidAndUsable(t *testing.T) {
	entries, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) < 20 {
		t.Fatalf("only %d entries", len(entries))
	}
	prod := &integrations{} // production rules: https only, no loopback
	for _, e := range entries {
		if err := prod.checkServerURL(e.URL); err != nil {
			t.Errorf("%s: the manual add would refuse this url: %v", e.ID, err)
		}
		if e.Auth == "token" {
			if err := validateHeaders(map[string]string{e.Token.Header: e.Token.Prefix + "x"}); err != nil {
				t.Errorf("%s: token header is not allowed: %v", e.ID, err)
			}
			if u, _ := url.Parse(e.Token.CreateURL); u.Scheme != "https" {
				t.Errorf("%s: create_url is not https", e.ID)
			}
		}
	}
	// Every authentication style is represented, so the app's three flows all have something to show.
	seen := map[string]int{}
	for _, e := range entries {
		seen[e.Auth]++
	}
	for _, a := range []string{"oauth", "none", "github"} {
		if seen[a] == 0 {
			t.Errorf("no %s entry", a)
		}
	}
}

func TestValidateCatalogRejectsBadEntries(t *testing.T) {
	good := catalogEntry{ID: "ok", Name: "OK", Description: "d", Category: "c", Auth: "oauth", URL: "https://a.example/mcp"}
	cases := map[string]func(e *catalogEntry){
		"bad id":                       func(e *catalogEntry) { e.ID = "Bad Id" },
		"reserved id oauth":            func(e *catalogEntry) { e.ID = "oauth" },
		"reserved id catalog":          func(e *catalogEntry) { e.ID = "catalog" },
		"unknown auth":                 func(e *catalogEntry) { e.Auth = "password" },
		"no name":                      func(e *catalogEntry) { e.Name = " " },
		"no category":                  func(e *catalogEntry) { e.Category = "" },
		"token entry without settings": func(e *catalogEntry) { e.Auth = "token" },
		"token settings on oauth":      func(e *catalogEntry) { e.Token = bearer },
		"token with http create_url": func(e *catalogEntry) {
			e.Auth = "token"
			c := *bearer
			c.CreateURL = "http://example.com/t"
			e.Token = &c
		},
		"token with reserved header": func(e *catalogEntry) {
			e.Auth = "token"
			c := *bearer
			c.Header = "Host"
			e.Token = &c
		},
	}
	if err := validateCatalog([]catalogEntry{good}); err != nil {
		t.Fatalf("the baseline entry must be valid: %v", err)
	}
	for name, mutate := range cases {
		e := good
		mutate(&e)
		if err := validateCatalog([]catalogEntry{e}); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	dup := good
	dup.URL = "https://b.example/mcp"
	if validateCatalog([]catalogEntry{good, dup}) == nil {
		t.Error("duplicate id accepted")
	}
	dupURL := good
	dupURL.ID = "other"
	dupURL.URL = "https://A.example/mcp/"
	if validateCatalog([]catalogEntry{good, dupURL}) == nil {
		t.Error("duplicate url (differing only in case or a trailing slash) accepted")
	}
	// A plain-http url fails the manual add's rules even though the structure is fine.
	httpEntry := good
	httpEntry.URL = "http://a.example/mcp"
	if (&integrations{}).checkServerURL(httpEntry.URL) == nil {
		t.Error("http url accepted by the production url check")
	}
}

func TestCatalogListIsSortedAndTracksInstalledServers(t *testing.T) {
	e := newEnv(t)
	token := newWorld(t)
	open := newOpenMCP(t)
	useCatalog(t,
		catalogEntry{ID: "t-oauth", Name: "Zeta", Description: "d", Category: "B cat", Auth: "oauth", URL: e.serverURL()},
		catalogEntry{ID: "t-none", Name: "alpha", Description: "d", Category: "B cat", Auth: "none", URL: open.URL},
		catalogEntry{ID: "t-token", Name: "Mid", Description: "d", Category: "A cat", Auth: "token", URL: token.srv.URL + "/mcp", Token: bearer},
	)
	code, out := e.do("GET", "/integrations/catalog", nil)
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	names := func(out map[string]any) []string {
		var n []string
		for _, x := range out["entries"].([]any) {
			n = append(n, x.(map[string]any)["name"].(string))
		}
		return n
	}
	if got := strings.Join(names(out), ","); got != "Mid,alpha,Zeta" {
		t.Fatalf("order %s (want category, then name, case-insensitive)", got)
	}
	for _, x := range out["entries"].([]any) {
		m := x.(map[string]any)
		if m["installed"] != false || m["state"] != nil {
			t.Fatalf("nothing is installed yet: %v", m)
		}
	}
	tokenEntry := out["entries"].([]any)[0].(map[string]any)
	if tokenEntry["token"].(map[string]any)["create_url"] != "https://example.com/tokens" || tokenEntry["auth"] != "token" {
		t.Fatalf("token settings must reach the app: %v", tokenEntry)
	}

	if code, _ := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "t-oauth"}); code != 201 {
		t.Fatalf("add %d", code)
	}
	_, out = e.do("GET", "/integrations/catalog", nil)
	for _, x := range out["entries"].([]any) {
		m := x.(map[string]any)
		switch m["id"] {
		case "t-oauth":
			if m["installed"] != true || m["state"] != "needs_auth" {
				t.Errorf("added entry: %v", m)
			}
		default:
			if m["installed"] != false {
				t.Errorf("%v wrongly installed", m["id"])
			}
		}
	}
}

func TestCatalogEntryAddedByHandShowsAsInstalledByURL(t *testing.T) {
	e := newEnv(t)
	useCatalog(t, catalogEntry{ID: "t-oauth", Name: "N", Description: "d", Category: "c", Auth: "oauth", URL: e.serverURL()})
	if code, out := e.do("POST", "/integrations/mcp", map[string]any{"name": "mine", "url": e.serverURL(), "oauth": map[string]any{}}); code != 201 {
		t.Fatalf("%d %v", code, out)
	}
	_, out := e.do("GET", "/integrations/catalog", nil)
	m := out["entries"].([]any)[0].(map[string]any)
	if m["installed"] != true || m["state"] != "needs_auth" {
		t.Fatalf("a server with the same url counts as installed: %v", m)
	}
}

func TestAddOAuthEntryThenSignIn(t *testing.T) {
	e := newEnv(t)
	useCatalog(t, catalogEntry{ID: "t-oauth", Name: "N", Description: "d", Category: "c", Auth: "oauth", URL: e.serverURL()})
	code, out := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "t-oauth"})
	if code != 201 || out["name"] != "t-oauth" || out["state"] != "needs_auth" || out["auth"] != "oauth" || out["source"] != "app" || out["auto_approve"] != false {
		t.Fatalf("%d %v", code, out)
	}
	// The existing sign-in endpoints finish the job.
	code, out = e.do("POST", "/integrations/mcp/t-oauth/oauth/start", map[string]any{"redirect_uri": "bordo://oauth/callback"})
	if code != 200 {
		t.Fatalf("start %d %v", code, out)
	}
	au, _ := url.Parse(out["authorization_url"].(string))
	e.w.mu.Lock()
	e.w.challenges = append(e.w.challenges, au.Query().Get("code_challenge"))
	e.w.mu.Unlock()
	code, out = e.do("POST", "/integrations/mcp/oauth/complete", map[string]any{"state": out["state"], "code": "good-code"})
	if code != 200 || out["state"] != "connected" {
		t.Fatalf("complete %d %v", code, out)
	}
}

func TestAddNoAuthEntryConnects(t *testing.T) {
	e := newEnv(t)
	open := newOpenMCP(t)
	useCatalog(t, catalogEntry{ID: "t-none", Name: "N", Description: "d", Category: "c", Auth: "none", URL: open.URL})
	code, out := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "t-none"})
	if code != 201 || out["state"] != "connected" || out["tools"] != float64(1) || out["auth"] != "none" {
		t.Fatalf("%d %v", code, out)
	}
}

func TestAddTokenEntrySendsTheBearerAndNeverLeaksIt(t *testing.T) {
	e := newEnv(t)
	useCatalog(t, catalogEntry{ID: "t-token", Name: "N", Description: "d", Category: "c", Auth: "token", URL: e.serverURL(), Token: bearer})
	// The fake server only accepts "static-token". A pasted token often carries a trailing newline.
	code, out := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "t-token", "token": "static-token\n"})
	if code != 201 || out["state"] != "connected" || out["auth"] != "header" || out["tools"] != float64(1) || out["auto_approve"] != false {
		t.Fatalf("%d %v", code, out)
	}
	e.assertNoSecrets("static-token")
	cred, err := e.vault().Get("t-token")
	if err != nil || cred.Headers["Authorization"] != "Bearer static-token" {
		t.Fatalf("the vault must hold the full header: %v %v", cred, err)
	}
	cfg, _ := os.ReadFile(filepath.Join(e.home, "mcp-app.json"))
	if strings.Contains(string(cfg), "static-token") || strings.Contains(string(cfg), "Bearer") {
		t.Fatalf("the config file must not hold the token: %s", cfg)
	}
	// It survives a restart without being re-sent.
	e2 := newEnvAt(t, e.w, e.home, nil)
	if s := e2.state("t-token"); s == nil || s["state"] != "connected" {
		t.Fatalf("after restart: %v", s)
	}
}

func TestCatalogAddValidation(t *testing.T) {
	e := newEnv(t)
	open := newOpenMCP(t)
	useCatalog(t,
		catalogEntry{ID: "t-oauth", Name: "N", Description: "d", Category: "c", Auth: "oauth", URL: e.serverURL()},
		catalogEntry{ID: "t-none", Name: "N2", Description: "d", Category: "c", Auth: "none", URL: open.URL},
		catalogEntry{ID: "t-token", Name: "N3", Description: "d", Category: "c", Auth: "token", URL: newWorld(t).srv.URL + "/mcp", Token: bearer},
	)
	bad := map[string]any{
		"unknown id":                map[string]any{"id": "nope"},
		"no id":                     map[string]any{},
		"token entry without token": map[string]any{"id": "t-token"},
		"blank token":               map[string]any{"id": "t-token", "token": "   "},
		"token with a space":        map[string]any{"id": "t-token", "token": "abc def"},
		"token with a newline":      map[string]any{"id": "t-token", "token": "abc\ndef"},
		"token with a control char": map[string]any{"id": "t-token", "token": "abc\x01def"},
		"token too long":            map[string]any{"id": "t-token", "token": strings.Repeat("a", 5000)},
		"token for an oauth entry":  map[string]any{"id": "t-oauth", "token": "secret-value-1"},
		"token for a public entry":  map[string]any{"id": "t-none", "token": "secret-value-2"},
	}
	for name, body := range bad {
		code, out := e.do("POST", "/integrations/mcp/catalog", body)
		if code != 400 {
			t.Errorf("%s: got %d %v", name, code, out)
		}
	}
	if code, _ := e.do("POST", "/integrations/mcp/catalog", "not json"); code != 400 {
		t.Errorf("bad body: %d", code)
	}
	// Nothing was stored by the rejected requests, and no pasted value came back in an error.
	if code, out := e.do("GET", "/integrations/mcp", nil); code != 200 || len(out["servers"].([]any)) != 0 {
		t.Fatalf("rejected requests left servers behind: %v", out)
	}
	e.assertNoSecrets("secret-value-1", "secret-value-2", "abc def", strings.Repeat("a", 5000))
}

func TestCatalogDuplicatesAndNameSpace(t *testing.T) {
	e := newEnv(t)
	open := newOpenMCP(t)
	useCatalog(t, catalogEntry{ID: "t-none", Name: "N", Description: "d", Category: "c", Auth: "none", URL: open.URL})
	if code, _ := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "t-none"}); code != 201 {
		t.Fatalf("first add %d", code)
	}
	code, out := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "t-none"})
	if code != 409 || !strings.Contains(out["error"].(string), "already exists") {
		t.Fatalf("duplicate: %d %v", code, out)
	}
	// A server added by hand under the entry's name blocks it the same way.
	useCatalog(t, catalogEntry{ID: "mine", Name: "N", Description: "d", Category: "c", Auth: "none", URL: open.URL})
	if code, _ := e.do("POST", "/integrations/mcp", map[string]any{"name": "mine", "url": open.URL}); code != 201 {
		t.Fatalf("manual add %d", code)
	}
	if code, _ := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "mine"}); code != 409 {
		t.Fatalf("name taken by hand: %d", code)
	}
	// "catalog" would shadow the route, so the manual add may not use it.
	if code, _ := e.do("POST", "/integrations/mcp", map[string]any{"name": "catalog", "url": open.URL}); code != 400 {
		t.Fatalf("reserved name: %d", code)
	}
}

func TestCatalogTokenEntriesNeedCredentialStorage(t *testing.T) {
	t.Setenv("BORDO_TOKEN", "")
	home := t.TempDir()
	w := newWorld(t)
	e := newEnvAt(t, w, home, nil)
	open := newOpenMCP(t)
	useCatalog(t,
		catalogEntry{ID: "t-token", Name: "N", Description: "d", Category: "c", Auth: "token", URL: e.serverURL(), Token: bearer},
		catalogEntry{ID: "t-none", Name: "N2", Description: "d", Category: "c", Auth: "none", URL: open.URL},
	)
	code, out := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "t-token", "token": "static-token"})
	if code != 503 {
		t.Fatalf("a token cannot be stored without BORDO_TOKEN: %d %v", code, out)
	}
	e.assertNoSecrets("static-token")
	if code, _ := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "t-none"}); code != 201 {
		t.Fatalf("public servers still work: %d", code)
	}
}

func TestCatalogRoutesSitOnTheSameRouterAsTheRest(t *testing.T) {
	e := newEnv(t)
	routes := map[string]bool{}
	_ = chi.Walk(e.h.(chi.Router), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes[method+" "+route] = true
		return nil
	})
	for _, want := range []string{"GET /integrations/catalog", "POST /integrations/mcp/catalog", "GET /integrations/mcp", "POST /integrations/mcp"} {
		if !routes[want] {
			t.Errorf("route %q is not registered", want)
		}
	}
	// They are registered by integrations.routes(), which Run mounts on the router that carries the agent
	// token check, so they are authenticated like every other agent route.
}
