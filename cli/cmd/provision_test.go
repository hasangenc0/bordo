package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hasangenc0/bordo/cli/internal/boot"
	"github.com/hasangenc0/bordo/cli/internal/hetzner"
)

const testToken = "hcloud-SECRET-token-123"

// miniHetzner is just enough of the API for the command flow.
type miniHetzner struct {
	mu         sync.Mutex
	servers    map[string]map[string]any
	creates    []map[string]any
	fwCreates  []map[string]any
	deletes    []string
	gets       int
	failCreate bool
	order      *[]string
}

func newMini(t *testing.T) (*miniHetzner, *hetzner.Client) {
	t.Helper()
	m := &miniHetzner{servers: map[string]map[string]any{}}
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	c := hetzner.New(testToken)
	c.BaseURL = srv.URL
	return m, c
}

func (m *miniHetzner) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		w.WriteHeader(401)
		w.Write([]byte(`{"error":{"code":"unauthorized","message":"bad token"}}`))
		return
	}
	enc := json.NewEncoder(w)
	switch {
	case r.URL.Path == "/servers" && r.Method == "GET":
		var list []any
		if s, ok := m.servers[r.URL.Query().Get("name")]; ok {
			list = append(list, s)
		}
		enc.Encode(map[string]any{"servers": list})
	case r.URL.Path == "/servers" && r.Method == "POST":
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if m.order != nil {
			*m.order = append(*m.order, "server")
		}
		if m.failCreate {
			w.WriteHeader(500)
			w.Write([]byte(`{"error":{"code":"server_error","message":"boom"}}`))
			return
		}
		m.creates = append(m.creates, body)
		s := map[string]any{"id": 42, "name": body["name"], "status": "initializing", "labels": body["labels"],
			"public_net": map[string]any{"ipv4": map[string]any{"ip": "203.0.113.9"}}}
		m.servers[body["name"].(string)] = s
		w.WriteHeader(201)
		enc.Encode(map[string]any{"server": s})
	case strings.HasPrefix(r.URL.Path, "/servers/") && r.Method == "GET":
		m.gets++
		for _, s := range m.servers {
			if m.gets > 1 {
				s["status"] = "running"
			}
			enc.Encode(map[string]any{"server": s})
			return
		}
		w.WriteHeader(404)
		w.Write([]byte(`{"error":{"code":"not_found","message":"x"}}`))
	case strings.HasPrefix(r.URL.Path, "/servers/") && r.Method == "DELETE":
		m.deletes = append(m.deletes, r.URL.Path)
		for k := range m.servers {
			delete(m.servers, k)
		}
		enc.Encode(map[string]any{})
	case r.URL.Path == "/firewalls" && r.Method == "GET":
		if len(m.fwCreates) > 0 && r.URL.Query().Get("name") == m.fwCreates[0]["name"] {
			enc.Encode(map[string]any{"firewalls": []any{map[string]any{"id": 7, "name": m.fwCreates[0]["name"], "labels": m.fwCreates[0]["labels"]}}})
			return
		}
		enc.Encode(map[string]any{"firewalls": []any{}})
	case r.URL.Path == "/firewalls" && r.Method == "POST":
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		m.fwCreates = append(m.fwCreates, body)
		w.WriteHeader(201)
		enc.Encode(map[string]any{"firewall": map[string]any{"id": 7, "name": body["name"], "labels": body["labels"]}})
	case strings.Contains(r.URL.Path, "/actions/set_rules"):
		enc.Encode(map[string]any{})
	case strings.HasPrefix(r.URL.Path, "/firewalls/") && r.Method == "DELETE":
		m.deletes = append(m.deletes, r.URL.Path)
		enc.Encode(map[string]any{})
	default:
		w.WriteHeader(404)
		w.Write([]byte(`{"error":{"code":"not_found","message":"route"}}`))
	}
}

func baseFlags() *provisionFlags {
	return &provisionFlags{name: "bordo", location: "fsn1", serverType: "cx23", image: "ubuntu-24.04", timeout: 10 * time.Second}
}

func TestProvisionCreatesServerAndPrintsPairing(t *testing.T) {
	m, c := newMini(t)
	var out bytes.Buffer
	err := runProvisionHetzner(context.Background(), provisionEnv{client: c, out: &out, pollEvery: time.Millisecond, getenv: func(string) string { return "" }}, baseFlags())
	if err != nil {
		t.Fatal(err)
	}
	if len(m.creates) != 1 || len(m.fwCreates) != 1 {
		t.Fatalf("creates: %d servers %d firewalls", len(m.creates), len(m.fwCreates))
	}
	if rules := m.fwCreates[0]["rules"].([]any); len(rules) != 0 {
		t.Fatalf("default firewall has rules: %v", rules)
	}

	// The printed code's hash is what the server was given; the code itself is not in boot data.
	re := regexp.MustCompile(`(?m)^  ([A-Z2-9]{4}(?:-[A-Z2-9]{4}){3})$`)
	mt := re.FindStringSubmatch(out.String())
	if mt == nil {
		t.Fatalf("no pairing code in output:\n%s", out.String())
	}
	code := strings.ReplaceAll(mt[1], "-", "")
	sum := sha256.Sum256([]byte(code))
	userData := m.creates[0]["user_data"].(string)
	bj := bootJSONOf(t, userData)
	if !strings.Contains(bj, hex.EncodeToString(sum[:])) {
		t.Fatal("server was not given the hash of the printed code")
	}
	if strings.Contains(userData, code) || strings.Contains(bj, code) {
		t.Fatal("the pairing code itself is in the server's boot data")
	}
	if strings.Contains(out.String(), testToken) {
		t.Fatal("API token printed")
	}
	if strings.Contains(userData, testToken) {
		t.Fatal("API token sent to the server")
	}
}

func TestProvisionIsIdempotentByName(t *testing.T) {
	m, c := newMini(t)
	env := provisionEnv{client: c, out: &bytes.Buffer{}, pollEvery: time.Millisecond, getenv: func(string) string { return "" }}
	if err := runProvisionHetzner(context.Background(), env, baseFlags()); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	env.out = &out
	if err := runProvisionHetzner(context.Background(), env, baseFlags()); err != nil {
		t.Fatal(err)
	}
	if len(m.creates) != 1 {
		t.Fatalf("second run created another server (%d)", len(m.creates))
	}
	if !strings.Contains(out.String(), "already exists") || regexp.MustCompile(`(?m)^  [A-Z2-9]{4}(-[A-Z2-9]{4}){3}$`).MatchString(out.String()) {
		t.Fatalf("second run output:\n%s", out.String())
	}
}

func TestProvisionAllowSSHFlag(t *testing.T) {
	m, c := newMini(t)
	f := baseFlags()
	f.allowSSH = true
	if err := runProvisionHetzner(context.Background(), provisionEnv{client: c, out: &bytes.Buffer{}, pollEvery: time.Millisecond, getenv: func(string) string { return "" }}, f); err != nil {
		t.Fatal(err)
	}
	rules := m.fwCreates[0]["rules"].([]any)
	if len(rules) != 1 || rules[0].(map[string]any)["port"] != "22" {
		t.Fatalf("rules: %v", rules)
	}
}

func TestProvisionWaitsForPublicURLHealth(t *testing.T) {
	_, c := newMini(t)
	var hits int
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path != "/healthz" {
			t.Errorf("polled %s", r.URL.Path)
		}
		if hits < 3 {
			w.WriteHeader(502)
			return
		}
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer agent.Close()
	f := baseFlags()
	f.publicURL = agent.URL
	var out bytes.Buffer
	if err := runProvisionHetzner(context.Background(), provisionEnv{client: c, out: &out, http: agent.Client(), pollEvery: time.Millisecond, getenv: func(string) string { return "" }}, f); err != nil {
		t.Fatal(err)
	}
	if hits < 3 || !strings.Contains(out.String(), "Healthy") {
		t.Fatalf("hits=%d out=%s", hits, out.String())
	}
	if !strings.Contains(out.String(), "bordo://pair?") {
		t.Fatalf("no deep link:\n%s", out.String())
	}
}

func TestProvisionHealthTimeout(t *testing.T) {
	_, c := newMini(t)
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer agent.Close()
	f := baseFlags()
	f.publicURL = agent.URL
	f.timeout = 200 * time.Millisecond
	err := runProvisionHetzner(context.Background(), provisionEnv{client: c, out: &bytes.Buffer{}, http: agent.Client(), pollEvery: 10 * time.Millisecond, getenv: func(string) string { return "" }}, f)
	if err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("err = %v", err)
	}
}

func TestProvisionLLMKeyFlagNeedsEnv(t *testing.T) {
	_, c := newMini(t)
	f := baseFlags()
	f.llmKeyFromEnv = true
	err := runProvisionHetzner(context.Background(), provisionEnv{client: c, out: &bytes.Buffer{}, getenv: func(string) string { return "" }}, f)
	if err == nil || !strings.Contains(err.Error(), "DEEPSEEK_API_KEY") {
		t.Fatalf("err = %v", err)
	}
}

func TestProvisionAnthropicKeyFromEnv(t *testing.T) {
	m, c := newMini(t)
	f := baseFlags()
	f.llmKeyFromEnv, f.llmProvider, f.cliVersion = true, "anthropic", "v0.4.1"
	getenv := func(k string) string {
		if k == "ANTHROPIC_API_KEY" {
			return "sk-ant-SECRET-0123456789"
		}
		return ""
	}
	if err := runProvisionHetzner(context.Background(), provisionEnv{client: c, out: &bytes.Buffer{}, pollEvery: time.Millisecond, getenv: getenv}, f); err != nil {
		t.Fatal(err)
	}
	bj := bootJSONOf(t, m.creates[0]["user_data"].(string))
	for _, want := range []string{`"llm_provider":"anthropic"`, `"llm_key":"sk-ant-SECRET-0123456789"`, `"cli_version":"v0.4.1"`} {
		if !strings.Contains(bj, want) {
			t.Errorf("boot.json lacks %s: %s", want, bj)
		}
	}
	f.llmProvider = "gpt"
	if err := runProvisionHetzner(context.Background(), provisionEnv{client: c, out: &bytes.Buffer{}, getenv: getenv}, f); err == nil || !strings.Contains(err.Error(), "--llm-provider") {
		t.Fatalf("bad provider: %v", err)
	}
}

func TestProvisionUserDataIsTheContract(t *testing.T) {
	m, c := newMini(t)
	if err := runProvisionHetzner(context.Background(), provisionEnv{client: c, out: &bytes.Buffer{}, pollEvery: time.Millisecond, getenv: func(string) string { return "" }}, baseFlags()); err != nil {
		t.Fatal(err)
	}
	ud := m.creates[0]["user_data"].(string)
	if !strings.HasPrefix(ud, "#cloud-config\nwrite_files:\n  - path: /etc/bordo/boot.json\n") || !strings.HasSuffix(ud, "runcmd:\n  - [ /usr/local/sbin/bordo-first-boot ]\n") || len(ud) >= boot.MaxUserData {
		t.Fatalf("user data does not follow the contract:\n%s", ud)
	}
	if strings.Contains(bootJSONOf(t, ud), "hostname") {
		t.Error("a hostname was invented")
	}
}

// bootJSONOf decodes the boot.json out of user data.
func bootJSONOf(t *testing.T, ud string) string {
	t.Helper()
	m := regexp.MustCompile(`(?s)path: /etc/bordo/boot\.json\n.*?content: ([A-Za-z0-9+/=]+)\n`).FindStringSubmatch(ud)
	if m == nil {
		t.Fatalf("no boot.json in user data:\n%s", ud)
	}
	b, err := base64.StdEncoding.DecodeString(m[1])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDryRunTouchesNothing(t *testing.T) {
	var out bytes.Buffer
	if err := runProvisionDryRun(&out, baseFlags()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "/etc/bordo/boot.json") || !strings.Contains(out.String(), "get.docker.com") {
		t.Fatalf("output: %s", out.String())
	}
}

func TestDestroyNeedsTypedName(t *testing.T) {
	m, c := newMini(t)
	env := provisionEnv{client: c, out: &bytes.Buffer{}, pollEvery: time.Millisecond, getenv: func(string) string { return "" }}
	if err := runProvisionHetzner(context.Background(), env, baseFlags()); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	env.out, env.in = &out, strings.NewReader("nope\n")
	if err := runDestroyHetzner(context.Background(), env, &provisionFlags{name: "bordo"}); err == nil {
		t.Fatal("wrong confirmation accepted")
	}
	if len(m.deletes) != 0 {
		t.Fatal("deleted without confirmation")
	}
	env.in = strings.NewReader("bordo\n")
	if err := runDestroyHetzner(context.Background(), env, &provisionFlags{name: "bordo"}); err != nil {
		t.Fatal(err)
	}
	if len(m.deletes) != 2 {
		t.Fatalf("deletes: %v", m.deletes)
	}
}

func TestDestroyRefusesUnlabeledServer(t *testing.T) {
	m, c := newMini(t)
	m.servers["prod"] = map[string]any{"id": 1, "name": "prod", "labels": map[string]any{}}
	err := runDestroyHetzner(context.Background(), provisionEnv{client: c, out: &bytes.Buffer{}, pollEvery: time.Millisecond}, &provisionFlags{name: "prod", yes: true})
	if err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("err = %v", err)
	}
	if len(m.deletes) != 0 {
		t.Fatal("deleted an unlabeled server")
	}
}

func TestHetznerTokenFromEnvAndNoPromptWithoutTTY(t *testing.T) {
	got, err := hetznerToken(func(k string) string {
		if k == "HCLOUD_TOKEN" {
			return "  abc \n"
		}
		return ""
	})
	if err != nil || got != "abc" {
		t.Fatalf("got %q %v", got, err)
	}
	old := isInteractive
	isInteractive = func() bool { return false }
	defer func() { isInteractive = old }()
	if _, err := hetznerToken(func(string) string { return "" }); err == nil || !strings.Contains(err.Error(), "HCLOUD_TOKEN") {
		t.Fatalf("err = %v", err)
	}
}

func TestHetznerTokenHiddenPrompt(t *testing.T) {
	oldI, oldP := isInteractive, promptHidden
	isInteractive = func() bool { return true }
	var shown string
	promptHidden = func(w io.Writer, label string) (string, error) { shown = label; return "typed-token\n", nil }
	defer func() { isInteractive, promptHidden = oldI, oldP }()
	got, err := hetznerToken(func(string) string { return "" })
	if err != nil || got != "typed-token" || strings.Contains(shown, "typed-token") {
		t.Fatalf("got %q err %v shown %q", got, err, shown)
	}
}

func TestNewPairingCode(t *testing.T) {
	code, hash, err := newPairingCode()
	if err != nil || len(code) != 16 || strings.Trim(code, "ABCDEFGHJKMNPQRSTUVWXYZ23456789") != "" {
		t.Fatalf("%q %v", code, err)
	}
	sum := sha256.Sum256([]byte(code))
	if hash != hex.EncodeToString(sum[:]) {
		t.Fatal("hash does not match code")
	}
}
