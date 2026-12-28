package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCloudflareStatusAndEmptyToken(t *testing.T) {
	t.Setenv("BORDO_HOME", t.TempDir())
	t.Setenv("BORDO_TOKEN", "agent-secret")
	t.Setenv("CLOUDFLARE_API_TOKEN", "")
	s := &Server{}

	rec := httptest.NewRecorder()
	s.handleCloudflareStatus(rec, httptest.NewRequest(http.MethodGet, "/cloudflare/status", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"connected":false`) {
		t.Fatalf("status: %d %s", rec.Code, rec.Body)
	}

	rec = httptest.NewRecorder()
	s.handleCloudflareToken(rec, httptest.NewRequest(http.MethodPut, "/cloudflare/token", strings.NewReader(`{"token":""}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("an empty token must be refused, got %d", rec.Code)
	}
}
