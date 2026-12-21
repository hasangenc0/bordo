package hetzner

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

var ctx = context.Background()

func spec() Spec {
	return Spec{Name: "bordo-1", ServerType: "cx23", Image: "ubuntu-24.04", Location: "fsn1", UserData: "#cloud-config\n"}
}

func TestFirewallHasNoInboundRulesByDefault(t *testing.T) {
	f, c := newFake(t, "tok")
	if _, _, err := c.Ensure(ctx, spec()); err != nil {
		t.Fatal(err)
	}
	rules, _ := f.lastFWBody["rules"].([]any)
	if rules == nil || len(rules) != 0 {
		t.Fatalf("rules must be an explicit empty list, got %#v", f.lastFWBody["rules"])
	}
	for _, fw := range f.firewalls {
		for _, r := range fw.Rules {
			if r.Direction == "in" {
				t.Fatalf("default firewall has an inbound rule: %+v", r)
			}
		}
	}
}

func TestAllowSSHAddsOnlyPort22(t *testing.T) {
	f, c := newFake(t, "tok")
	s := spec()
	s.AllowSSH = true
	if _, _, err := c.Ensure(ctx, s); err != nil {
		t.Fatal(err)
	}
	for _, fw := range f.firewalls {
		if len(fw.Rules) != 1 || fw.Rules[0].Direction != "in" || fw.Rules[0].Protocol != "tcp" || fw.Rules[0].Port != "22" {
			t.Fatalf("rules: %+v", fw.Rules)
		}
	}
}

func TestServerCreatedWithFirewallLabelsAndUserData(t *testing.T) {
	f, c := newFake(t, "tok")
	srv, created, err := c.Ensure(ctx, spec())
	if err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	b := f.lastServerBody
	if len(b.Firewalls) != 1 || f.firewalls[b.Firewalls[0].Firewall] == nil {
		t.Fatal("server not created with the firewall attached")
	}
	if b.Labels[LabelManagedBy] != ManagedByValue || !srv.Managed() {
		t.Fatalf("labels: %v", b.Labels)
	}
	if b.UserData != "#cloud-config\n" || b.ServerType != "cx23" || b.Location != "fsn1" || !b.StartAfterCreate {
		t.Fatalf("body: %+v", b)
	}
}

func TestEnsureIsIdempotent(t *testing.T) {
	f, c := newFake(t, "tok")
	first, _, _ := c.Ensure(ctx, spec())
	second, created, err := c.Ensure(ctx, spec())
	if err != nil || created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if first.ID != second.ID || len(f.servers) != 1 || len(f.firewalls) != 1 {
		t.Fatalf("duplicate resources: %d servers %d firewalls", len(f.servers), len(f.firewalls))
	}
	if f.countExact("POST /servers") != 1 || f.countExact("POST /firewalls") != 1 {
		t.Fatalf("requests: %v", f.requests)
	}
}

func TestEnsureConvergesFirewallRules(t *testing.T) {
	f, c := newFake(t, "tok")
	c.Ensure(ctx, spec())
	s := spec()
	s.AllowSSH = true
	if _, _, err := c.Ensure(ctx, s); err != nil {
		t.Fatal(err)
	}
	for _, fw := range f.firewalls {
		if len(fw.Rules) != 1 {
			t.Fatalf("rules did not converge: %+v", fw.Rules)
		}
	}
}

func TestEnsureRefusesForeignServerName(t *testing.T) {
	f, c := newFake(t, "tok")
	f.servers[7] = &Server{ID: 7, Name: "bordo-1", Labels: map[string]string{}}
	if _, _, err := c.Ensure(ctx, spec()); err == nil || !strings.Contains(err.Error(), "not managed") {
		t.Fatalf("err = %v", err)
	}
	if f.count("POST") != 0 {
		t.Fatal("created something despite the clash")
	}
}

func TestDestroyRefusesUnlabeledServer(t *testing.T) {
	f, c := newFake(t, "tok")
	f.servers[7] = &Server{ID: 7, Name: "prod-db", Labels: map[string]string{"env": "prod"}}
	asked := false
	err := c.Destroy(ctx, "prod-db", func(Server) bool { asked = true; return true }, time.Millisecond)
	if !errors.Is(err, ErrNotManaged) {
		t.Fatalf("err = %v", err)
	}
	if asked || f.count("DELETE") != 0 || len(f.servers) != 1 {
		t.Fatal("unlabeled server was touched or the user was asked to confirm")
	}
}

func TestDestroyConfirmationAborts(t *testing.T) {
	f, c := newFake(t, "tok")
	c.Ensure(ctx, spec())
	if err := c.Destroy(ctx, "bordo-1", func(Server) bool { return false }, time.Millisecond); err == nil {
		t.Fatal("declined confirmation did not abort")
	}
	if f.count("DELETE") != 0 {
		t.Fatal("deleted despite declining")
	}
}

func TestDestroyDeletesServerAndFirewallWithRetry(t *testing.T) {
	f, c := newFake(t, "tok")
	c.Ensure(ctx, spec())
	f.fwDeleteBusy = 2
	if err := c.Destroy(ctx, "bordo-1", func(Server) bool { return true }, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if len(f.servers) != 0 || len(f.firewalls) != 0 {
		t.Fatalf("left behind: %d servers %d firewalls", len(f.servers), len(f.firewalls))
	}
}

func TestDestroyLeavesForeignFirewallAlone(t *testing.T) {
	f, c := newFake(t, "tok")
	c.Ensure(ctx, spec())
	for _, fw := range f.firewalls {
		fw.Labels = map[string]string{} // someone relabeled it
	}
	if err := c.Destroy(ctx, "bordo-1", func(Server) bool { return true }, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if len(f.firewalls) != 1 {
		t.Fatal("deleted a firewall that is not ours")
	}
}

func TestDestroyUnknownServer(t *testing.T) {
	_, c := newFake(t, "tok")
	if err := c.Destroy(ctx, "ghost", nil, time.Millisecond); err == nil {
		t.Fatal("expected an error")
	}
}

func TestWaitRunning(t *testing.T) {
	f, c := newFake(t, "tok")
	f.runAfterGets = 2
	srv, _, _ := c.Ensure(ctx, spec())
	got, err := c.WaitRunning(ctx, srv.ID, time.Millisecond)
	if err != nil || got.Status != "running" {
		t.Fatalf("%+v %v", got, err)
	}
	if f.count("GET /servers/") != 3 {
		t.Fatalf("polled %d times", f.count("GET /servers/"))
	}
}

func TestWaitRunningHonoursContext(t *testing.T) {
	f, c := newFake(t, "tok")
	f.runAfterGets = 1 << 30
	srv, _, _ := c.Ensure(ctx, spec())
	cctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if _, err := c.WaitRunning(cctx, srv.ID, 5*time.Millisecond); err == nil {
		t.Fatal("expected timeout")
	}
}

func TestErrorsNeverContainToken(t *testing.T) {
	_, c := newFake(t, "right-token")
	bad := New("SECRET-WRONG-TOKEN")
	bad.BaseURL = c.BaseURL
	_, err := bad.GetServerByName(ctx, "x")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 401 {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "SECRET-WRONG-TOKEN") {
		t.Fatal("token in error text")
	}
	// A transport failure must not leak it either.
	dead := New("SECRET-WRONG-TOKEN")
	dead.BaseURL = "http://127.0.0.1:1"
	if _, err := dead.GetServerByName(ctx, "x"); err == nil || strings.Contains(err.Error(), "SECRET-WRONG-TOKEN") {
		t.Fatalf("err = %v", err)
	}
}

func TestCreateServerBodyJSON(t *testing.T) {
	b, _ := json.Marshal(CreateServerReq{Name: "n", ServerType: "t", Image: "i"})
	if strings.Contains(string(b), "user_data") || strings.Contains(string(b), "ssh_keys") {
		t.Fatalf("empty optional fields sent: %s", b)
	}
}

func TestManagedAcceptsServersCreatedByTheApp(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{{ManagedByValue, true}, {ManagedByAppValue, true}, {"someone-else", false}, {"", false}} {
		l := map[string]string{LabelManagedBy: tc.value}
		if got := (Server{Labels: l}).Managed(); got != tc.want {
			t.Errorf("Server %q: got %v, want %v", tc.value, got, tc.want)
		}
		if got := (Firewall{Labels: l}).Managed(); got != tc.want {
			t.Errorf("Firewall %q: got %v, want %v", tc.value, got, tc.want)
		}
	}
}
