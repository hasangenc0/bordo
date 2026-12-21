package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/hasangenc0/bordo/agent/internal/pairing"
)

const legacy = "legacy-agent-token"

func pairServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	p, err := pairing.New(filepath.Join(t.TempDir(), "d.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{pair: p, logger: newLogger("error")}
	r := chi.NewRouter()
	r.Use(s.authMiddleware(legacy))
	s.pairRoutes(r)
	r.Get("/secret", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	return s, r
}

func do(h http.Handler, method, path, bearer, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = "203.0.113.5:4000"
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func pairDevice(t *testing.T, h http.Handler, name string) (id, token string) {
	t.Helper()
	rec := do(h, "POST", "/pair/start", legacy, "")
	if rec.Code != 200 {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	var st struct{ Code string }
	json.Unmarshal(rec.Body.Bytes(), &st)
	rec = do(h, "POST", "/pair/complete", "", `{"code":"`+st.Code+`","device_name":"`+name+`"}`)
	if rec.Code != 200 {
		t.Fatalf("complete: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		DeviceID string `json:"device_id"`
		Token    string
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	return out.DeviceID, out.Token
}

func TestPairStartNeedsAuth(t *testing.T) {
	_, h := pairServer(t)
	if rec := do(h, "POST", "/pair/start", "", ""); rec.Code != 401 {
		t.Fatalf("anonymous start: %d", rec.Code)
	}
	if rec := do(h, "GET", "/devices", "", ""); rec.Code != 401 {
		t.Fatalf("anonymous list: %d", rec.Code)
	}
	if rec := do(h, "DELETE", "/devices/x", "", ""); rec.Code != 401 {
		t.Fatalf("anonymous revoke: %d", rec.Code)
	}
}

func TestMiddlewareLegacyDeviceAndRevoked(t *testing.T) {
	_, h := pairServer(t)
	id, tok := pairDevice(t, h, "iPhone")

	if rec := do(h, "GET", "/secret", legacy, ""); rec.Code != 200 {
		t.Fatalf("legacy token: %d", rec.Code)
	}
	if rec := do(h, "GET", "/secret", tok, ""); rec.Code != 200 {
		t.Fatalf("device token: %d", rec.Code)
	}
	// The websocket path passes the token as a query parameter.
	req := httptest.NewRequest("GET", "/secret?token="+tok, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("device token via query: %d", rec.Code)
	}
	if rec := do(h, "GET", "/secret", "bdv_wrong", ""); rec.Code != 401 {
		t.Fatalf("unknown device token: %d", rec.Code)
	}

	if rec := do(h, "DELETE", "/devices/"+id, legacy, ""); rec.Code != 200 {
		t.Fatalf("revoke: %d", rec.Code)
	}
	if rec := do(h, "GET", "/secret", tok, ""); rec.Code != 401 {
		t.Fatalf("revoked token still accepted: %d", rec.Code)
	}
	if rec := do(h, "GET", "/secret", legacy, ""); rec.Code != 200 {
		t.Fatalf("legacy token broken by revoke: %d", rec.Code)
	}
	if rec := do(h, "DELETE", "/devices/"+id, legacy, ""); rec.Code != 404 {
		t.Fatalf("second revoke: %d", rec.Code)
	}
}

func TestPairCompleteIsOpenButCodeGated(t *testing.T) {
	_, h := pairServer(t)
	rec := do(h, "POST", "/pair/complete", "", `{"code":"AAAAAAAA","device_name":"x"}`)
	if rec.Code != 401 || strings.Contains(rec.Body.String(), "bdv_") {
		t.Fatalf("bad code: %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, "POST", "/pair/complete", "", `not json`); rec.Code != 400 {
		t.Fatalf("bad body: %d", rec.Code)
	}
}

func TestPairCompleteRateLimited(t *testing.T) {
	_, h := pairServer(t)
	var got429 bool
	for i := 0; i < 6; i++ {
		rec := do(h, "POST", "/pair/complete", "", `{"code":"AAAAAAAA"}`)
		if rec.Code == 429 {
			got429 = true
			if rec.Header().Get("Retry-After") == "" {
				t.Fatal("no Retry-After")
			}
		}
	}
	if !got429 {
		t.Fatal("repeated bad guesses were never throttled")
	}
}

func TestPairCodeSingleUseOverHTTP(t *testing.T) {
	_, h := pairServer(t)
	rec := do(h, "POST", "/pair/start", legacy, "")
	var st struct{ Code string }
	json.Unmarshal(rec.Body.Bytes(), &st)
	body := `{"code":"` + st.Code + `","device_name":"a"}`
	if rec := do(h, "POST", "/pair/complete", "", body); rec.Code != 200 {
		t.Fatalf("first: %d", rec.Code)
	}
	if rec := do(h, "POST", "/pair/complete", "", body); rec.Code != 401 {
		t.Fatalf("reuse: %d", rec.Code)
	}
}

func TestDevicesListNeverLeaksTokens(t *testing.T) {
	_, h := pairServer(t)
	_, tok := pairDevice(t, h, "iPhone")
	rec := do(h, "GET", "/devices", tok, "") // a paired device may list devices
	if rec.Code != 200 {
		t.Fatalf("list: %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, tok) || strings.Contains(body, "token") {
		t.Fatalf("list leaks token material: %s", body)
	}
	var out struct {
		Devices []map[string]any `json:"devices"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if len(out.Devices) != 1 || out.Devices[0]["name"] != "iPhone" || out.Devices[0]["created"] == nil {
		t.Fatalf("unexpected list: %s", body)
	}
}

func TestPairingCodeNotLogged(t *testing.T) {
	var buf strings.Builder
	s, h := pairServer(t)
	s.logger = newTextLogger(&buf)
	rec := do(h, "POST", "/pair/start", legacy, "")
	var st struct{ Code string }
	json.Unmarshal(rec.Body.Bytes(), &st)
	do(h, "POST", "/pair/complete", "", `{"code":"`+st.Code+`","device_name":"p"}`)
	do(h, "POST", "/pair/complete", "", `{"code":"ZZZZZZZZ"}`)
	if strings.Contains(buf.String(), st.Code) || strings.Contains(buf.String(), "ZZZZZZZZ") {
		t.Fatalf("a code appears in the logs: %s", buf.String())
	}
}

func TestClientIPPrefersCloudflareHeader(t *testing.T) {
	req := httptest.NewRequest("POST", "/", nil)
	req.RemoteAddr = "172.18.0.2:9999"
	if got := clientIP(req); got != "172.18.0.2" {
		t.Fatalf("got %q", got)
	}
	req.Header.Set("CF-Connecting-IP", "198.51.100.7")
	if got := clientIP(req); got != "198.51.100.7" {
		t.Fatalf("got %q", got)
	}
}

func TestBootstrapHashSeed(t *testing.T) {
	t.Setenv("BORDO_PAIR_BOOTSTRAP_HASH", pairing.HashCode("ABCD2345"))
	t.Setenv("BORDO_HOME", t.TempDir())
	s := &Server{logger: newLogger("error"), home: t.TempDir()}
	s.initPairing()
	if _, tok, err := s.pair.Complete("1.1.1.1", "ABCD2345", "p"); err != nil || tok == "" {
		t.Fatalf("bootstrap code rejected: %v", err)
	}
}

// A 16-character seeded code pairs through /pair/complete's manager, burns after use, and a restart
// (the hash is still in the environment) does not bring it back once a device is paired.
func TestBootstrapHashSixteenCharsBurnsAcrossRestart(t *testing.T) {
	const code = "ABCDEFGHJKMNPQRS"
	t.Setenv("BORDO_PAIR_BOOTSTRAP_HASH", pairing.HashCode(code))
	home := t.TempDir()
	s := &Server{logger: newLogger("error"), home: home}
	s.initPairing()
	if _, tok, err := s.pair.Complete("1.1.1.1", code, "p"); err != nil || tok == "" {
		t.Fatalf("16-char bootstrap code rejected: %v", err)
	}
	s2 := &Server{logger: newLogger("error"), home: home} // agent restarted, same env
	s2.initPairing()
	if _, _, err := s2.pair.Complete("1.1.1.1", code, "p"); err == nil {
		t.Fatal("burned bootstrap code came back after a restart")
	}
}

func newTextLogger(w *strings.Builder) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}
