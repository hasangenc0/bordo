package release

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const dg = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func goodManifest() map[string]any {
	imgs := map[string]any{}
	for _, c := range Components {
		imgs[c.Key] = map[string]any{"image": c.Repository, "tag": "v1.4.0", "digest": dg}
	}
	return map[string]any{"schema": 1, "version": "v1.4.0", "min_supervisor": "v1.0.0", "images": imgs}
}

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestParseGood(t *testing.T) {
	m, err := Parse(marshal(t, goodManifest()))
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "v1.4.0" || len(m.Images) != 5 {
		t.Fatalf("%+v", m)
	}
	if got := m.Images["bordod"].Ref(); got != "ghcr.io/hasangenc0/bordod:v1.4.0@"+dg {
		t.Errorf("ref %s", got)
	}
	// Digest is optional.
	g := goodManifest()
	g["images"].(map[string]any)["agent"] = map[string]any{"image": ImagePrefix + "bordo-agent", "tag": "v1.4.0"}
	m, err = Parse(marshal(t, g))
	if err != nil || m.Images["agent"].Ref() != "ghcr.io/hasangenc0/bordo-agent:v1.4.0" {
		t.Fatalf("%v %+v", err, m)
	}
}

func TestParseRejectsBadManifests(t *testing.T) {
	mut := func(f func(g map[string]any)) []byte {
		g := goodManifest()
		f(g)
		return marshal(t, g)
	}
	img := func(g map[string]any, k string, v map[string]any) { g["images"].(map[string]any)[k] = v }
	cases := map[string][]byte{
		"not json":      []byte("<html>"),
		"empty":         nil,
		"future schema": mut(func(g map[string]any) { g["schema"] = 2 }),
		"no schema":     mut(func(g map[string]any) { delete(g, "schema") }),
		"bad version":   mut(func(g map[string]any) { g["version"] = "latest" }),
		"prerelease":    mut(func(g map[string]any) { g["version"] = "v1.4.0-rc.1" }),
		"bad min":       mut(func(g map[string]any) { g["min_supervisor"] = "" }),
		"missing agent": mut(func(g map[string]any) { delete(g["images"].(map[string]any), "agent") }),
		"unknown comp":  mut(func(g map[string]any) { img(g, "evil", map[string]any{"image": ImagePrefix + "x", "tag": "1"}) }),
		"foreign image": mut(func(g map[string]any) { img(g, "agent", map[string]any{"image": "docker.io/evil/agent", "tag": "v1"}) }),
		"prefix trick": mut(func(g map[string]any) {
			img(g, "agent", map[string]any{"image": "ghcr.io/hasangenc0evil/bordo-agent", "tag": "v1"})
		}),
		"registry in path": mut(func(g map[string]any) { img(g, "agent", map[string]any{"image": ImagePrefix + "../evil", "tag": "v1"}) }),
		"swapped repo":     mut(func(g map[string]any) { img(g, "agent", map[string]any{"image": ImagePrefix + "bordod", "tag": "v1"}) }),
		"uppercase repo": mut(func(g map[string]any) {
			img(g, "agent", map[string]any{"image": ImagePrefix + "Bordo-Agent", "tag": "v1"})
		}),
		"tag with at": mut(func(g map[string]any) {
			img(g, "agent", map[string]any{"image": ImagePrefix + "bordo-agent", "tag": "v1@sha256:abc"})
		}),
		"empty tag": mut(func(g map[string]any) {
			img(g, "agent", map[string]any{"image": ImagePrefix + "bordo-agent", "tag": ""})
		}),
		"bad digest": mut(func(g map[string]any) {
			img(g, "agent", map[string]any{"image": ImagePrefix + "bordo-agent", "tag": "v1", "digest": "sha256:zz"})
		}),
		"huge": []byte(strings.Repeat(" ", maxManifestBytes+1)),
	}
	for name, raw := range cases {
		if _, err := Parse(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestVersionCompare(t *testing.T) {
	order := []string{"0.9.0", "1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "v1.0.0", "1.0.1", "1.2.0", "v1.10.0", "2.0.0"}
	for i := range order {
		for j := range order {
			got, err := CompareVersions(order[i], order[j])
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if err != nil || got != want {
				t.Errorf("Compare(%s,%s)=%d,%v want %d", order[i], order[j], got, err, want)
			}
		}
	}
	for _, bad := range []string{"", "v1", "1.2", "1.2.x", "01.2.3", "latest", "1.2.3.4"} {
		if _, err := ParseVersion(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	if c, _ := CompareVersions("1.2.3+build5", "1.2.3"); c != 0 {
		t.Error("build metadata must be ignored")
	}
}

func TestFetch(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redir" {
			http.Redirect(w, r, "/m.json", http.StatusFound)
			return
		}
		w.Write(marshal(t, goodManifest()))
	}))
	defer ok.Close()
	if _, err := Fetch(context.Background(), ok.Client(), ok.URL+"/redir"); err != nil {
		t.Fatal(err)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", 500) }))
	defer bad.Close()
	if _, err := Fetch(context.Background(), bad.Client(), bad.URL); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("%v", err)
	}
	junk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"schema":1}`)) }))
	defer junk.Close()
	if _, err := Fetch(context.Background(), junk.Client(), junk.URL); err == nil {
		t.Fatal("a bad manifest must not be accepted")
	}
}

func TestClientRefusesForeignRedirects(t *testing.T) {
	c := NewClient()
	for _, u := range []string{"http://github.com/x", "https://evil.example/x", "https://githubusercontent.com.evil.example/x"} {
		req, _ := http.NewRequest("GET", u, nil)
		if err := c.CheckRedirect(req, nil); err == nil {
			t.Errorf("redirect to %s allowed", u)
		}
	}
	for _, u := range []string{"https://github.com/x", "https://objects.githubusercontent.com/x"} {
		req, _ := http.NewRequest("GET", u, nil)
		if err := c.CheckRedirect(req, nil); err != nil {
			t.Errorf("redirect to %s refused: %v", u, err)
		}
	}
}
