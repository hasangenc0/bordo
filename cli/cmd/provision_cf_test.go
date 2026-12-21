package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	fakeConnector = "connector-token-SECRET-0123456789abcdefghij"
	fakeCFAPI     = "cf-api-SECRET-token-123"
)

type fakeTunnels struct {
	order    *[]string
	ensured  []TunnelSpec
	deleted  []TunnelResult
	ensureEr error
	deleteEr error
}

func (f *fakeTunnels) EnsureTunnel(_ context.Context, s TunnelSpec) (TunnelResult, error) {
	if f.order != nil {
		*f.order = append(*f.order, "tunnel")
	}
	f.ensured = append(f.ensured, s)
	if f.ensureEr != nil {
		return TunnelResult{}, f.ensureEr
	}
	return TunnelResult{AccountID: "acc123", TunnelID: "tun-uuid-1", ConnectorToken: fakeConnector, Hostname: s.Hostname, ZoneID: "zone9"}, nil
}

func (f *fakeTunnels) DeleteTunnel(_ context.Context, r TunnelResult) error {
	f.deleted = append(f.deleted, r)
	return f.deleteEr
}

func cfFlags() *provisionFlags {
	f := baseFlags()
	f.cloudflareHostname = "agent.example.com"
	return f
}

func healthyServer(t *testing.T) *http.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	t.Cleanup(srv.Close)
	// Route any host to the test server.
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r2 := r.Clone(r.Context())
		r2.URL.Scheme, r2.URL.Host = "http", strings.TrimPrefix(srv.URL, "http://")
		return http.DefaultTransport.RoundTrip(r2)
	})}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTunnelCreatedBeforeServerAndWiredIn(t *testing.T) {
	m, c := newMini(t)
	var order []string
	m.order = &order
	tp := &fakeTunnels{order: &order}
	var out bytes.Buffer
	err := runProvisionHetzner(context.Background(), provisionEnv{client: c, out: &out, http: healthyServer(t), pollEvery: time.Millisecond,
		getenv: func(string) string { return "" }, tunnel: tp, cfSecret: fakeCFAPI}, cfFlags())
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || order[0] != "tunnel" || order[1] != "server" {
		t.Fatalf("order = %v", order)
	}
	if tp.ensured[0].Service != "http://bordo-agent:7402" || tp.ensured[0].Hostname != "agent.example.com" {
		t.Fatalf("spec = %+v", tp.ensured[0])
	}
	ud := m.creates[0]["user_data"].(string)
	bj := bootJSONOf(t, ud)
	if !strings.Contains(bj, `"hostname":"agent.example.com"`) || !strings.Contains(bj, `"tunnel_token":"`+fakeConnector+`"`) {
		t.Fatalf("tunnel not wired into boot.json: %s", bj)
	}
	if strings.Contains(ud, fakeConnector) {
		t.Fatal("connector token in the clear in user data (it must only be inside the base64 boot.json)")
	}
	labels := m.creates[0]["labels"].(map[string]any)
	if labels[labelCFTunnel] != "tun-uuid-1" || labels[labelCFHost] != "agent.example.com" || labels[labelCFZone] != "zone9" {
		t.Fatalf("labels = %v", labels)
	}
	for _, s := range []string{fakeConnector, fakeCFAPI} {
		if strings.Contains(out.String(), s) {
			t.Fatalf("secret in output: %s", out.String())
		}
	}
	if !strings.Contains(out.String(), "bordo://pair?code=") && !strings.Contains(out.String(), "bordo://pair?") {
		t.Fatal("no pairing link")
	}
	if !strings.Contains(out.String(), "agent.example.com") {
		t.Fatal("link lacks hostname")
	}
}

func TestTunnelRolledBackWhenServerCreationFails(t *testing.T) {
	m, c := newMini(t)
	m.failCreate = true
	tp := &fakeTunnels{}
	var out bytes.Buffer
	err := runProvisionHetzner(context.Background(), provisionEnv{client: c, out: &out, pollEvery: time.Millisecond,
		getenv: func(string) string { return "" }, tunnel: tp}, cfFlags())
	if err == nil {
		t.Fatal("expected error")
	}
	if len(tp.deleted) != 1 || tp.deleted[0].TunnelID != "tun-uuid-1" {
		t.Fatalf("deleted = %+v", tp.deleted)
	}
	if strings.Contains(err.Error(), fakeConnector) || strings.Contains(out.String(), fakeConnector) {
		t.Fatal("connector token leaked")
	}
}

func TestTunnelCreateFailureScrubsSecrets(t *testing.T) {
	_, c := newMini(t)
	tp := &fakeTunnels{ensureEr: errors.New("api said no to " + fakeCFAPI)}
	err := runProvisionHetzner(context.Background(), provisionEnv{client: c, out: io.Discard, pollEvery: time.Millisecond,
		getenv: func(string) string { return "" }, tunnel: tp, cfSecret: fakeCFAPI}, cfFlags())
	if err == nil || strings.Contains(err.Error(), fakeCFAPI) || !strings.Contains(err.Error(), "<redacted>") {
		t.Fatalf("err = %v", err)
	}
}

func TestRollbackFailureStillMentionsTunnelIDWithoutToken(t *testing.T) {
	m, c := newMini(t)
	m.failCreate = true
	tp := &fakeTunnels{deleteEr: errors.New("cannot delete with " + fakeCFAPI)}
	err := runProvisionHetzner(context.Background(), provisionEnv{client: c, out: io.Discard, pollEvery: time.Millisecond,
		getenv: func(string) string { return "" }, tunnel: tp, cfSecret: fakeCFAPI}, cfFlags())
	if err == nil || !strings.Contains(err.Error(), "tun-uuid-1") || strings.Contains(err.Error(), fakeCFAPI) {
		t.Fatalf("err = %v", err)
	}
}

func TestExistingServerSkipsTunnel(t *testing.T) {
	_, c := newMini(t)
	tp := &fakeTunnels{}
	env := provisionEnv{client: c, out: io.Discard, http: healthyServer(t), pollEvery: time.Millisecond, getenv: func(string) string { return "" }, tunnel: tp}
	if err := runProvisionHetzner(context.Background(), env, cfFlags()); err != nil {
		t.Fatal(err)
	}
	if err := runProvisionHetzner(context.Background(), env, cfFlags()); err != nil {
		t.Fatal(err)
	}
	if len(tp.ensured) != 1 {
		t.Fatalf("tunnel ensured %d times", len(tp.ensured))
	}
}

func TestDestroyRemovesTunnel(t *testing.T) {
	m, c := newMini(t)
	tp := &fakeTunnels{}
	env := provisionEnv{client: c, out: io.Discard, http: healthyServer(t), pollEvery: time.Millisecond, getenv: func(string) string { return "" }, tunnel: tp}
	if err := runProvisionHetzner(context.Background(), env, cfFlags()); err != nil {
		t.Fatal(err)
	}
	env.in = strings.NewReader("")
	env.tunnelFor = func() (TunnelProvider, string, error) { return tp, fakeCFAPI, nil }
	if err := runDestroyHetzner(context.Background(), env, &provisionFlags{name: "bordo", yes: true}); err != nil {
		t.Fatal(err)
	}
	if len(m.deletes) != 2 || len(tp.deleted) != 1 {
		t.Fatalf("deletes %v tunnels %+v", m.deletes, tp.deleted)
	}
	d := tp.deleted[0]
	if d.TunnelID != "tun-uuid-1" || d.AccountID != "acc123" || d.ZoneID != "zone9" || d.Hostname != "agent.example.com" {
		t.Fatalf("deleted = %+v", d)
	}
}

func TestDestroyToleratesTunnelAlreadyGone(t *testing.T) {
	_, c := newMini(t)
	tp := &fakeTunnels{}
	env := provisionEnv{client: c, out: io.Discard, http: healthyServer(t), pollEvery: time.Millisecond, getenv: func(string) string { return "" }, tunnel: tp}
	if err := runProvisionHetzner(context.Background(), env, cfFlags()); err != nil {
		t.Fatal(err)
	}
	tp.deleteEr = ErrTunnelNotFound
	env.tunnelFor = func() (TunnelProvider, string, error) { return tp, fakeCFAPI, nil }
	if err := runDestroyHetzner(context.Background(), env, &provisionFlags{name: "bordo", yes: true}); err != nil {
		t.Fatal(err)
	}
}

func TestDestroyWithoutTunnelNeverAsksForCloudflare(t *testing.T) {
	_, c := newMini(t)
	env := provisionEnv{client: c, out: io.Discard, pollEvery: time.Millisecond, getenv: func(string) string { return "" }}
	if err := runProvisionHetzner(context.Background(), env, baseFlags()); err != nil {
		t.Fatal(err)
	}
	env.tunnelFor = func() (TunnelProvider, string, error) {
		t.Fatal("asked for Cloudflare credentials")
		return nil, "", nil
	}
	if err := runDestroyHetzner(context.Background(), env, &provisionFlags{name: "bordo", yes: true}); err != nil {
		t.Fatal(err)
	}
}

func TestDestroyFailsBeforeDeletingWhenCloudflareTokenMissing(t *testing.T) {
	m, c := newMini(t)
	tp := &fakeTunnels{}
	env := provisionEnv{client: c, out: io.Discard, http: healthyServer(t), pollEvery: time.Millisecond, getenv: func(string) string { return "" }, tunnel: tp}
	if err := runProvisionHetzner(context.Background(), env, cfFlags()); err != nil {
		t.Fatal(err)
	}
	env.tunnelFor = func() (TunnelProvider, string, error) { return nil, "", errors.New("no Cloudflare API token") }
	if err := runDestroyHetzner(context.Background(), env, &provisionFlags{name: "bordo", yes: true}); err == nil {
		t.Fatal("expected error")
	}
	if len(m.deletes) != 0 {
		t.Fatal("server deleted despite missing Cloudflare credentials")
	}
}

func TestDryRunRedactsTunnelToken(t *testing.T) {
	var out bytes.Buffer
	if err := runProvisionDryRun(&out, cfFlags()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), dryRunTunnelToken) || !strings.Contains(out.String(), `"tunnel_token":"<redacted>"`) || !strings.Contains(out.String(), "agent.example.com") {
		t.Fatalf("dry run not redacted:\n%s", out.String())
	}
}

func TestDefaultTunnelProviderIsTheRealClient(t *testing.T) {
	p := newTunnelProvider("x")
	if _, ok := p.(cloudflareProvider); !ok {
		t.Fatalf("default provider is %T, want cloudflareProvider", p)
	}
	// An empty request is rejected before any network call.
	if _, err := p.EnsureTunnel(context.Background(), TunnelSpec{}); err == nil {
		t.Fatal("empty spec accepted")
	}
}

func TestCloudflareTokenEnvAndPrompt(t *testing.T) {
	got, err := cloudflareToken(func(k string) string {
		if k == "CLOUDFLARE_API_TOKEN" {
			return " tok \n"
		}
		return ""
	})
	if err != nil || got != "tok" {
		t.Fatalf("%q %v", got, err)
	}
	oldI, oldP := isInteractive, promptHidden
	defer func() { isInteractive, promptHidden = oldI, oldP }()
	isInteractive = func() bool { return false }
	if _, err := cloudflareToken(func(string) string { return "" }); err == nil || !strings.Contains(err.Error(), "CLOUDFLARE_API_TOKEN") {
		t.Fatalf("err = %v", err)
	}
	isInteractive = func() bool { return true }
	var shown string
	promptHidden = func(w io.Writer, label string) (string, error) { shown = label; return "typed\n", nil }
	got, err = cloudflareToken(func(string) string { return "" })
	if err != nil || got != "typed" || strings.Contains(shown, "typed") {
		t.Fatalf("%q %v %q", got, err, shown)
	}
	promptHidden = func(io.Writer, string) (string, error) { return "  \n", nil }
	if _, err := cloudflareToken(func(string) string { return "" }); err == nil {
		t.Fatal("empty token accepted")
	}
}

func TestHostnameValidation(t *testing.T) {
	for _, ok := range []string{"agent.example.com", "a.b.c.example.co.uk", "my-agent.example.com"} {
		if err := validateTunnelHostname(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "https://agent.example.com", "agent.example.com/x", "agent.example.com:8080", "localhost", "-a.example.com",
		"agent..example.com", "Agent.Example.com", "agent.example.com.", "*.example.com", "1.2.3.4", "a b.example.com", "agent.example.com?x=1",
		strings.Repeat("a", 60) + ".example.com"} {
		if err := validateTunnelHostname(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPublicURLConflictAndImplication(t *testing.T) {
	f := cfFlags()
	if err := normalizeCloudflareFlags(f); err != nil || f.publicURL != "https://agent.example.com" {
		t.Fatalf("%v %q", err, f.publicURL)
	}
	f = cfFlags()
	f.publicURL = "https://other.example.com"
	if err := normalizeCloudflareFlags(f); err == nil {
		t.Fatal("conflicting --public-url accepted")
	}
	f = cfFlags()
	f.publicURL = "https://agent.example.com/"
	if err := normalizeCloudflareFlags(f); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidHostnameStopsBeforeAnyCall(t *testing.T) {
	m, c := newMini(t)
	tp := &fakeTunnels{}
	f := cfFlags()
	f.cloudflareHostname = "https://agent.example.com"
	err := runProvisionHetzner(context.Background(), provisionEnv{client: c, out: io.Discard, getenv: func(string) string { return "" }, tunnel: tp}, f)
	if err == nil || len(tp.ensured) != 0 || len(m.creates) != 0 {
		t.Fatalf("err=%v", err)
	}
}
