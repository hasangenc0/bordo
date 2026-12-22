package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/hasangenc0/bordo/control-plane/internal/fleet"
	"github.com/hasangenc0/bordo/control-plane/internal/ratelimit"
)

func guardedFleetRouter(s *Server) http.Handler {
	s.fleetGuards = newFleetGuards()
	r := chi.NewRouter()
	r.Use(rememberPeer)
	r.Use(middleware.RealIP)
	r.With(s.fleetGuards.guard(fleetJoin)).Post("/fleet/redeem", s.handleFleetRedeem)
	r.With(s.fleetGuards.guard(fleetPoll)).Get("/fleet/desired-state", s.handleFleetDesiredState)
	return r
}

func doFleet(h http.Handler, method, path, body, remote string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = remote
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestClientKeyOnlyTrustsCloudflareHeaderFromPrivatePeers(t *testing.T) {
	mk := func(remote string, hdr map[string]string) string {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = remote
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		req = req.WithContext(context.WithValue(req.Context(), peerKey{}, remote))
		return clientKey(req)
	}
	if got := mk("172.18.0.5:4000", map[string]string{"CF-Connecting-IP": "203.0.113.9"}); got != "ip:203.0.113.9" {
		t.Fatalf("via the tunnel container: %q", got)
	}
	if got := mk("198.51.100.7:4000", map[string]string{"CF-Connecting-IP": "203.0.113.9"}); got != "ip:198.51.100.7" {
		t.Fatalf("a public peer must not pick its own identity: %q", got)
	}
	if got := mk("172.18.0.5:4000", map[string]string{"CF-Connecting-IP": "not-an-ip"}); got != "ip:172.18.0.5" {
		t.Fatalf("garbage header: %q", got)
	}
}

func TestFleetRedeemBadTokensGetBackedOff(t *testing.T) {
	s, _ := newStatusTestServer(t)
	h := guardedFleetRouter(s)
	attacker := map[string]string{"CF-Connecting-IP": "203.0.113.9"}
	// RealIP would trust these headers; the guard must not.
	spoof := map[string]string{"X-Forwarded-For": "1.2.3.4", "X-Real-IP": "5.6.7.8"}
	for i := 0; i < 5; i++ {
		w := doFleet(h, "POST", "/fleet/redeem", `{"token":"x.y"}`, "172.18.0.5:1", attacker)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, w.Code)
		}
		// The join budget (burst 5) is not what stops these: refill so the back-off is isolated.
		s.fleetGuards.join = nilJoinRefill()
	}
	w := doFleet(h, "POST", "/fleet/redeem", `{"token":"x.y"}`, "172.18.0.5:1", attacker)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("6th bad token: %d retry-after=%q", w.Code, w.Header().Get("Retry-After"))
	}
	// Rotating spoofable headers does not help.
	h2 := map[string]string{"CF-Connecting-IP": "203.0.113.9", "X-Forwarded-For": spoof["X-Forwarded-For"], "X-Real-IP": spoof["X-Real-IP"]}
	if w := doFleet(h, "POST", "/fleet/redeem", `{"token":"x.y"}`, "172.18.0.5:2", h2); w.Code != http.StatusTooManyRequests {
		t.Fatalf("spoofed headers escaped the block: %d", w.Code)
	}
	// Another client is unaffected and a valid token still redeems.
	_, secret, err := fleet.New(s.db).MintJoinToken(context.Background(), "eu", 0)
	if err != nil {
		t.Fatal(err)
	}
	ok := doFleet(h, "POST", "/fleet/redeem", `{"token":"`+secret+`"}`, "172.18.0.5:3", map[string]string{"CF-Connecting-IP": "198.51.100.20"})
	if ok.Code != http.StatusOK {
		t.Fatalf("legit node: %d %s", ok.Code, ok.Body.String())
	}
}

func TestFleetJoinBudget(t *testing.T) {
	s, _ := newStatusTestServer(t)
	h := guardedFleetRouter(s)
	hdr := map[string]string{"CF-Connecting-IP": "203.0.113.50"}
	var last int
	for i := 0; i < 6; i++ {
		// Malformed bodies are 400, not auth failures, so only the request budget applies.
		last = doFleet(h, "POST", "/fleet/redeem", `{}`, "172.18.0.5:1", hdr).Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("6th request in a burst of 5 got %d", last)
	}
}

func TestFleetPollingIsGenerous(t *testing.T) {
	s, _ := newStatusTestServer(t)
	h := guardedFleetRouter(s)
	tok, err := fleet.New(s.db).IssueClusterToken(context.Background(), "eu")
	if err != nil {
		t.Fatal(err)
	}
	hdr := map[string]string{"CF-Connecting-IP": "203.0.113.60", "Authorization": "Bearer " + tok}
	for i := 0; i < 60; i++ {
		if w := doFleet(h, "GET", "/fleet/desired-state", "", "172.18.0.5:1", hdr); w.Code == http.StatusTooManyRequests {
			t.Fatalf("polling refused at request %d", i)
		}
	}
}

func TestNilFleetGuardsPassThrough(t *testing.T) {
	var g *fleetGuards
	called := false
	g.guard(fleetJoin)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })).
		ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if !called {
		t.Fatal("a server without guards must still serve")
	}
}

// nilJoinRefill returns a fresh join limiter, standing in for time passing between attempts.
func nilJoinRefill() *ratelimit.Limiter { return ratelimit.New(6, 5, 100) }
