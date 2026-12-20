package cmd

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPairPrintsCodeAndDeepLink(t *testing.T) {
	var gotAuth, gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotMethod, gotPath = r.Header.Get("Authorization"), r.Method, r.URL.Path
		w.Write([]byte(`{"code":"K7M2Q9XP","expires_at":"` + time.Now().Add(10*time.Minute).UTC().Format(time.RFC3339) + `"}`))
	}))
	defer srv.Close()

	var out bytes.Buffer
	if err := runPair(&out, srv.Client(), srv.URL, "agent-secret", "https://agent.example.com/"); err != nil {
		t.Fatal(err)
	}
	if gotMethod != "POST" || gotPath != "/pair/start" || gotAuth != "Bearer agent-secret" {
		t.Fatalf("request: %s %s %s", gotMethod, gotPath, gotAuth)
	}
	s := out.String()
	if !strings.Contains(s, "K7M2Q9XP") || strings.Contains(s, "agent-secret") {
		t.Fatalf("output:\n%s", s)
	}
	link := "bordo://pair?code=K7M2Q9XP&host=" + url.QueryEscape("https://agent.example.com")
	if !strings.Contains(s, link) {
		t.Fatalf("want link %s in:\n%s", link, s)
	}
	if strings.Contains(s, "cannot reach") {
		t.Fatal("warned about a public host")
	}
}

func TestPairWarnsAboutLocalHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":"K7M2Q9XP","expires_at":"2099-01-01T00:00:00Z"}`))
	}))
	defer srv.Close()
	var out bytes.Buffer
	if err := runPair(&out, srv.Client(), srv.URL, "", "http://localhost:7402"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "--host") {
		t.Fatalf("no warning:\n%s", out.String())
	}
}

func TestPairErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{401, `{"error":"unauthorized"}`, "agent_token"},
		{503, `{"error":"pairing unavailable"}`, "pairing unavailable"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			w.Write([]byte(tc.body))
		}))
		err := runPair(&bytes.Buffer{}, srv.Client(), srv.URL, "t", "https://h")
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("status %d: err = %v", tc.status, err)
		}
	}
}
