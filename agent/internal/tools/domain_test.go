package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeCF is a tiny in-memory Cloudflare: one zone, one tunnel, its ingress and its DNS records.
type fakeCF struct {
	mu      sync.Mutex
	ingress []any
	dns     []map[string]any
	puts    int
}

func newFakeCF(t *testing.T) (*fakeCF, *cfClient) {
	t.Helper()
	f := &fakeCF{
		ingress: []any{
			map[string]any{"hostname": "bordo.example.com", "service": "http://bordo-console:80"},
			map[string]any{"hostname": "catra.example.com", "service": "http://host.docker.internal:30617"},
			map[string]any{"service": "http_status:404"},
		},
		dns: []map[string]any{{"id": "r-old", "type": "A", "name": "taken.example.com", "content": "1.2.3.4"}},
	}
	ok := func(w http.ResponseWriter, result any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": result})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"message":"bad token"}]}`))
			return
		}
		p := r.URL.Path
		switch {
		case p == "/zones":
			if n := r.URL.Query().Get("name"); n == "example.com" || n == "" {
				ok(w, []any{map[string]any{"id": "z1", "name": "example.com", "account": map[string]any{"id": "acc"}}})
			} else {
				ok(w, []any{})
			}
		case p == "/accounts/acc/cfd_tunnel":
			ok(w, []any{map[string]any{"id": "tun1"}})
		case p == "/accounts/acc/cfd_tunnel/tun1/configurations" && r.Method == http.MethodGet:
			ok(w, map[string]any{"config": map[string]any{"ingress": f.ingress, "warp-routing": map[string]any{"enabled": false}}})
		case p == "/accounts/acc/cfd_tunnel/tun1/configurations" && r.Method == http.MethodPut:
			var b struct {
				Config map[string]any `json:"config"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &b)
			f.ingress = b.Config["ingress"].([]any)
			if _, kept := b.Config["warp-routing"]; !kept {
				t.Error("other tunnel config fields must be preserved")
			}
			f.puts++
			ok(w, nil)
		case p == "/zones/z1/dns_records" && r.Method == http.MethodGet:
			var out []any
			for _, d := range f.dns {
				if d["name"] == r.URL.Query().Get("name") {
					out = append(out, d)
				}
			}
			ok(w, out)
		case p == "/zones/z1/dns_records" && r.Method == http.MethodPost:
			var d map[string]any
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &d)
			d["id"] = "r-new"
			f.dns = append(f.dns, d)
			ok(w, d)
		case strings.HasPrefix(p, "/zones/z1/dns_records/") && r.Method == http.MethodDelete:
			id := strings.TrimPrefix(p, "/zones/z1/dns_records/")
			for i, d := range f.dns {
				if d["id"] == id {
					f.dns = append(f.dns[:i], f.dns[i+1:]...)
					break
				}
			}
			ok(w, nil)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"message":"no route"}]}`))
		}
	}))
	t.Cleanup(srv.Close)
	c := newCFClient("tok")
	c.base = srv.URL
	return f, c
}

func fakeCP(t *testing.T) *CPClient {
	t.Helper()
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"regions":[{"region":"eu-central","host_addr":"188.245.5.138","services":[{"node_ports":[30617]},{"node_ports":[31000]}]}]}`))
	}))
	t.Cleanup(cp.Close)
	return NewCPClient(cp.URL, "t")
}

func TestDomainPublishAddsRouteAndDNS(t *testing.T) {
	f, c := newFakeCF(t)
	out, err := domainPublishTool(fakeCP(t), c).Call(context.Background(),
		map[string]any{"hostname": "Shop.Example.com", "region": "eu-central", "node_port": float64(31000)})
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["url"] != "https://shop.example.com" {
		t.Errorf("out = %v", out)
	}
	// The new rule sits before the catch-all, which stays last.
	n := len(f.ingress)
	last := f.ingress[n-1].(map[string]any)
	if _, has := last["hostname"]; has || last["service"] != "http_status:404" {
		t.Errorf("catch-all must stay last: %v", f.ingress)
	}
	rule := f.ingress[n-2].(map[string]any)
	if rule["hostname"] != "shop.example.com" || rule["service"] != "http://host.docker.internal:31000" {
		t.Errorf("rule = %v", rule)
	}
	d := f.dns[len(f.dns)-1]
	if d["type"] != "CNAME" || d["content"] != "tun1.cfargotunnel.com" || d["proxied"] != true || d["comment"] != cfManagedComment {
		t.Errorf("dns = %v", d)
	}
}

func TestDomainPublishIsIdempotent(t *testing.T) {
	f, c := newFakeCF(t)
	tool := domainPublishTool(fakeCP(t), c)
	args := map[string]any{"hostname": "shop.example.com", "region": "eu-central", "node_port": float64(31000)}
	for i := 0; i < 2; i++ {
		if _, err := tool.Call(context.Background(), args); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.ingress) != 4 || len(f.dns) != 2 {
		t.Errorf("second publish must not duplicate: ingress=%d dns=%d", len(f.ingress), len(f.dns))
	}
}

func TestDomainPublishRefusals(t *testing.T) {
	f, c := newFakeCF(t)
	tool := domainPublishTool(fakeCP(t), c)
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"service hostname", map[string]any{"hostname": "bordo.example.com", "region": "eu-central", "node_port": float64(31000)}, "Bordo service"},
		{"foreign dns record", map[string]any{"hostname": "taken.example.com", "region": "eu-central", "node_port": float64(31000)}, "did not create"},
		{"unreported port", map[string]any{"hostname": "x.example.com", "region": "eu-central", "node_port": float64(22)}, "not reported"},
		{"domain not on account", map[string]any{"hostname": "x.other.org", "region": "eu-central", "node_port": float64(31000)}, "not on this Cloudflare"},
		{"bad hostname", map[string]any{"hostname": "a b", "region": "eu-central"}, "not a valid hostname"},
		{"ambiguous port", map[string]any{"hostname": "x.example.com", "region": "eu-central"}, "pass node_port"},
	}
	for _, tc := range cases {
		_, err := tool.Call(context.Background(), tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	if f.puts != 0 {
		t.Errorf("a refused publish must not change the tunnel (puts=%d)", f.puts)
	}
}

func TestDomainUnpublishOnlyTouchesApps(t *testing.T) {
	f, c := newFakeCF(t)
	f.dns = append(f.dns, map[string]any{"id": "r-catra", "type": "CNAME", "name": "catra.example.com", "content": "tun1.cfargotunnel.com"})
	tool := domainUnpublishTool(c)

	if _, err := tool.Call(context.Background(), map[string]any{"hostname": "bordo.example.com"}); err == nil || !strings.Contains(err.Error(), "Bordo service") {
		t.Errorf("must refuse a Bordo service route, got %v", err)
	}
	out, err := tool.Call(context.Background(), map[string]any{"hostname": "catra.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	m := out.(map[string]any)
	if m["route_removed"] != true || m["dns_removed"] != true {
		t.Errorf("out = %v", m)
	}
	for _, r := range f.ingress {
		if r.(map[string]any)["hostname"] == "catra.example.com" {
			t.Error("route still present")
		}
	}
	if _, err := tool.Call(context.Background(), map[string]any{"hostname": "catra.example.com"}); err == nil {
		t.Error("unpublishing twice should say it is not published")
	}
	if len(f.dns) != 1 || f.dns[0]["id"] != "r-old" {
		t.Errorf("unrelated DNS records must stay: %v", f.dns)
	}
}

func TestDomainToolsExplainMissingToken(t *testing.T) {
	_, err := domainListTool(newCFClient("")).Call(context.Background(), map[string]any{"zone": "example.com"})
	if err == nil || !strings.Contains(err.Error(), "bordo secrets set CLOUDFLARE_API_TOKEN") {
		t.Errorf("err = %v", err)
	}
}

func TestDomainListMarksApps(t *testing.T) {
	_, c := newFakeCF(t)
	out, err := domainListTool(c).Call(context.Background(), map[string]any{"zone": "example.com"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	if !strings.Contains(string(b), `"kind":"app"`) || !strings.Contains(string(b), `"kind":"bordo-service"`) {
		t.Errorf("out = %s", b)
	}
}

func TestDomainPublishNeedsApproval(t *testing.T) {
	r := NewBordoToolRegistry(NewCPClient("http://x", "t"))
	for _, n := range []string{"domain_publish", "domain_unpublish"} {
		if tl := r.Get(n); tl == nil || tl.ApprovalSummary == nil {
			t.Errorf("%s must ask for approval", n)
		}
	}
	if tl := r.Get("domain_list"); tl == nil || tl.ApprovalSummary != nil {
		t.Error("domain_list is read-only")
	}
}

func TestAppEndpointsAddsPublicURLs(t *testing.T) {
	_, c := newFakeCF(t)
	cp := fakeCP(t)
	out, err := appEndpointsTool(cp, c).Call(context.Background(), map[string]any{"region": "eu-central"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	if !strings.Contains(string(b), `"url":"https://catra.example.com"`) || !strings.Contains(string(b), `"node_port":30617`) {
		t.Errorf("public_urls missing: %s", b)
	}
	if strings.Contains(string(b), "bordo.example.com") {
		t.Errorf("Bordo's own hostnames are not apps: %s", b)
	}
	// No Cloudflare connection: the reconciler's answer comes back untouched.
	out, err = appEndpointsTool(cp, newCFClient("")).Call(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out.(json.RawMessage)), "public_urls") {
		t.Error("no token, no public_urls")
	}
}

// A server made from the phone app names its tunnel after the server, not "bordo": the tunnel is
// found by the rule that routes the agent.
func TestTunnelIDFindsThePhoneMadeTunnelByItsAgentRoute(t *testing.T) {
	t.Setenv("BORDO_TUNNEL_NAME", "")
	configs := map[string][]any{
		"other": {map[string]any{"hostname": "www.example.com", "service": "http://elsewhere:80"}, map[string]any{"service": "http_status:404"}},
		"mine":  {map[string]any{"hostname": "agent1.example.com", "service": "http://bordo-agent:7402"}, map[string]any{"service": "http_status:404"}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v}) }
		switch p := r.URL.Path; {
		case p == "/accounts/acc/cfd_tunnel":
			ok([]any{map[string]any{"id": "other"}, map[string]any{"id": "mine"}})
		case strings.HasPrefix(p, "/accounts/acc/cfd_tunnel/") && strings.HasSuffix(p, "/configurations"):
			id := strings.TrimSuffix(strings.TrimPrefix(p, "/accounts/acc/cfd_tunnel/"), "/configurations")
			ok(map[string]any{"config": map[string]any{"ingress": configs[id]}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := newCFClient("tok")
	c.base = srv.URL
	id, err := c.tunnelID(context.Background(), "acc")
	if err != nil || id != "mine" {
		t.Fatalf("got %q, %v; want the tunnel that routes the agent", id, err)
	}
}
