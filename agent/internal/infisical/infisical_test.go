package infisical

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func fast(t *testing.T) {
	old := retryDelay
	retryDelay = time.Millisecond
	t.Cleanup(func() { retryDelay = old })
}

func TestLoginShapeAndScrubbing(t *testing.T) {
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/auth/universal-auth/login" || r.Method != "POST" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		if got["clientSecret"] != "good-secret-value" {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"message":"bad secret `+got["clientSecret"]+`"}`)
			return
		}
		_, _ = io.WriteString(w, `{"accessToken":"tok-abc"}`)
	}))
	defer srv.Close()
	c := New(srv.URL)
	tok, err := c.Login(context.Background(), "cid", "good-secret-value")
	if err != nil || tok != "tok-abc" || got["clientId"] != "cid" {
		t.Fatalf("%q %v %v", tok, err, got)
	}
	_, err = c.Login(context.Background(), "cid", "wrong-secret-value")
	if err == nil || strings.Contains(err.Error(), "wrong-secret-value") {
		t.Fatalf("the credential must be scrubbed from errors: %v", err)
	}
	if _, err := c.Login(context.Background(), "", "x"); err == nil {
		t.Fatal("empty client id accepted")
	}
}

func TestNamesNeverAsksForValues(t *testing.T) {
	var q map[string][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q = r.URL.Query()
		if r.Header.Get("Authorization") != "Bearer T" {
			w.WriteHeader(401)
			return
		}
		_, _ = io.WriteString(w, `{"secrets":[{"secretKey":"B","secretValue":"v1"},{"secretKey":"A","secretValue":"v2"}]}`)
	}))
	defer srv.Close()
	names, err := New(srv.URL).Names(context.Background(), "T", Scope{ProjectID: "p", Environment: "prod", Path: "/shared"})
	if err != nil || strings.Join(names, ",") != "A,B" {
		t.Fatalf("%v %v", names, err)
	}
	if q["viewSecretValue"][0] != "false" || q["workspaceId"][0] != "p" || q["environment"][0] != "prod" || q["secretPath"][0] != "/shared" {
		t.Fatalf("%v", q)
	}
}

func TestMissingFolderHasNoSecrets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) }))
	defer srv.Close()
	names, err := New(srv.URL).Names(context.Background(), "T", Scope{ProjectID: "p", Environment: "prod", Path: "/x"})
	if err != nil || len(names) != 0 {
		t.Fatalf("%v %v", names, err)
	}
}

func TestHTTPSIsRequiredExceptForLoopback(t *testing.T) {
	for _, bad := range []string{"http://infisical.example.com", "ftp://x", "https://u:p@example.com", "https://example.com/path", "https://example.com?x=1", ""} {
		c := &Client{SiteURL: bad}
		if bad == "" {
			c = New("") // default is the https cloud URL
			if _, err := c.base(); err != nil {
				t.Errorf("default: %v", err)
			}
			continue
		}
		if _, err := c.base(); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, ok := range []string{"https://app.infisical.com", "https://eu.infisical.com/", "http://localhost:8080", "http://127.0.0.1:1"} {
		if _, err := (&Client{SiteURL: ok}).base(); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
}

func TestRetriesServerErrorsOnce(t *testing.T) {
	fast(t)
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		if n == 1 {
			w.WriteHeader(503)
			return
		}
		_, _ = io.WriteString(w, `{"secrets":[]}`)
	}))
	defer srv.Close()
	if _, err := New(srv.URL).Names(context.Background(), "T", Scope{ProjectID: "p", Environment: "e", Path: "/a"}); err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if _, err := New("https://x").Names(context.Background(), "T", Scope{ProjectID: "p", Environment: "e", Path: "a"}); err == nil {
		t.Fatal("a path without a leading slash must be rejected")
	}
}
