package tools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestConnectionsStatusReportsWithoutSecrets(t *testing.T) {
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/setup/status":
			_, _ = w.Write([]byte(`{"github_connected":true}`))
		case "/v1/regions":
			_, _ = w.Write([]byte(`[{"name":"eu-central","status":"healthy"}]`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer cp.Close()
	t.Setenv("BORDO_PUBLIC_HOSTNAME", "agent.example.com")
	out, err := connectionsStatusTool(NewCPClient(cp.URL, "t"), newCFClient("cf-secret"), newHCClient("")).Call(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	m := out.(map[string]any)
	if m["cloudflare"].(map[string]any)["connected"] != true || m["hetzner"].(map[string]any)["connected"] != false {
		t.Fatalf("wrong connection flags: %v", m)
	}
	if m["github"].(map[string]any)["connected"] != true || m["public_hostname"] != "agent.example.com" {
		t.Fatalf("missing github/hostname: %v", m)
	}
	if strings.Contains(strings.ToLower(toJSON(m)), "cf-secret") {
		t.Fatal("the token leaked into the result")
	}
}

func toJSON(v any) string { return fmt.Sprintf("%v", v) }
