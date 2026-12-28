package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func fakeCloudflare(t *testing.T, status string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/tokens/verify" || r.Header.Get("Authorization") != "Bearer good-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"message":"Invalid API Token"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"result":{"status":"` + status + `"}}`))
	}))
	t.Cleanup(s.Close)
	return s
}

func TestStoredCloudflareTokenReachesTheClient(t *testing.T) {
	t.Setenv("BORDO_HOME", t.TempDir())
	t.Setenv("BORDO_TOKEN", "agent-secret")
	t.Setenv("CLOUDFLARE_API_TOKEN", "")
	cf := newCFClient("")
	cf.stored = StoredCloudflareToken
	if cf.connected() {
		t.Fatal("connected before any token was stored")
	}
	api := fakeCloudflare(t, "active")
	if err := storeCloudflareToken(context.Background(), api.URL, "good-token"); err != nil {
		t.Fatalf("store: %v", err)
	}
	if !cf.connected() || cf.tok() != "good-token" || CloudflareSource() != "phone" {
		t.Fatalf("stored token not used: connected=%v src=%q", cf.connected(), CloudflareSource())
	}
	// It wins over the environment, so reconnecting repairs a bad environment token.
	cf.token = "old-env-token"
	if cf.tok() != "good-token" {
		t.Fatal("the stored token must win over the environment token")
	}
	// Disconnecting falls back to the environment.
	if err := storeCloudflareToken(context.Background(), api.URL, ""); err != nil {
		t.Fatal(err)
	}
	if cf.tok() != "old-env-token" {
		t.Fatalf("after disconnect want the environment token, got %q", cf.tok())
	}
}

func TestStoreCloudflareTokenRejectsABadToken(t *testing.T) {
	t.Setenv("BORDO_HOME", t.TempDir())
	t.Setenv("BORDO_TOKEN", "agent-secret")
	api := fakeCloudflare(t, "active")
	err := storeCloudflareToken(context.Background(), api.URL, "wrong-token")
	if err == nil || strings.Contains(err.Error(), "wrong-token") {
		t.Fatalf("want a refusal that does not echo the token, got %v", err)
	}
	if StoredCloudflareToken() != "" {
		t.Fatal("a rejected token was stored")
	}
	if err := storeCloudflareToken(context.Background(), fakeCloudflare(t, "expired").URL, "good-token"); err == nil {
		t.Fatal("an inactive token must be refused")
	}
}
