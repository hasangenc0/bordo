package server

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/hasangenc0/bordo/control-plane/internal/ratelimit"
)

// The node-facing /fleet endpoints are reachable through the public Cloudflare tunnel and are gated
// only by a token. fleetGuards adds a per-client request budget and a back-off after repeated bad
// tokens, so the endpoints cannot be hammered or their tokens guessed at speed. Tokens themselves
// are 256-bit, single-use (join) or revocable (cluster) and compared in constant time.

type fleetClass int

const (
	// fleetJoin covers redeem and register: a node does each once, so the budget is small.
	fleetJoin fleetClass = iota
	// fleetPoll covers desired-state and status: reconcilers poll about every 30 seconds, and
	// several nodes can share one address.
	fleetPoll
)

const fleetGuardMaxClients = 10000

type fleetGuards struct {
	join    *ratelimit.Limiter
	poll    *ratelimit.Limiter
	backoff *ratelimit.Backoff
}

func newFleetGuards() *fleetGuards {
	return &fleetGuards{
		join:    ratelimit.New(6, 5, fleetGuardMaxClients),
		poll:    ratelimit.New(120, 60, fleetGuardMaxClients),
		backoff: ratelimit.NewBackoff(5, 30*time.Second, 15*time.Minute, fleetGuardMaxClients),
	}
}

type peerKey struct{}

// rememberPeer records the real network peer before middleware.RealIP rewrites RemoteAddr from
// client-controlled headers.
func rememberPeer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), peerKey{}, r.RemoteAddr)))
	})
}

// clientKey names the client a request counts against. CF-Connecting-IP is believed only when the
// request really arrived from a private address (the cloudflared container on the Docker network);
// a connection from anywhere else is keyed by its own address, so the header cannot be used to
// dodge the limits or to blame someone else.
func clientKey(r *http.Request) string {
	remote, _ := r.Context().Value(peerKey{}).(string)
	if remote == "" {
		remote = r.RemoteAddr
	}
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return "peer:" + host
	}
	peer = peer.Unmap()
	if peer.IsPrivate() || peer.IsLoopback() || peer.IsLinkLocalUnicast() {
		if c, err := netip.ParseAddr(r.Header.Get("CF-Connecting-IP")); err == nil {
			return "ip:" + c.Unmap().String()
		}
	}
	return "ip:" + peer.String()
}

// fleetGuard wraps a /fleet handler. A nil receiver passes requests through unchanged.
func (g *fleetGuards) guard(class fleetClass) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if g == nil {
			return next
		}
		lim := g.join
		if class == fleetPoll {
			lim = g.poll
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := clientKey(r)
			if blocked, wait := g.backoff.Blocked(key); blocked {
				tooMany(w, wait)
				return
			}
			if ok, wait := lim.Allow(key); !ok {
				tooMany(w, wait)
				return
			}
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, r)
			switch st := ww.Status(); {
			case st == http.StatusUnauthorized:
				g.backoff.Fail(key)
			case st >= 200 && st < 300:
				g.backoff.Succeed(key)
			}
		})
	}
}

func tooMany(w http.ResponseWriter, wait time.Duration) {
	secs := int(wait.Seconds()) + 1
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many requests"})
}
