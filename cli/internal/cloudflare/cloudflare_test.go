package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const testToken = "tok-SECRET-123"

type fakeZone struct{ id, name, account string }

type fakeCF struct {
	mu      sync.Mutex
	t       *testing.T
	zones   []fakeZone
	tunnels map[string]*fakeTunnel // by id
	dns     map[string][]dnsRecord // by zone id
	tokens  map[string]map[string]any
	seq     int

	failIngress        bool
	connectionsCleared int
	denyTokens         bool
	denyAll            bool
	calls              []string
}

type fakeTunnel struct {
	ID, Name, Account string
	Deleted           bool
	Ingress           any
}

func newFake(t *testing.T) (*fakeCF, *Client) {
	f := &fakeCF{t: t, tunnels: map[string]*fakeTunnel{}, dns: map[string][]dnsRecord{}, tokens: map[string]map[string]any{},
		zones: []fakeZone{{"z-example", "example.com", "acct-1"}, {"z-sub", "dev.example.com", "acct-1"}}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, New(testToken, WithBaseURL(srv.URL))
}

func (f *fakeCF) reply(w http.ResponseWriter, status int, result any, errs ...APIMessage) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if errs == nil {
		errs = []APIMessage{}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"success": status < 400, "errors": errs, "messages": []any{}, "result": result,
		"result_info": map[string]any{"page": 1, "total_pages": 1}})
}

func (f *fakeCF) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		f.reply(w, 401, nil, APIMessage{9106, "Missing or invalid authentication"})
		return
	}
	p := r.URL.Path
	f.calls = append(f.calls, r.Method+" "+p)
	if f.denyAll {
		f.reply(w, 403, nil, APIMessage{10000, "Authentication error"})
		return
	}
	var body map[string]any
	if r.Body != nil {
		raw, _ := io.ReadAll(r.Body)
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/accounts" && r.Method == "GET":
		f.reply(w, 200, []map[string]string{{"id": "acct-1", "name": "Me"}})
	case p == "/zones" && r.Method == "GET":
		var out []map[string]any
		for _, z := range f.zones {
			if n := r.URL.Query().Get("name"); n != "" && n != z.name {
				continue
			}
			out = append(out, map[string]any{"id": z.id, "name": z.name, "account": map[string]string{"id": z.account, "name": "Me"}})
		}
		f.reply(w, 200, out)
	case len(parts) == 3 && parts[0] == "zones" && parts[2] == "dns_records":
		z := parts[1]
		if r.Method == "GET" {
			out := []dnsRecord{}
			for _, d := range f.dns[z] {
				if d.Name == r.URL.Query().Get("name") {
					out = append(out, d)
				}
			}
			f.reply(w, 200, out)
			return
		}
		f.seq++
		d := dnsRecord{ID: fmt.Sprintf("dns-%d", f.seq), Type: str(body["type"]), Name: str(body["name"]), Content: str(body["content"]), Comment: str(body["comment"])}
		f.dns[z] = append(f.dns[z], d)
		f.reply(w, 200, d)
	case len(parts) == 4 && parts[0] == "zones" && parts[2] == "dns_records" && r.Method == "PUT":
		recs := f.dns[parts[1]]
		for i := range recs {
			if recs[i].ID == parts[3] {
				recs[i].Content, recs[i].Type, recs[i].Comment = str(body["content"]), str(body["type"]), str(body["comment"])
				f.reply(w, 200, recs[i])
				return
			}
		}
		f.reply(w, 404, nil, APIMessage{81044, "Record does not exist"})
	case len(parts) == 4 && parts[0] == "zones" && parts[2] == "dns_records" && r.Method == "DELETE":
		recs := f.dns[parts[1]]
		for i := range recs {
			if recs[i].ID == parts[3] {
				f.dns[parts[1]] = append(recs[:i:i], recs[i+1:]...)
				f.reply(w, 200, map[string]any{"id": parts[3]})
				return
			}
		}
		f.reply(w, 404, nil, APIMessage{81044, "Record does not exist"})
	case len(parts) >= 3 && parts[0] == "accounts" && parts[2] == "cfd_tunnel":
		f.tunnelRoute(w, r, parts, body)
	case p == "/user/tokens" && r.Method == "POST":
		if f.denyTokens {
			f.reply(w, 403, nil, APIMessage{9109, "Unauthorized to access requested resource"})
			return
		}
		f.seq++
		id := fmt.Sprintf("tok-%d", f.seq)
		body["id"] = id
		f.tokens[id] = body
		f.reply(w, 200, map[string]any{"id": id, "name": body["name"], "value": "secret-value-" + id})
	case len(parts) == 3 && parts[0] == "user" && parts[1] == "tokens" && r.Method == "DELETE":
		if _, ok := f.tokens[parts[2]]; !ok {
			f.reply(w, 404, nil, APIMessage{1003, "not found"})
			return
		}
		delete(f.tokens, parts[2])
		f.reply(w, 200, map[string]string{"id": parts[2]})
	default:
		f.reply(w, 404, nil, APIMessage{7003, "No route for that URI"})
	}
}

func (f *fakeCF) tunnelRoute(w http.ResponseWriter, r *http.Request, parts []string, body map[string]any) {
	acct := parts[1]
	switch {
	case len(parts) == 3 && r.Method == "GET":
		out := []map[string]any{}
		for _, t := range f.tunnels {
			if t.Account == acct && !t.Deleted && (r.URL.Query().Get("name") == "" || t.Name == r.URL.Query().Get("name")) {
				out = append(out, map[string]any{"id": t.ID, "name": t.Name})
			}
		}
		f.reply(w, 200, out)
	case len(parts) == 3 && r.Method == "POST":
		f.seq++
		t := &fakeTunnel{ID: fmt.Sprintf("tun-%d", f.seq), Name: str(body["name"]), Account: acct}
		f.tunnels[t.ID] = t
		f.reply(w, 200, map[string]any{"id": t.ID, "name": t.Name})
	case len(parts) == 5 && parts[4] == "connections" && r.Method == "DELETE":
		f.connectionsCleared++
		f.reply(w, 200, nil)
	case len(parts) == 4 && r.Method == "DELETE":
		t := f.tunnels[parts[3]]
		if t == nil || t.Deleted {
			f.reply(w, 404, nil, APIMessage{1003, "tunnel not found"})
			return
		}
		t.Deleted = true
		f.reply(w, 200, map[string]any{"id": t.ID})
	case len(parts) == 5 && parts[4] == "token" && r.Method == "GET":
		f.reply(w, 200, "connector-token-for-"+parts[3])
	case len(parts) == 5 && parts[4] == "configurations" && r.Method == "PUT":
		if f.failIngress {
			f.reply(w, 500, nil, APIMessage{1000, "boom"})
			return
		}
		f.tunnels[parts[3]].Ingress = body["config"]
		f.reply(w, 200, map[string]any{"tunnel_id": parts[3]})
	default:
		f.reply(w, 404, nil, APIMessage{7003, "No route"})
	}
}

func str(v any) string { s, _ := v.(string); return s }

func (f *fakeCF) liveTunnels() (n int) {
	for _, t := range f.tunnels {
		if !t.Deleted {
			n++
		}
	}
	return
}

var spec = TunnelSpec{Name: "bordo-srv", Hostname: "console.example.com", Service: "http://localhost:8080"}

func TestEnsureTunnelHappyPath(t *testing.T) {
	f, c := newFake(t)
	res, err := c.EnsureTunnel(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if res.AccountID != "acct-1" || res.ZoneID != "z-example" || res.Hostname != spec.Hostname || res.TunnelID == "" {
		t.Fatalf("bad result: %v", res)
	}
	if res.ConnectorToken != "connector-token-for-"+res.TunnelID {
		t.Fatalf("token: %q", res.ConnectorToken)
	}
	d := f.dns["z-example"]
	if len(d) != 1 || d[0].Type != "CNAME" || d[0].Content != res.TunnelID+".cfargotunnel.com" || d[0].Comment != managedComment {
		t.Fatalf("dns: %+v", d)
	}
	b, _ := json.Marshal(f.tunnels[res.TunnelID].Ingress)
	if !strings.Contains(string(b), `"hostname":"console.example.com"`) || !strings.Contains(string(b), "http_status:404") {
		t.Fatalf("ingress: %s", b)
	}
}

func TestEnsureTunnelIdempotent(t *testing.T) {
	f, c := newFake(t)
	r1, err := c.EnsureTunnel(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := c.EnsureTunnel(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if r1.TunnelID != r2.TunnelID || f.liveTunnels() != 1 || len(f.dns["z-example"]) != 1 {
		t.Fatalf("not idempotent: %v %v tunnels=%d dns=%d", r1, r2, f.liveTunnels(), len(f.dns["z-example"]))
	}
	if r2.Created || r2.ConnectorToken == "" {
		t.Fatalf("second run: %v", r2)
	}
}

func TestEnsureTunnelRepairsOurStaleRecord(t *testing.T) {
	f, c := newFake(t)
	f.dns["z-example"] = []dnsRecord{{ID: "d0", Type: "CNAME", Name: spec.Hostname, Content: "old.cfargotunnel.com", Comment: managedComment}}
	res, err := c.EnsureTunnel(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.dns["z-example"][0].Content; got != res.TunnelID+".cfargotunnel.com" {
		t.Fatalf("not repointed: %s", got)
	}
}

func TestEnsureTunnelRefusesForeignRecord(t *testing.T) {
	f, c := newFake(t)
	f.dns["z-example"] = []dnsRecord{{ID: "d0", Type: "A", Name: spec.Hostname, Content: "1.2.3.4"}}
	_, err := c.EnsureTunnel(context.Background(), spec)
	if !errors.Is(err, ErrForeignDNSRecord) {
		t.Fatalf("want ErrForeignDNSRecord, got %v", err)
	}
	if f.liveTunnels() != 0 {
		t.Fatal("tunnel must not be created before the conflict is detected")
	}
	if f.dns["z-example"][0].Content != "1.2.3.4" {
		t.Fatal("foreign record modified")
	}
}

func TestEnsureTunnelRollsBackOnIngressFailure(t *testing.T) {
	f, c := newFake(t)
	f.failIngress = true
	if _, err := c.EnsureTunnel(context.Background(), spec); err == nil {
		t.Fatal("expected error")
	}
	if f.liveTunnels() != 0 {
		t.Fatal("freshly created tunnel was not rolled back")
	}
}

func TestRollbackKeepsPreexistingTunnel(t *testing.T) {
	f, c := newFake(t)
	if _, err := c.EnsureTunnel(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	f.failIngress = true
	if _, err := c.EnsureTunnel(context.Background(), spec); err == nil {
		t.Fatal("expected error")
	}
	if f.liveTunnels() != 1 {
		t.Fatal("a tunnel from an earlier run must not be deleted")
	}
}

func TestPermissionMapping(t *testing.T) {
	f, c := newFake(t)
	f.denyAll = true
	_, err := c.EnsureTunnel(context.Background(), spec)
	if !IsPermission(err) || IsNotFound(err) {
		t.Fatalf("want permission error, got %v", err)
	}
	var ae *APIError
	if !errors.As(err, &ae) || ae.Messages[0].Code != 10000 {
		t.Fatalf("error should carry code: %v", err)
	}
	if IsPermission(errors.New("x")) || IsPermission(nil) {
		t.Fatal("false positive")
	}
	// 404 -> IsNotFound
	f.denyAll = false
	_, err = c.do(context.Background(), "GET", "/nope", nil, nil)
	if !IsNotFound(err) {
		t.Fatalf("want not found: %v", err)
	}
}

func TestZoneSuffixMatching(t *testing.T) {
	_, c := newFake(t)
	ctx := context.Background()
	cases := map[string]string{
		"a.dev.example.com":   "z-sub", // longest suffix wins
		"dev.example.com":     "z-sub",
		"console.example.com": "z-example",
		"example.com":         "z-example",
		"A.Example.COM.":      "z-example",
	}
	for h, want := range cases {
		z, err := c.ZoneByHostname(ctx, h)
		if err != nil || z.ID != want {
			t.Errorf("%s: got %v %v want %s", h, z.ID, err, want)
		}
	}
	for _, h := range []string{"notexample.com", "example.org"} {
		if _, err := c.ZoneByHostname(ctx, h); !errors.Is(err, ErrNoZone) {
			t.Errorf("%s: want ErrNoZone, got %v", h, err)
		}
	}
	zs, err := c.Zones(ctx)
	if err != nil || len(zs) != 2 || zs[0].AccountID() != "acct-1" {
		t.Fatalf("zones: %v %v", zs, err)
	}
	as, err := c.Accounts(ctx)
	if err != nil || len(as) != 1 {
		t.Fatalf("accounts: %v %v", as, err)
	}
}

func TestTokenRedaction(t *testing.T) {
	r := TunnelResult{AccountID: "a", TunnelID: "t", ConnectorToken: "SUPER-SECRET", Hostname: "h", ZoneID: "z"}
	for _, s := range []string{fmt.Sprintf("%v", r), fmt.Sprintf("%+v", r), fmt.Sprintf("%s", r), fmt.Sprintf("%#v", r), r.String(), fmt.Sprint(&r)} {
		if strings.Contains(s, "SUPER-SECRET") {
			t.Fatalf("leaked: %s", s)
		}
	}
	if !strings.Contains(r.String(), "[redacted]") {
		t.Fatal(r.String())
	}
}

func TestErrorsDoNotLeakBearerToken(t *testing.T) {
	f, c := newFake(t)
	f.denyAll = true
	_, err := c.Accounts(context.Background())
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Fatalf("err=%v", err)
	}
}

func TestNarrowTokenMintAndRevoke(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	val, id, err := c.MintNarrowToken(ctx, "z-example", "bordo-srv")
	if err != nil || val == "" || id == "" {
		t.Fatalf("mint: %v", err)
	}
	b, _ := json.Marshal(f.tokens[id])
	s := string(b)
	for _, want := range []string{"com.cloudflare.api.account.zone.z-example", permDNSWrite, permZoneRead} {
		if !strings.Contains(s, want) {
			t.Errorf("policy missing %s: %s", want, s)
		}
	}
	if strings.Contains(s, permTunnelWrite) {
		t.Error("narrow token must not carry tunnel scope")
	}
	if err := c.RevokeToken(ctx, id); err != nil || len(f.tokens) != 0 {
		t.Fatalf("revoke: %v", err)
	}
	if err := c.RevokeToken(ctx, id); err != nil {
		t.Fatalf("second revoke should be a no-op: %v", err)
	}
}

func TestMintAgentToken(t *testing.T) {
	f, c := newFake(t)
	val, id, err := c.MintAgentToken(context.Background(), "acct-1", "z-example", "bordo-agent")
	if err != nil || val == "" || id == "" {
		t.Fatalf("mint: %v", err)
	}
	b, _ := json.Marshal(f.tokens[id])
	s := string(b)
	for _, want := range []string{
		"com.cloudflare.api.account.zone.z-example", permDNSWrite, permZoneRead,
		"com.cloudflare.api.account.acct-1", permTunnelWrite, permAccountSettingsRead,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("token missing %s: %s", want, s)
		}
	}
	if n := strings.Count(s, `"effect"`); n != 2 {
		t.Errorf("want 2 policies, got %d: %s", n, s)
	}
	if _, _, err := c.MintAgentToken(context.Background(), "", "z", "n"); err == nil {
		t.Error("empty account id accepted")
	}
}

func TestMintAgentTokenForbiddenMapsToSensitiveScope(t *testing.T) {
	f, c := newFake(t)
	f.denyTokens = true
	_, _, err := c.MintAgentToken(context.Background(), "acct-1", "z-example", "x")
	if !errors.Is(err, ErrSensitiveScopeMissing) || !IsPermission(err) {
		t.Fatalf("got %v", err)
	}
}

func TestMintForbiddenMapsToSensitiveScope(t *testing.T) {
	f, c := newFake(t)
	f.denyTokens = true
	_, _, err := c.MintNarrowToken(context.Background(), "z-example", "x")
	if !errors.Is(err, ErrSensitiveScopeMissing) || !IsPermission(err) {
		t.Fatalf("got %v", err)
	}
}

func TestValidate(t *testing.T) {
	f, c := newFake(t)
	if err := c.Validate(context.Background()); err != nil {
		t.Fatal(err)
	}
	bad := New("wrong", WithBaseURL(c.base))
	if err := bad.Validate(context.Background()); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("bad token: %v", err)
	}
	f.denyAll = true
	if err := c.Validate(context.Background()); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("under-scoped: %v", err)
	}
}

func TestDeleteTunnel(t *testing.T) {
	f, c := newFake(t)
	res, _ := c.EnsureTunnel(context.Background(), spec)
	if err := c.DeleteTunnel(context.Background(), res); err != nil || f.liveTunnels() != 0 {
		t.Fatalf("delete: %v", err)
	}
	if err := c.DeleteTunnel(context.Background(), res); err != nil {
		t.Fatalf("already gone should be ok: %v", err)
	}
}

func TestDeleteTunnelRemovesItsOwnDNSRecord(t *testing.T) {
	f, c := newFake(t)
	res, err := c.EnsureTunnel(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.dns["z-example"]) != 1 {
		t.Fatalf("setup: %d records", len(f.dns["z-example"]))
	}
	if err := c.DeleteTunnel(context.Background(), res); err != nil {
		t.Fatal(err)
	}
	if n := len(f.dns["z-example"]); n != 0 || f.liveTunnels() != 0 {
		t.Fatalf("left behind: %d dns records, %d tunnels", n, f.liveTunnels())
	}
	if f.connectionsCleared == 0 {
		t.Fatal("lingering connections were not cleared before deleting")
	}
	// Repeating is harmless.
	if err := c.DeleteTunnel(context.Background(), res); err != nil {
		t.Fatalf("second delete: %v", err)
	}
}

func TestDeleteTunnelLeavesOtherDNSRecordsAlone(t *testing.T) {
	for name, rec := range map[string]dnsRecord{
		"repointed": {ID: "r1", Type: "CNAME", Name: spec.Hostname, Content: "other-tunnel.cfargotunnel.com", Comment: managedComment},
		"foreign":   {ID: "r2", Type: "CNAME", Name: spec.Hostname, Content: "tun-1.cfargotunnel.com", Comment: "someone else's"},
		"wrongtype": {ID: "r3", Type: "A", Name: spec.Hostname, Content: "203.0.113.7", Comment: managedComment},
	} {
		t.Run(name, func(t *testing.T) {
			f, c := newFake(t)
			f.dns["z-example"] = []dnsRecord{rec}
			res := TunnelResult{AccountID: "acct-1", TunnelID: "tun-1", Hostname: spec.Hostname, ZoneID: "z-example"}
			if err := c.DeleteTunnel(context.Background(), res); err != nil {
				t.Fatal(err)
			}
			if len(f.dns["z-example"]) != 1 {
				t.Fatalf("record was deleted: %+v", f.dns["z-example"])
			}
		})
	}
}
