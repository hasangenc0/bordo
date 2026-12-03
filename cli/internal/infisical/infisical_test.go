package infisical

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type recorded struct {
	Method, Path, Query, Auth string
	Body                      map[string]any
}

// server records requests and answers with the handler's choice.
func server(t *testing.T, h func(r recorded, w http.ResponseWriter)) (*Client, *[]recorded) {
	t.Helper()
	var mu sync.Mutex
	var reqs []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		rec := recorded{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Auth: r.Header.Get("Authorization")}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &rec.Body)
		}
		mu.Lock()
		reqs = append(reqs, rec)
		mu.Unlock()
		h(rec, w)
	}))
	t.Cleanup(srv.Close)
	old := retryDelay
	retryDelay = time.Millisecond
	t.Cleanup(func() { retryDelay = old })
	return &Client{SiteURL: srv.URL, HTTP: srv.Client()}, &reqs
}

func reply(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body)
}

var scope = Scope{ProjectID: "proj-1", Environment: "prod", Path: "/shared"}

func TestLogin(t *testing.T) {
	c, reqs := server(t, func(r recorded, w http.ResponseWriter) { reply(w, 200, `{"accessToken":"tok-123","expiresIn":7200}`) })
	tok, err := c.Login(context.Background(), "cid", "csecret-value")
	if err != nil || tok != "tok-123" {
		t.Fatalf("%q %v", tok, err)
	}
	r := (*reqs)[0]
	if r.Method != "POST" || r.Path != "/api/v1/auth/universal-auth/login" || r.Body["clientId"] != "cid" || r.Body["clientSecret"] != "csecret-value" || r.Auth != "" {
		t.Fatalf("%+v", r)
	}
	if _, err := c.Login(context.Background(), "", "x"); err == nil {
		t.Fatal("empty client id accepted")
	}
}

func TestGetShapeAndNotFound(t *testing.T) {
	c, reqs := server(t, func(r recorded, w http.ResponseWriter) {
		if strings.HasSuffix(r.Path, "/MISSING") {
			reply(w, 404, `{"message":"Secret not found"}`)
			return
		}
		reply(w, 200, `{"secret":{"secretKey":"BORDO_INTERNAL_TOKEN","secretValue":"s3cr3t-value"}}`)
	})
	v, ok, err := c.Get(context.Background(), "tok", scope, "BORDO_INTERNAL_TOKEN")
	if err != nil || !ok || v != "s3cr3t-value" {
		t.Fatalf("%q %v %v", v, ok, err)
	}
	r := (*reqs)[0]
	if r.Method != "GET" || r.Path != "/api/v3/secrets/raw/BORDO_INTERNAL_TOKEN" || r.Auth != "Bearer tok" {
		t.Fatalf("%+v", r)
	}
	for _, want := range []string{"workspaceId=proj-1", "environment=prod", "secretPath=%2Fshared", "type=shared", "viewSecretValue=true", "expandSecretReferences=true"} {
		if !strings.Contains(r.Query, want) {
			t.Errorf("query %q lacks %q", r.Query, want)
		}
	}
	if v, ok, err := c.Get(context.Background(), "tok", scope, "MISSING"); err != nil || ok || v != "" {
		t.Fatalf("missing: %q %v %v", v, ok, err)
	}
	if _, _, err := c.Get(context.Background(), "tok", scope, "../x"); err == nil {
		t.Fatal("bad name accepted")
	}
	if _, _, err := c.Get(context.Background(), "tok", Scope{Environment: "prod"}, "A"); err == nil {
		t.Fatal("missing project accepted")
	}
}

func TestSetCreatesThenUpdates(t *testing.T) {
	exists := map[string]bool{"OLD": true}
	c, reqs := server(t, func(r recorded, w http.ResponseWriter) {
		name := r.Path[strings.LastIndex(r.Path, "/")+1:]
		switch r.Method {
		case "GET":
			if exists[name] {
				reply(w, 200, `{"secret":{"secretValue":"x"}}`)
			} else {
				reply(w, 404, `{"message":"not found"}`)
			}
		default:
			reply(w, 200, `{}`)
		}
	})
	created, err := c.Set(context.Background(), "tok", scope, "NEW", "val-1")
	if err != nil || !created {
		t.Fatalf("%v %v", created, err)
	}
	created, err = c.Set(context.Background(), "tok", scope, "OLD", "val-2")
	if err != nil || created {
		t.Fatalf("%v %v", created, err)
	}
	if len(*reqs) != 4 {
		t.Fatalf("%d requests", len(*reqs))
	}
	post, patch := (*reqs)[1], (*reqs)[3]
	if post.Method != "POST" || patch.Method != "PATCH" || post.Path != "/api/v3/secrets/raw/NEW" || patch.Path != "/api/v3/secrets/raw/OLD" {
		t.Fatalf("%+v %+v", post, patch)
	}
	want := map[string]any{"workspaceId": "proj-1", "environment": "prod", "secretPath": "/shared", "secretValue": "val-1", "type": "shared"}
	for k, v := range want {
		if post.Body[k] != v {
			t.Errorf("POST body %s = %v, want %v", k, post.Body[k], v)
		}
	}
	if patch.Body["secretValue"] != "val-2" {
		t.Errorf("%v", patch.Body)
	}
}

func TestNamesListsWithoutValues(t *testing.T) {
	c, reqs := server(t, func(r recorded, w http.ResponseWriter) {
		reply(w, 200, `{"secrets":[{"secretKey":"B"},{"secretKey":"A"}]}`)
	})
	names, err := c.Names(context.Background(), "tok", scope)
	if err != nil || len(names) != 2 || names[0] != "A" {
		t.Fatalf("%v %v", names, err)
	}
	r := (*reqs)[0]
	if r.Path != "/api/v3/secrets/raw" || !strings.Contains(r.Query, "viewSecretValue=false") {
		t.Fatalf("%+v", r)
	}
	c2, _ := server(t, func(r recorded, w http.ResponseWriter) { reply(w, 404, `{"message":"folder not found"}`) })
	if n, err := c2.Names(context.Background(), "tok", scope); err != nil || n != nil {
		t.Fatalf("missing folder: %v %v", n, err)
	}
}

func TestEnsureFolderCreatesEachSegment(t *testing.T) {
	c, reqs := server(t, func(r recorded, w http.ResponseWriter) { reply(w, 200, `{"folder":{}}`) })
	if err := c.EnsureFolder(context.Background(), "tok", "proj-1", "prod", "/a/b"); err != nil {
		t.Fatal(err)
	}
	if len(*reqs) != 2 {
		t.Fatalf("%d requests", len(*reqs))
	}
	a, b := (*reqs)[0], (*reqs)[1]
	if a.Method != "POST" || a.Path != "/api/v1/folders" || a.Body["name"] != "a" || a.Body["path"] != "/" || a.Body["workspaceId"] != "proj-1" || a.Body["environment"] != "prod" {
		t.Fatalf("%+v", a)
	}
	if b.Body["name"] != "b" || b.Body["path"] != "/a" {
		t.Fatalf("%+v", b)
	}
}

func TestEnsureFolderToleratesExistingWhateverTheStatus(t *testing.T) {
	for _, code := range []int{400, 409, 422} {
		c, _ := server(t, func(r recorded, w http.ResponseWriter) {
			if r.Method == "POST" {
				reply(w, code, `{"message":"already exists"}`)
				return
			}
			reply(w, 200, `{"folders":[{"name":"shared"}]}`)
		})
		if err := c.EnsureFolder(context.Background(), "tok", "p", "prod", "/shared"); err != nil {
			t.Errorf("status %d: %v", code, err)
		}
	}
	// A rejection that is not "exists" must surface: the folder is not there afterwards.
	c, _ := server(t, func(r recorded, w http.ResponseWriter) {
		if r.Method == "POST" {
			reply(w, 403, `{"message":"forbidden"}`)
			return
		}
		reply(w, 200, `{"folders":[]}`)
	})
	if err := c.EnsureFolder(context.Background(), "tok", "p", "prod", "/shared"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("%v", err)
	}
}

func TestRetriesOnlyRateLimitAndServerErrors(t *testing.T) {
	var n int
	c, _ := server(t, func(r recorded, w http.ResponseWriter) {
		n++
		if n < 3 {
			reply(w, 503, `{"message":"busy"}`)
			return
		}
		reply(w, 200, `{"accessToken":"t"}`)
	})
	if tok, err := c.Login(context.Background(), "id", "secret"); err != nil || tok != "t" || n != 3 {
		t.Fatalf("%q %v n=%d", tok, err, n)
	}
	n = 0
	c2, _ := server(t, func(r recorded, w http.ResponseWriter) { n++; reply(w, 401, `{"message":"bad credentials"}`) })
	if _, err := c2.Login(context.Background(), "id", "secret"); err == nil || n != 1 {
		t.Fatalf("a 401 must not be retried: n=%d err=%v", n, err)
	}
	n = 0
	c3, _ := server(t, func(r recorded, w http.ResponseWriter) { n++; reply(w, 500, `{}`) })
	if _, err := c3.Login(context.Background(), "id", "secret"); err == nil || n != maxAttempts {
		t.Fatalf("attempts bounded: n=%d err=%v", n, err)
	}
}

func TestErrorsNeverContainSecrets(t *testing.T) {
	const val, csecret = "VALUE-that-must-not-leak", "CLIENT-secret-that-must-not-leak"
	c, _ := server(t, func(r recorded, w http.ResponseWriter) {
		// A careless server that echoes what it was sent.
		reply(w, 400, `{"message":"invalid value `+val+` / secret `+csecret+` / bearer tok-abcdef","reqId":"1"}`)
	})
	_, err := c.Login(context.Background(), "id", csecret)
	if err == nil || strings.Contains(err.Error(), csecret) {
		t.Fatalf("login error leaks the client secret: %v", err)
	}
	_, err = c.Set(context.Background(), "tok-abcdef", scope, "X", val)
	if err == nil || strings.Contains(err.Error(), val) || strings.Contains(err.Error(), "tok-abcdef") {
		t.Fatalf("set error leaks: %v", err)
	}
	if _, _, err := c.Get(context.Background(), "tok-abcdef", scope, "X"); err == nil || strings.Contains(err.Error(), "tok-abcdef") {
		t.Fatalf("get error leaks the token: %v", err)
	}
}

func TestSiteURLRules(t *testing.T) {
	for _, bad := range []string{"http://infisical.example.com", "ftp://x", "https://x/path", "https://user:pw@x", "", "not a url", "https://x?y=1"} {
		c := &Client{SiteURL: bad}
		if bad == "" {
			c = &Client{} // empty means "not configured" at this layer
		}
		if _, err := c.Login(context.Background(), "id", "secret"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, ok := range []string{"https://eu.infisical.com", "https://infisical.example.com/", "http://localhost:8080", "http://127.0.0.1:9", "http://[::1]:9"} {
		if _, err := (&Client{SiteURL: ok}).base(); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	if c := New(""); c.SiteURL != DefaultSiteURL {
		t.Fatal(c.SiteURL)
	}
}
