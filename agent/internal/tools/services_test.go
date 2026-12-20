package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hasangenc0/bordo/agent/internal/vault"
)

const (
	testDBURL    = "postgresql://owner:s3cr3t-pw@ep-x.neon.tech/neondb?sslmode=require"
	testTokenVal = "cf-token-value-abc123"
)

type fakeNeon struct {
	mu       sync.Mutex
	projects map[string]string // id -> name
	creates  int
	deletes  []string
}

func newFakeNeon(t *testing.T) (*fakeNeon, *neonClient) {
	f := &fakeNeon{projects: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer neon-key" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"authentication failed"}`))
			return
		}
		switch {
		case r.URL.Path == "/projects" && r.Method == http.MethodGet:
			var ps []map[string]any
			for id, n := range f.projects {
				ps = append(ps, map[string]any{"id": id, "name": n})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"projects": ps})
		case r.URL.Path == "/projects" && r.Method == http.MethodPost:
			var b struct {
				Project struct {
					Name string `json:"name"`
				} `json:"project"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &b)
			f.creates++
			id := "neon-proj-" + b.Project.Name
			f.projects[id] = b.Project.Name
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project":         map[string]any{"id": id, "name": b.Project.Name},
				"connection_uris": []any{map[string]any{"connection_uri": testDBURL}},
			})
		case strings.HasPrefix(r.URL.Path, "/projects/") && r.Method == http.MethodDelete:
			id := strings.TrimPrefix(r.URL.Path, "/projects/")
			if _, ok := f.projects[id]; !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"not found"}`))
				return
			}
			delete(f.projects, id)
			f.deletes = append(f.deletes, id)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	c := newNeonClient("neon-key")
	c.base = srv.URL
	return f, c
}

type fakeR2 struct {
	mu       sync.Mutex
	buckets  map[string]bool
	tokens   map[string]map[string]any
	notEmpty bool
}

func newFakeR2(t *testing.T) (*fakeR2, *cfClient) {
	f := &fakeR2{buckets: map[string]bool{}, tokens: map[string]map[string]any{}}
	ok := func(w http.ResponseWriter, result any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": result})
	}
	fail := func(w http.ResponseWriter, msg string) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"message": msg}}})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		p := r.URL.Path
		switch {
		case p == "/accounts":
			ok(w, []any{map[string]any{"id": "acc1"}})
		case p == "/accounts/acc1/r2/buckets" && r.Method == http.MethodPost:
			var b struct {
				Name string `json:"name"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &b)
			if f.buckets[b.Name] {
				fail(w, "The bucket you tried to create already exists")
				return
			}
			f.buckets[b.Name] = true
			ok(w, map[string]any{"name": b.Name})
		case strings.HasPrefix(p, "/accounts/acc1/r2/buckets/") && r.Method == http.MethodDelete:
			name := strings.TrimPrefix(p, "/accounts/acc1/r2/buckets/")
			if !f.buckets[name] {
				fail(w, "The specified bucket does not exist")
				return
			}
			if f.notEmpty {
				fail(w, "The bucket you tried to delete is not empty")
				return
			}
			delete(f.buckets, name)
			ok(w, nil)
		case p == "/accounts/acc1/tokens/permission_groups":
			ok(w, []any{
				map[string]any{"id": "pg-read", "name": "Workers R2 Storage Bucket Item Read"},
				map[string]any{"id": "pg-write", "name": r2WritePermission},
			})
		case p == "/accounts/acc1/tokens" && r.Method == http.MethodPost:
			var b map[string]any
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &b)
			f.tokens["tok-1"] = b
			ok(w, map[string]any{"id": "tok-1", "value": testTokenVal})
		case p == "/accounts/acc1/tokens/tok-1" && r.Method == http.MethodDelete:
			delete(f.tokens, "tok-1")
			ok(w, nil)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	c := newCFClient("tok")
	c.base = srv.URL
	return f, c
}

// fakeControlPlane knows one project and keeps the secrets written to it.
type fakeControlPlane struct {
	mu      sync.Mutex
	secrets map[string]map[string]string // project id -> key -> value
}

func newFakeCP(t *testing.T) (*fakeControlPlane, *CPClient) {
	f := &fakeControlPlane{secrets: map[string]map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		p := r.URL.Path
		switch {
		case p == "/v1/projects/shop" || p == "/v1/projects/p-shop":
			_, _ = w.Write([]byte(`{"id":"p-shop","name":"shop"}`))
		case p == "/v1/projects/blog" || p == "/v1/projects/p-blog":
			_, _ = w.Write([]byte(`{"id":"p-blog","name":"blog"}`))
		case strings.HasSuffix(p, "/secrets") && r.Method == http.MethodPost:
			pid := strings.TrimSuffix(strings.TrimPrefix(p, "/v1/projects/"), "/secrets")
			var b struct{ Key, Value string }
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &b)
			if f.secrets[pid] == nil {
				f.secrets[pid] = map[string]string{}
			}
			f.secrets[pid][b.Key] = b.Value
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"key":"` + b.Key + `"}`))
		case strings.Contains(p, "/secrets/") && r.Method == http.MethodDelete:
			rest := strings.TrimPrefix(p, "/v1/projects/")
			parts := strings.SplitN(rest, "/secrets/", 2)
			delete(f.secrets[parts[0]], parts[1])
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"project not found"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return f, NewCPClient(srv.URL, "t")
}

type svcEnv struct {
	s    *services
	neon *fakeNeon
	r2   *fakeR2
	cp   *fakeControlPlane
	home string
	logs *bytes.Buffer
}

func newSvcEnv(t *testing.T) *svcEnv {
	t.Helper()
	// Logs are captured so the test can prove no credential reaches them.
	logs := &bytes.Buffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	n, nc := newFakeNeon(t)
	r2, cf := newFakeR2(t)
	cp, cpc := newFakeCP(t)
	home := t.TempDir()
	return &svcEnv{s: newServices(cpc, cf, nc, home, "agent-secret"), neon: n, r2: r2, cp: cp, home: home, logs: logs}
}

func (e *svcEnv) call(t *testing.T, tool *Tool, p map[string]any) (string, error) {
	t.Helper()
	out, err := tool.Call(context.Background(), p)
	raw, _ := json.Marshal(out)
	return string(raw), err
}

func noSecrets(t *testing.T, what string, texts ...string) {
	t.Helper()
	for _, tx := range texts {
		for _, sec := range []string{"s3cr3t-pw", "postgresql://", testTokenVal, sha256Hex(testTokenVal)} {
			if strings.Contains(tx, sec) {
				t.Errorf("%s contains a credential (%q)", what, sec[:6])
			}
		}
	}
}

func sha256Hex(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func TestProvisionPostgresStoresCredentialsAndHidesThem(t *testing.T) {
	e := newSvcEnv(t)
	out, err := e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "postgres", "name": "orders-db"})
	if err != nil {
		t.Fatal(err)
	}
	noSecrets(t, "tool result", out)
	for _, want := range []string{`"status":"created"`, `"DATABASE_URL"`, `"svc-`} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %s: %s", want, out)
		}
	}
	if e.neon.creates != 1 || len(e.neon.projects) != 1 {
		t.Fatalf("neon projects = %v", e.neon.projects)
	}
	// The connection string is in the vault, under the service id, and nowhere readable.
	st, _ := e.s.load()
	cred, err := e.s.vlt.Get(vaultKey(st.Services[0].ID))
	if err != nil || cred.Headers["DATABASE_URL"] != testDBURL {
		t.Fatalf("vault entry: %v %v", cred, err)
	}
	raw, _ := os.ReadFile(filepath.Join(e.home, servicesFile))
	vraw, _ := os.ReadFile(filepath.Join(e.home, servicesVaultFile))
	noSecrets(t, "services.json", string(raw))
	noSecrets(t, "vault file (must be encrypted)", string(vraw))
	noSecrets(t, "logs", e.logs.String())
}

func TestProvisionIsIdempotentByName(t *testing.T) {
	e := newSvcEnv(t)
	tool := serviceProvisionTool(e.s)
	first, _ := e.call(t, tool, map[string]any{"kind": "postgres", "name": "orders-db"})
	second, err := e.call(t, tool, map[string]any{"kind": "postgres", "name": "orders-db"})
	if err != nil {
		t.Fatal(err)
	}
	if e.neon.creates != 1 {
		t.Errorf("a second provision created another database (%d creates)", e.neon.creates)
	}
	if !strings.Contains(second, `"status":"exists"`) {
		t.Errorf("second call should report exists: %s", second)
	}
	var a, b map[string]any
	_ = json.Unmarshal([]byte(first), &a)
	_ = json.Unmarshal([]byte(second), &b)
	if a["id"] != b["id"] {
		t.Error("same name must return the same service id")
	}
	// Same name, other kind, is a different service.
	if _, err := e.call(t, tool, map[string]any{"kind": "object_storage", "name": "orders-db"}); err != nil {
		t.Fatal(err)
	}
	st, _ := e.s.load()
	if len(st.Services) != 2 {
		t.Errorf("services = %d", len(st.Services))
	}
}

func TestProvisionObjectStorageMintsBucketScopedKeys(t *testing.T) {
	e := newSvcEnv(t)
	out, err := e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "object_storage", "name": "uploads"})
	if err != nil {
		t.Fatal(err)
	}
	noSecrets(t, "tool result", out)
	if !e.r2.buckets["bordo-uploads"] {
		t.Fatalf("buckets = %v", e.r2.buckets)
	}
	// The key is limited to this bucket's objects.
	body, _ := json.Marshal(e.r2.tokens["tok-1"])
	if !strings.Contains(string(body), "acc1_default_bordo-uploads") || !strings.Contains(string(body), "pg-write") {
		t.Errorf("token policy not scoped to the bucket: %s", body)
	}
	st, _ := e.s.load()
	cred, err := e.s.vlt.Get(vaultKey(st.Services[0].ID))
	if err != nil {
		t.Fatal(err)
	}
	h := cred.Headers
	if h["S3_ACCESS_KEY_ID"] != "tok-1" || h["S3_SECRET_ACCESS_KEY"] != sha256Hex(testTokenVal) ||
		h["S3_BUCKET"] != "bordo-uploads" || h["S3_ENDPOINT"] != "https://acc1.r2.cloudflarestorage.com" {
		t.Errorf("stored env = %v", h)
	}
	// Idempotent.
	if _, err := e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "object_storage", "name": "uploads"}); err != nil {
		t.Fatal(err)
	}
	if len(e.r2.tokens) != 1 {
		t.Error("a second provision minted another token")
	}
}

func TestProvisionRefusesAnExistingUnknownRemoteResource(t *testing.T) {
	e := newSvcEnv(t)
	e.neon.projects["theirs"] = "bordo-mine"
	if _, err := e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "postgres", "name": "mine"}); err == nil ||
		!strings.Contains(err.Error(), "no record") {
		t.Errorf("err = %v", err)
	}
	e.r2.buckets["bordo-mine"] = true
	if _, err := e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "object_storage", "name": "mine"}); err == nil ||
		!strings.Contains(err.Error(), "no record") {
		t.Errorf("err = %v", err)
	}
	if len(e.neon.deletes) != 0 || !e.r2.buckets["bordo-mine"] {
		t.Error("a resource Bordo did not create must never be deleted")
	}
}

func TestProvisionValidatesInput(t *testing.T) {
	e := newSvcEnv(t)
	for _, p := range []map[string]any{
		{"kind": "mysql", "name": "abc"},
		{"kind": "postgres", "name": "Bad Name"},
		{"kind": "postgres", "name": "a"},
	} {
		if _, err := e.call(t, serviceProvisionTool(e.s), p); err == nil {
			t.Errorf("%v should be rejected", p)
		}
	}
}

func TestMissingProviderKeysExplainHowToConnect(t *testing.T) {
	_, cpc := newFakeCP(t)
	s := newServices(cpc, newCFClient(""), newNeonClient(""), t.TempDir(), "agent-secret")
	_, err := serviceProvisionTool(s).Call(context.Background(), map[string]any{"kind": "postgres", "name": "abc"})
	if err == nil || !strings.Contains(err.Error(), "NEON_API_KEY") || !strings.Contains(err.Error(), "bordo secrets set") {
		t.Errorf("neon: %v", err)
	}
	_, err = serviceProvisionTool(s).Call(context.Background(), map[string]any{"kind": "object_storage", "name": "abc"})
	if err == nil || !strings.Contains(err.Error(), "CLOUDFLARE_API_TOKEN") || !strings.Contains(err.Error(), "R2") {
		t.Errorf("cloudflare: %v", err)
	}
	// Listing needs no provider.
	out, err := serviceListTool(s).Call(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if m := out.(map[string]any); len(m["services"].([]map[string]any)) != 0 {
		t.Error("expected an empty list")
	}
}

func TestProvisionWithoutVaultKeyCreatesNothing(t *testing.T) {
	e := newSvcEnv(t)
	e.s.vlt, e.s.verr = vault.Open(filepath.Join(e.home, "x"), "")
	if _, err := e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "postgres", "name": "abc"}); err == nil {
		t.Fatal("expected an error")
	}
	if e.neon.creates != 0 {
		t.Error("nothing may be created when the credentials cannot be stored")
	}
}

func TestBindCopiesEnvToProjectAndReturnsOnlyNames(t *testing.T) {
	e := newSvcEnv(t)
	if _, err := e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "postgres", "name": "orders-db"}); err != nil {
		t.Fatal(err)
	}
	out, err := e.call(t, serviceBindTool(e.s), map[string]any{"project": "shop", "service": "orders-db"})
	if err != nil {
		t.Fatal(err)
	}
	noSecrets(t, "bind result", out)
	if !strings.Contains(out, `"env_vars":["DATABASE_URL"]`) {
		t.Errorf("result = %s", out)
	}
	// The control plane (not the model) received the value, under the project's real id.
	if e.cp.secrets["p-shop"]["DATABASE_URL"] != testDBURL {
		t.Errorf("control plane secrets = %v", e.cp.secrets)
	}
	// The bind state is queryable and survives a reload.
	list, _ := e.call(t, serviceListTool(e.s), map[string]any{"project": "shop"})
	if !strings.Contains(list, `"p-shop"`) || !strings.Contains(list, "orders-db") {
		t.Errorf("list for project = %s", list)
	}
	other, _ := e.call(t, serviceListTool(e.s), map[string]any{"project": "blog"})
	if strings.Contains(other, "orders-db") {
		t.Errorf("blog has no binding: %s", other)
	}
	noSecrets(t, "list", list, other)
	// Binding again is harmless.
	if _, err := e.call(t, serviceBindTool(e.s), map[string]any{"project": "shop", "service": "orders-db"}); err != nil {
		t.Fatal(err)
	}
	st, _ := e.s.load()
	if len(st.Services[0].Bound) != 1 {
		t.Errorf("bound = %v", st.Services[0].Bound)
	}
}

func TestBindErrors(t *testing.T) {
	e := newSvcEnv(t)
	_, _ = e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "postgres", "name": "one"})
	_, _ = e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "postgres", "name": "two"})
	if _, err := e.call(t, serviceBindTool(e.s), map[string]any{"project": "nope", "service": "one"}); err == nil {
		t.Error("unknown project")
	}
	if _, err := e.call(t, serviceBindTool(e.s), map[string]any{"project": "shop", "service": "ghost"}); err == nil {
		t.Error("unknown service")
	}
	if _, err := e.call(t, serviceBindTool(e.s), map[string]any{"project": "shop", "service": "one"}); err != nil {
		t.Fatal(err)
	}
	// Two databases would fight over DATABASE_URL.
	if _, err := e.call(t, serviceBindTool(e.s), map[string]any{"project": "shop", "service": "two"}); err == nil ||
		!strings.Contains(err.Error(), "same variables") {
		t.Errorf("err = %v", err)
	}
}

func TestProvisionWithProjectBindsInOneStep(t *testing.T) {
	e := newSvcEnv(t)
	out, err := e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "object_storage", "name": "uploads", "project": "shop"})
	if err != nil {
		t.Fatal(err)
	}
	noSecrets(t, "result", out)
	if !strings.Contains(out, "S3_SECRET_ACCESS_KEY") || e.cp.secrets["p-shop"]["S3_BUCKET"] != "bordo-uploads" {
		t.Errorf("result = %s, cp = %v", out, e.cp.secrets)
	}
	// A bind failure does not lose the created service.
	out, err = e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "postgres", "name": "maindb", "project": "nope"})
	if err != nil || !strings.Contains(out, "bind_error") || !strings.Contains(out, `"status":"created"`) {
		t.Errorf("out = %s err = %v", out, err)
	}
}

func TestDestroyAsksFirstAndRemovesEverything(t *testing.T) {
	e := newSvcEnv(t)
	tool := serviceDestroyTool(e.s)
	if tool.ApprovalSummary == nil || !strings.Contains(tool.ApprovalSummary(map[string]any{"service": "orders-db"}), "orders-db") {
		t.Fatal("destroy must be approval-gated with a summary naming the service")
	}
	_, _ = e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "postgres", "name": "orders-db", "project": "shop"})
	_, _ = e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "object_storage", "name": "uploads", "project": "shop"})
	st, _ := e.s.load()
	dbID := st.Services[0].ID

	out, err := e.call(t, tool, map[string]any{"service": "orders-db"})
	if err != nil {
		t.Fatal(err)
	}
	noSecrets(t, "destroy result", out)
	if len(e.neon.projects) != 0 {
		t.Error("the Neon project must be deleted")
	}
	if _, err := e.s.vlt.Get(vaultKey(dbID)); err == nil {
		t.Error("the vault entry must be removed")
	}
	if _, ok := e.cp.secrets["p-shop"]["DATABASE_URL"]; ok {
		t.Error("the project's DATABASE_URL must be removed")
	}
	if e.cp.secrets["p-shop"]["S3_BUCKET"] == "" {
		t.Error("the other service's variables must stay")
	}
	st, _ = e.s.load()
	if len(st.Services) != 1 || st.Services[0].Name != "uploads" {
		t.Errorf("services = %+v", st.Services)
	}

	// Storage: bucket and its token go; a non-empty bucket is refused and nothing is forgotten.
	e.r2.notEmpty = true
	if _, err := e.call(t, tool, map[string]any{"service": "uploads"}); err == nil || !strings.Contains(err.Error(), "empty it first") {
		t.Errorf("err = %v", err)
	}
	if st, _ = e.s.load(); len(st.Services) != 1 {
		t.Error("a failed destroy must keep the record")
	}
	e.r2.notEmpty = false
	if _, err := e.call(t, tool, map[string]any{"service": "uploads"}); err != nil {
		t.Fatal(err)
	}
	if len(e.r2.buckets) != 0 || len(e.r2.tokens) != 0 {
		t.Errorf("buckets=%v tokens=%v", e.r2.buckets, e.r2.tokens)
	}
	if st, _ = e.s.load(); len(st.Services) != 0 {
		t.Error("record must be gone")
	}
}

func TestDestroyTreatsAnAlreadyDeletedRemoteAsDone(t *testing.T) {
	e := newSvcEnv(t)
	_, _ = e.call(t, serviceProvisionTool(e.s), map[string]any{"kind": "postgres", "name": "orders-db"})
	e.neon.projects = map[string]string{} // removed behind our back
	if _, err := e.call(t, serviceDestroyTool(e.s), map[string]any{"service": "orders-db"}); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.s.load(); len(st.Services) != 0 {
		t.Error("record must be gone")
	}
}

func TestToolDescriptionsTeachSafeUse(t *testing.T) {
	e := newSvcEnv(t)
	for _, tool := range []*Tool{serviceProvisionTool(e.s), serviceBindTool(e.s)} {
		for _, want := range []string{"DATABASE_URL", "environment", "SQLite", "Never print"} {
			if !strings.Contains(tool.Description, want) {
				t.Errorf("%s description lacks %q", tool.Name, want)
			}
		}
	}
}

func TestServiceToolsAreRegistered(t *testing.T) {
	t.Setenv("BORDO_HOME", t.TempDir())
	r := NewBordoToolRegistry(NewCPClient("http://127.0.0.1:1", ""))
	for _, n := range []string{"service_provision", "service_list", "service_bind", "service_destroy"} {
		if r.Get(n) == nil {
			t.Errorf("%s not registered", n)
		}
	}
	if r.Get("service_destroy").ApprovalSummary == nil {
		t.Error("service_destroy must be gated")
	}
}
