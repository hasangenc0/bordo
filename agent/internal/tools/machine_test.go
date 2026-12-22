package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testHCToken = "hc-SECRET-token-0123456789"
	testHost    = "agent.example.com"
	testParent  = "bordo-agent-example-com"
)

// ---- fakes ----

type fakeHC struct {
	mu        sync.Mutex
	servers   []map[string]any
	firewalls []map[string]any
	nextID    int
	// failLocations answer a create in these locations with a placement error.
	failLocations map[string]bool
	creates       []map[string]any
	deleted       []string
	failWith      string // when set, every call answers 500 with this message
}

func newFakeHC(t *testing.T) (*fakeHC, *hcClient) {
	t.Helper()
	f := &fakeHC{nextID: 100, failLocations: map[string]bool{}}
	// The phone app's own server, whose IP the machine firewall allows.
	f.servers = append(f.servers, map[string]any{
		"id": 1, "name": testParent, "status": "running",
		"labels":     map[string]any{"managed-by": "bordo-app"},
		"public_net": map[string]any{"ipv4": map[string]any{"ip": "198.51.100.7"}},
	})
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	c := newHCClient(testHCToken)
	c.base = srv.URL
	return f, c
}

func matches(labels map[string]any, selector string) bool {
	for _, kv := range strings.Split(selector, ",") {
		if kv == "" {
			continue
		}
		p := strings.SplitN(kv, "=", 2)
		if v, _ := labels[p[0]].(string); len(p) != 2 || v != p[1] {
			return false
		}
	}
	return true
}

func (f *fakeHC) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+testHCToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	reply := func(code int, v any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	if f.failWith != "" {
		reply(500, map[string]any{"error": map[string]any{"code": "server_error", "message": f.failWith}})
		return
	}
	var body map[string]any
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	sel := r.URL.Query().Get("label_selector")
	switch {
	case r.URL.Path == "/servers" && r.Method == http.MethodGet:
		out := []any{}
		for _, s := range f.servers {
			if n := r.URL.Query().Get("name"); n != "" && s["name"] != n {
				continue
			}
			if matches(s["labels"].(map[string]any), sel) {
				out = append(out, s)
			}
		}
		reply(200, map[string]any{"servers": out})
	case r.URL.Path == "/servers" && r.Method == http.MethodPost:
		loc, _ := body["location"].(string)
		f.creates = append(f.creates, body)
		if f.failLocations[loc] {
			reply(412, map[string]any{"error": map[string]any{"code": "resource_unavailable", "message": "no capacity in " + loc}})
			return
		}
		f.nextID++
		s := map[string]any{"id": f.nextID, "name": body["name"], "status": "initializing", "labels": body["labels"],
			"public_net":  map[string]any{"ipv4": map[string]any{"ip": "203.0.113.20"}},
			"datacenter":  map[string]any{"location": map[string]any{"name": loc}},
			"server_type": map[string]any{"name": body["server_type"]}}
		f.servers = append(f.servers, s)
		reply(201, map[string]any{"server": s})
	case strings.HasPrefix(r.URL.Path, "/servers/") && r.Method == http.MethodGet:
		id := strings.TrimPrefix(r.URL.Path, "/servers/")
		for _, s := range f.servers {
			if strconv.Itoa(s["id"].(int)) == id {
				s["status"] = "running"
				reply(200, map[string]any{"server": s})
				return
			}
		}
		reply(404, map[string]any{"error": map[string]any{"code": "not_found", "message": "gone"}})
	case strings.HasPrefix(r.URL.Path, "/servers/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(r.URL.Path, "/servers/")
		f.deleted = append(f.deleted, "server:"+id)
		for i, s := range f.servers {
			if strconv.Itoa(s["id"].(int)) == id {
				f.servers = append(f.servers[:i], f.servers[i+1:]...)
				break
			}
		}
		reply(200, map[string]any{})
	case r.URL.Path == "/firewalls" && r.Method == http.MethodGet:
		out := []any{}
		for _, fw := range f.firewalls {
			if matches(fw["labels"].(map[string]any), sel) {
				out = append(out, fw)
			}
		}
		reply(200, map[string]any{"firewalls": out})
	case r.URL.Path == "/firewalls" && r.Method == http.MethodPost:
		f.nextID++
		fw := map[string]any{"id": f.nextID, "name": body["name"], "labels": body["labels"], "rules": body["rules"]}
		f.firewalls = append(f.firewalls, fw)
		reply(201, map[string]any{"firewall": fw})
	case strings.HasPrefix(r.URL.Path, "/firewalls/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(r.URL.Path, "/firewalls/")
		f.deleted = append(f.deleted, "firewall:"+id)
		for i, fw := range f.firewalls {
			if strconv.Itoa(fw["id"].(int)) == id {
				f.firewalls = append(f.firewalls[:i], f.firewalls[i+1:]...)
				break
			}
		}
		reply(200, map[string]any{})
	default:
		reply(404, map[string]any{"error": map[string]any{"code": "not_found", "message": "no route"}})
	}
}

type fakeTunnelCF struct {
	mu      sync.Mutex
	ingress []any
	puts    int
}

func newFakeTunnelCF(t *testing.T) (*fakeTunnelCF, *cfClient) {
	t.Helper()
	f := &fakeTunnelCF{ingress: []any{
		map[string]any{"hostname": testHost, "service": "http://bordo-agent:7402"},
		map[string]any{"service": "http_status:404"},
	}}
	ok := func(w http.ResponseWriter, result any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": result})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		p := r.URL.Path
		switch {
		case p == "/zones":
			ok(w, []any{map[string]any{"id": "z1", "name": "example.com", "account": map[string]any{"id": "acc"}}})
		case p == "/accounts/acc/cfd_tunnel":
			ok(w, []any{map[string]any{"id": "other"}, map[string]any{"id": "tun1"}})
		case p == "/accounts/acc/cfd_tunnel/other/configurations":
			ok(w, map[string]any{"config": map[string]any{"ingress": []any{map[string]any{"service": "http_status:404"}}}})
		case p == "/accounts/acc/cfd_tunnel/tun1/configurations" && r.Method == http.MethodGet:
			ok(w, map[string]any{"config": map[string]any{"ingress": f.ingress, "warp-routing": map[string]any{"enabled": false}}})
		case p == "/accounts/acc/cfd_tunnel/tun1/configurations" && r.Method == http.MethodPut:
			var b struct {
				Config map[string]any `json:"config"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &b)
			f.ingress = b.Config["ingress"].([]any)
			f.puts++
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

type fakeCPState struct {
	mu        sync.Mutex
	mints     int
	hosts     map[string]string
	regionHas bool
}

func newFakeCPServer(t *testing.T) (*fakeCPState, *CPClient) {
	t.Helper()
	st := &fakeCPState{hosts: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/regions":
			if st.regionHas {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"exists"}`))
				return
			}
			st.regionHas = true
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case strings.HasSuffix(r.URL.Path, "/join-tokens"):
			st.mints++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"join-token-` + strconv.Itoa(st.mints) + `abcdef","expires_at":"2026-12-22T12:00:00Z"}`))
		case strings.HasSuffix(r.URL.Path, "/public-host"):
			var b map[string]string
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &b)
			st.hosts[strings.Split(r.URL.Path, "/")[3]] = b["public_host"]
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return st, NewCPClient(srv.URL, "t")
}

func fastMachinePolls(t *testing.T) {
	pe, pf, fr := pollEvery, pollFor, firewallRetryEvery
	pollEvery, pollFor, firewallRetryEvery = time.Millisecond, time.Second, 0
	t.Cleanup(func() { pollEvery, pollFor, firewallRetryEvery = pe, pf, fr })
}

func callTool(t *testing.T, tl *Tool, p map[string]any) (map[string]any, error) {
	t.Helper()
	out, err := tl.Call(context.Background(), p)
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(out)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m, nil
}

func fleetRuleIndexes(ingress []any) (fleet, agent int) {
	fleet, agent = -1, -1
	for i, a := range ingress {
		r := a.(map[string]any)
		if r["hostname"] == testHost && r["path"] == fleetRoutePath && r["service"] == fleetRouteService {
			fleet = i
		}
		if r["hostname"] == testHost && r["path"] == nil {
			agent = i
		}
	}
	return
}

// ---- tests ----

// The phone app's rule (ServerSetupCoordinator.serverName(for:)) with the same sample values as its tests.
func TestParentLabelMatchesThePhoneApp(t *testing.T) {
	if got := parentLabel("agent.example.com"); got != "bordo-agent-example-com" {
		t.Fatalf("parentLabel = %q", got)
	}
	long := parentLabel(strings.Repeat("a", 90) + ".com")
	if len(long) > 60 {
		t.Errorf("not capped at 60: %d", len(long))
	}
	if got := parentLabel("Agent.Example.COM"); got != "bordo-agent-example-com" {
		t.Errorf("case: %q", got)
	}
	// Cut at 60 characters, then trimmed of "-": 54 letters after "bordo-", then "--" would end the cut.
	if got := parentLabel(strings.Repeat("a", 53) + ".b.com"); got != "bordo-"+strings.Repeat("a", 53) {
		t.Errorf("trim: %q", got)
	}
	if got := parentLabel("--x--.com"); got != "bordo---x---com" {
		t.Errorf("inner dashes kept: %q", got)
	}
}

func TestFleetRuleInsertedBeforeAgentRuleAndIdempotent(t *testing.T) {
	rules := []ingressRule{
		{"hostname": "bordo.example.com", "service": "http://bordo-console:80"},
		{"hostname": testHost, "service": "http://bordo-agent:7402"},
		{"service": "http_status:404"},
	}
	out, changed := withFleetRule(rules, testHost)
	if !changed || len(out) != 4 {
		t.Fatalf("changed=%v rules=%v", changed, out)
	}
	if out[1].path() != fleetRoutePath || out[1].service() != fleetRouteService || out[2].service() != "http://bordo-agent:7402" {
		t.Fatalf("fleet rule must sit right before the agent rule: %v", out)
	}
	if out[3].hostname() != "" {
		t.Error("catch-all must stay last")
	}
	again, changed := withFleetRule(out, testHost)
	if changed || len(again) != 4 {
		t.Errorf("second pass must not change anything: %v", again)
	}
	// A fleet rule that sits after the agent rule is moved ahead of it.
	bad := []ingressRule{rules[1], {"hostname": testHost, "path": fleetRoutePath, "service": fleetRouteService}, rules[2]}
	fixed, changed := withFleetRule(bad, testHost)
	if !changed || fixed[0].path() == "" || len(fixed) != 3 {
		t.Errorf("misordered rule not fixed: %v", fixed)
	}
}

func TestRegionAddMachineHappyPath(t *testing.T) {
	fastMachinePolls(t)
	t.Setenv("BORDO_PUBLIC_HOSTNAME", testHost)
	hf, hc := newFakeHC(t)
	cff, cf := newFakeTunnelCF(t)
	cps, cp := newFakeCPServer(t)

	out, err := callTool(t, regionAddMachineTool(cp, cf, hc), map[string]any{"name": "us-east"})
	if err != nil {
		t.Fatal(err)
	}
	if out["created"] != true || out["ip"] != "203.0.113.20" || out["server_id"] == nil || out["status"] != "running" {
		t.Fatalf("result %v", out)
	}
	if !strings.Contains(out["note"].(string), "region_health") {
		t.Errorf("must tell the model to call region_health: %v", out["note"])
	}
	// Server: defaults, labels, cloud-init with the control plane URL and the join token, firewall attached.
	if len(hf.creates) != 1 {
		t.Fatalf("creates = %d", len(hf.creates))
	}
	c := hf.creates[0]
	if c["server_type"] != "cx23" || c["image"] != "ubuntu-24.04" || c["location"] != "fsn1" {
		t.Errorf("defaults: %v", c)
	}
	want := map[string]any{"managed-by": "bordo-app", "bordo-region": "us-east", "bordo-parent": testParent}
	for k, v := range want {
		if c["labels"].(map[string]any)[k] != v {
			t.Errorf("server label %s = %v", k, c["labels"])
		}
	}
	ud := c["user_data"].(string)
	if !strings.Contains(ud, "BORDO_CP_URL='https://"+testHost+"'") || !strings.Contains(ud, "BORDO_JOIN_TOKEN='join-token-1abcdef'") ||
		!strings.Contains(ud, "install-node.sh") || !strings.HasPrefix(ud, "#cloud-config") {
		t.Errorf("cloud-init: %s", ud)
	}
	// Firewall: same labels, no SSH, only the NodePort range from the agent server.
	if len(hf.firewalls) != 1 {
		t.Fatalf("firewalls = %d", len(hf.firewalls))
	}
	fw := hf.firewalls[0]
	for k, v := range want {
		if fw["labels"].(map[string]any)[k] != v {
			t.Errorf("firewall label %s = %v", k, fw["labels"])
		}
	}
	rules := fw["rules"].([]any)
	if len(rules) != 1 {
		t.Fatalf("rules = %v", rules)
	}
	r0 := rules[0].(map[string]any)
	if r0["direction"] != "in" || r0["port"] != nodePortRange || r0["source_ips"].([]any)[0] != "198.51.100.7/32" {
		t.Errorf("rule %v", r0)
	}
	if fws := c["firewalls"].([]any); len(fws) != 1 {
		t.Errorf("firewall not attached: %v", c["firewalls"])
	}
	// The region got the IP; the tunnel got the fleet route ahead of the agent rule.
	if cps.hosts["us-east"] != "203.0.113.20" {
		t.Errorf("region host = %v", cps.hosts)
	}
	fi, ai := fleetRuleIndexes(cff.ingress)
	if fi < 0 || ai < 0 || fi > ai {
		t.Errorf("fleet route must be before the agent rule: %v", cff.ingress)
	}
	if b, _ := json.Marshal(out); strings.Contains(string(b), testHCToken) {
		t.Error("token in result")
	}
}

func TestRegionAddMachineIsIdempotent(t *testing.T) {
	fastMachinePolls(t)
	t.Setenv("BORDO_PUBLIC_HOSTNAME", testHost)
	hf, hc := newFakeHC(t)
	cff, cf := newFakeTunnelCF(t)
	cps, cp := newFakeCPServer(t)
	tl := regionAddMachineTool(cp, cf, hc)

	first, err := callTool(t, tl, map[string]any{"name": "us-east"})
	if err != nil {
		t.Fatal(err)
	}
	puts := cff.puts
	second, err := callTool(t, tl, map[string]any{"name": "us-east"})
	if err != nil {
		t.Fatal(err)
	}
	if second["created"] != false || second["server_id"] != first["server_id"] || second["ip"] != first["ip"] {
		t.Errorf("second call must return the existing machine: %v vs %v", second, first)
	}
	if len(hf.creates) != 1 || len(hf.firewalls) != 1 {
		t.Errorf("a second machine was created: servers=%d firewalls=%d", len(hf.creates), len(hf.firewalls))
	}
	if cps.mints != 1 {
		t.Errorf("a join token was minted for an existing machine: %d", cps.mints)
	}
	if cff.puts != puts {
		t.Errorf("the fleet route was rewritten although it was in place")
	}
	// A different region gets its own machine.
	if _, err := callTool(t, tl, map[string]any{"name": "eu-west"}); err != nil || len(hf.creates) != 2 {
		t.Errorf("other region: err=%v creates=%d", err, len(hf.creates))
	}
}

func TestRegionAddMachinePlacementFallback(t *testing.T) {
	fastMachinePolls(t)
	t.Setenv("BORDO_PUBLIC_HOSTNAME", testHost)
	hf, hc := newFakeHC(t)
	hf.failLocations["fsn1"] = true
	_, cf := newFakeTunnelCF(t)
	_, cp := newFakeCPServer(t)
	out, err := callTool(t, regionAddMachineTool(cp, cf, hc), map[string]any{"name": "us-east"})
	if err != nil {
		t.Fatal(err)
	}
	if out["location"] != "nbg1" || len(hf.creates) != 2 || hf.creates[0]["location"] != "fsn1" || hf.creates[1]["location"] != "nbg1" {
		t.Errorf("fallback: %v creates=%v", out["location"], hf.creates)
	}

	// No capacity anywhere: a clear error, and the firewall made for it is removed again.
	hf2, hc2 := newFakeHC(t)
	hf2.failLocations = map[string]bool{"fsn1": true, "nbg1": true, "hel1": true}
	_, err = callTool(t, regionAddMachineTool(cp, cf, hc2), map[string]any{"name": "ap-south"})
	if err == nil || !strings.Contains(err.Error(), "no capacity") {
		t.Fatalf("err = %v", err)
	}
	if len(hf2.firewalls) != 0 {
		t.Error("orphaned firewall left behind")
	}
}

func TestRegionAddMachineWithoutTokenReturnsManualCommand(t *testing.T) {
	t.Setenv("BORDO_PUBLIC_HOSTNAME", testHost)
	cff, cf := newFakeTunnelCF(t)
	_, cp := newFakeCPServer(t)
	out, err := callTool(t, regionAddMachineTool(cp, cf, newHCClient("")), map[string]any{"name": "us-east"})
	if err != nil {
		t.Fatal(err)
	}
	cmd, _ := out["join_command"].(string)
	if !strings.Contains(cmd, "BORDO_CP_URL=https://"+testHost) || strings.Contains(cmd, "<") || !strings.Contains(cmd, "BORDO_JOIN_TOKEN=join-token-1") {
		t.Errorf("join command: %q", cmd)
	}
	if out["hetzner_token"] != "missing" || out["created"] != false || !strings.Contains(out["instructions"].(string), "Hetzner token is not on this server") {
		t.Errorf("result %v", out)
	}
	if fi, _ := fleetRuleIndexes(cff.ingress); fi < 0 {
		t.Error("the manual path needs the fleet route too")
	}
}

func TestPublicHostnameFallsBackToTheTunnelRules(t *testing.T) {
	t.Setenv("BORDO_PUBLIC_HOSTNAME", "")
	_, cf := newFakeTunnelCF(t)
	h, err := publicHostname(context.Background(), cf)
	if err != nil || h != testHost {
		t.Fatalf("host=%q err=%v", h, err)
	}
	// Neither the setting nor a Cloudflare token: a clear message, not a crash.
	_, err = publicHostname(context.Background(), newCFClient(""))
	if err == nil || !strings.Contains(err.Error(), "BORDO_PUBLIC_HOSTNAME") {
		t.Errorf("err = %v", err)
	}
	_, cp := newFakeCPServer(t)
	_, hc := newFakeHC(t)
	if _, err := regionAddMachineTool(cp, newCFClient(""), hc).Call(context.Background(), map[string]any{"name": "us-east"}); err == nil {
		t.Error("must not proceed without a known hostname")
	}
}

func TestMachineToolsAskForApproval(t *testing.T) {
	_, cp := newFakeCPServer(t)
	add := regionAddMachineTool(cp, newCFClient(""), newHCClient(""))
	if add.ApprovalSummary == nil {
		t.Fatal("region_add_machine must be approval-gated")
	}
	card := add.ApprovalSummary(map[string]any{"name": "us-east", "location": "hel1", "server_type": "cx33"})
	for _, must := range []string{"us-east", "cx33", "hel1", "costs money", "Hetzner"} {
		if !strings.Contains(card, must) {
			t.Errorf("approval card lacks %q: %s", must, card)
		}
	}
	if def := add.ApprovalSummary(map[string]any{"name": "x"}); !strings.Contains(def, "cx23") || !strings.Contains(def, "fsn1") {
		t.Errorf("defaults not shown: %s", def)
	}
	rm := regionRemoveMachineTool(newCFClient(""), newHCClient(""))
	if rm.ApprovalSummary == nil || !strings.Contains(rm.ApprovalSummary(map[string]any{"name": "us-east"}), "us-east") {
		t.Error("region_remove_machine must be approval-gated")
	}
}

func TestHetznerErrorsNeverCarryTheToken(t *testing.T) {
	fastMachinePolls(t)
	t.Setenv("BORDO_PUBLIC_HOSTNAME", testHost)
	hf, hc := newFakeHC(t)
	hf.failWith = "bad request for " + testHCToken
	_, cf := newFakeTunnelCF(t)
	_, cp := newFakeCPServer(t)
	_, err := callTool(t, regionAddMachineTool(cp, cf, hc), map[string]any{"name": "us-east"})
	if err == nil {
		t.Fatal("want an error")
	}
	if strings.Contains(err.Error(), testHCToken) {
		t.Errorf("token leaked in error: %v", err)
	}
	// A dead server: the transport error must not carry it either.
	dead := newHCClient(testHCToken)
	dead.base = "http://127.0.0.1:1/" + testHCToken
	_, err = dead.listServers(context.Background(), "a=b")
	if err == nil || strings.Contains(err.Error(), testHCToken) {
		t.Errorf("transport error: %v", err)
	}
}

func TestInputsAreValidated(t *testing.T) {
	t.Setenv("BORDO_PUBLIC_HOSTNAME", testHost)
	_, hc := newFakeHC(t)
	_, cf := newFakeTunnelCF(t)
	_, cp := newFakeCPServer(t)
	tl := regionAddMachineTool(cp, cf, hc)
	for _, p := range []map[string]any{
		{"name": "Bad Name"}, {"name": ""}, {"name": "ok", "server_type": "cx23; rm -rf"}, {"name": "ok", "location": "../x"},
	} {
		if _, err := tl.Call(context.Background(), p); err == nil {
			t.Errorf("accepted %v", p)
		}
	}
}

func TestRegionRemoveMachineDeletesOnlyLabelledResources(t *testing.T) {
	t.Setenv("BORDO_PUBLIC_HOSTNAME", testHost)
	fastMachinePolls(t)
	hf, hc := newFakeHC(t)
	_, cf := newFakeTunnelCF(t)
	_, cp := newFakeCPServer(t)
	if _, err := callTool(t, regionAddMachineTool(cp, cf, hc), map[string]any{"name": "us-east"}); err != nil {
		t.Fatal(err)
	}
	// Look-alikes that must survive: another region, another parent, no labels.
	hf.servers = append(hf.servers,
		map[string]any{"id": 900, "name": "other-region", "labels": map[string]any{"managed-by": "bordo-app", "bordo-region": "eu-west", "bordo-parent": testParent}},
		map[string]any{"id": 901, "name": "other-parent", "labels": map[string]any{"managed-by": "bordo-app", "bordo-region": "us-east", "bordo-parent": "bordo-someone-else"}},
		map[string]any{"id": 902, "name": "bordo-agent-example-com-us-east-2", "labels": map[string]any{}},
	)
	out, err := callTool(t, regionRemoveMachineTool(cf, hc), map[string]any{"name": "us-east"})
	if err != nil {
		t.Fatal(err)
	}
	if out["servers_deleted"] != float64(1) || out["firewalls_deleted"] != float64(1) {
		t.Errorf("result %v", out)
	}
	if len(hf.firewalls) != 0 {
		t.Error("firewall not deleted")
	}
	left := map[int]bool{}
	for _, s := range hf.servers {
		left[s["id"].(int)] = true
	}
	for _, id := range []int{1, 900, 901, 902} {
		if !left[id] {
			t.Errorf("server %d was deleted but is not labelled for this region", id)
		}
	}
	// Nothing labelled left: an error, and nothing is deleted.
	n := len(hf.deleted)
	if _, err := callTool(t, regionRemoveMachineTool(cf, hc), map[string]any{"name": "us-east"}); err == nil || len(hf.deleted) != n {
		t.Errorf("err=%v deleted=%v", err, hf.deleted)
	}
	if _, err := regionRemoveMachineTool(cf, newHCClient("")).Call(context.Background(), map[string]any{"name": "us-east"}); err == nil {
		t.Error("no token must be an error")
	}
}

// region_add (the manual path) returns a complete command and opens the fleet route itself, so a
// server whose tunnel predates the route no longer fails the join with the agent's generic 401.
func TestRegionAddFillsInTheControlPlaneURLAndOpensTheFleetRoute(t *testing.T) {
	t.Setenv("BORDO_PUBLIC_HOSTNAME", "")
	cff, cf := newFakeTunnelCF(t)
	_, cp := newFakeCPServer(t)
	out, err := callTool(t, regionAddTool(cp, cf), map[string]any{"name": "eu-central"})
	if err != nil {
		t.Fatal(err)
	}
	cmd, _ := out["join_command"].(string)
	if !strings.Contains(cmd, "BORDO_CP_URL=https://"+testHost) || strings.Contains(cmd, "<") || !strings.Contains(cmd, "BORDO_JOIN_TOKEN=join-token-1") {
		t.Errorf("join command must be complete: %q", cmd)
	}
	if _, has := out["warning"]; has {
		t.Errorf("unexpected warning: %v", out["warning"])
	}
	fi, ai := fleetRuleIndexes(cff.ingress)
	if fi < 0 || fi > ai {
		t.Errorf("fleet route must be installed ahead of the agent rule: %v", cff.ingress)
	}
	ins, _ := out["instructions"].(string)
	if !strings.Contains(ins, "TARGET machine") || !strings.Contains(ins, "code_exec") || strings.Contains(ins, "Replace <") {
		t.Errorf("instructions must say where to run it and not ask to edit it: %q", ins)
	}
	// Idempotent: a second call changes nothing on the tunnel.
	puts := cff.puts
	if _, err := callTool(t, regionAddTool(cp, cf), map[string]any{"name": "eu-central"}); err != nil {
		t.Fatal(err)
	}
	if cff.puts != puts {
		t.Error("the route was written again")
	}
}

func TestRegionAddWithoutCloudflareWarnsButStillReturnsTheCommand(t *testing.T) {
	t.Setenv("BORDO_PUBLIC_HOSTNAME", testHost)
	_, cp := newFakeCPServer(t)
	out, err := callTool(t, regionAddTool(cp, newCFClient("")), map[string]any{"name": "eu-central"})
	if err != nil {
		t.Fatal(err)
	}
	if cmd, _ := out["join_command"].(string); !strings.Contains(cmd, "BORDO_CP_URL=https://"+testHost) {
		t.Errorf("join command: %q", cmd)
	}
	if w, _ := out["warning"].(string); !strings.Contains(w, "could not be checked") {
		t.Errorf("warning = %q", w)
	}
}

func TestRegionAddWithUnknownHostnameSaysSoPlainly(t *testing.T) {
	t.Setenv("BORDO_PUBLIC_HOSTNAME", "")
	_, cp := newFakeCPServer(t)
	out, err := callTool(t, regionAddTool(cp, newCFClient("")), map[string]any{"name": "eu-central"})
	if err != nil {
		t.Fatal(err)
	}
	if _, has := out["join_command"]; has {
		t.Error("no command can be complete without a hostname")
	}
	if w, _ := out["warning"].(string); !strings.Contains(w, "BORDO_PUBLIC_HOSTNAME") {
		t.Errorf("warning = %q", w)
	}
}
