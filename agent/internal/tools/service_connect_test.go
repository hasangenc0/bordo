package tools

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func connectCP(t *testing.T, githubConnected bool, deviceStatus string) *CPClient {
	t.Helper()
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/setup/status":
			if githubConnected {
				_, _ = w.Write([]byte(`{"github_connected":true}`))
			} else {
				_, _ = w.Write([]byte(`{"github_connected":false}`))
			}
		case "/v1/github/device/start":
			_, _ = w.Write([]byte(`{"user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","expires_in":900,"interval":5}`))
		case "/v1/github/device/status":
			_, _ = w.Write([]byte(deviceStatus))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(cp.Close)
	return NewCPClient(cp.URL, "t")
}

func TestServiceConnectStartGivesALinkAndACode(t *testing.T) {
	out, err := serviceConnectTool(connectCP(t, false, "")).Call(context.Background(), map[string]any{"service": "github", "action": "start"})
	if err != nil {
		t.Fatal(err)
	}
	m := out.(map[string]any)
	if m["status"] != "waiting_for_user" || m["code"] != "ABCD-1234" || m["link"] != "https://github.com/login/device" {
		t.Fatalf("unexpected start result: %v", m)
	}
}

func TestServiceConnectCheckSwitchesOnTheAgentsGitHubTools(t *testing.T) {
	var enabled int
	EnableGitHubForAgent = func(context.Context) error { enabled++; return nil }
	t.Cleanup(func() { EnableGitHubForAgent = nil })
	cp := connectCP(t, false, `{"status":"connected","login":"octo"}`)
	out, err := serviceConnectTool(cp).Call(context.Background(), map[string]any{"service": "github", "action": "check"})
	if err != nil {
		t.Fatal(err)
	}
	m := out.(map[string]any)
	if m["status"] != "connected" || m["login"] != "octo" || enabled != 1 {
		t.Fatalf("want connected with the tools switched on once, got %v (enabled %d)", m, enabled)
	}
}

func TestServiceConnectAlreadyConnectedStillSwitchesTheToolsOn(t *testing.T) {
	var enabled int
	EnableGitHubForAgent = func(context.Context) error { enabled++; return nil }
	t.Cleanup(func() { EnableGitHubForAgent = nil })
	out, err := serviceConnectTool(connectCP(t, true, "")).Call(context.Background(), map[string]any{"service": "github", "action": "start"})
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["status"] != "connected" || enabled != 1 {
		t.Fatalf("already connected should report connected and enable the tools: %v (enabled %d)", out, enabled)
	}
}

func TestServiceConnectReportsEachWaitingState(t *testing.T) {
	for status, want := range map[string]string{"pending": "waiting_for_user", "expired": "expired", "denied": "denied", "idle": "not_started"} {
		out, err := serviceConnectTool(connectCP(t, false, `{"status":"`+status+`"}`)).Call(context.Background(), map[string]any{"service": "github", "action": "check"})
		if err != nil {
			t.Fatalf("%s: %v", status, err)
		}
		if got := out.(map[string]any)["status"]; got != want {
			t.Errorf("%s: got %v, want %s", status, got, want)
		}
	}
}

func TestServiceConnectFailureIsNotHiddenAndOtherServicesPointToTheApp(t *testing.T) {
	EnableGitHubForAgent = func(context.Context) error { return errors.New("no mcp") }
	t.Cleanup(func() { EnableGitHubForAgent = nil })
	out, _ := serviceConnectTool(connectCP(t, false, `{"status":"connected","login":"o"}`)).Call(context.Background(), map[string]any{"service": "github", "action": "check"})
	if !strings.Contains(out.(map[string]any)["agent_access"].(string), "failed") {
		t.Fatalf("the failure to enable the tools must be reported: %v", out)
	}
	if _, err := serviceConnectTool(connectCP(t, false, "")).Call(context.Background(), map[string]any{"service": "cloudflare", "action": "start"}); err == nil || !strings.Contains(err.Error(), "Settings") {
		t.Fatalf("another service should point to the app, got %v", err)
	}
}
