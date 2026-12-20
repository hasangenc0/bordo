package release

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

type fakeEnv struct {
	vals map[string]map[string]string
	err  error
}

func (f fakeEnv) Values(_ context.Context, id string) (map[string]string, error) {
	return f.vals[id], f.err
}

func TestRenderManifestWithoutEnvHasNoSecret(t *testing.T) {
	m, err := renderManifest("p1", "ghcr.io/x/a:1", "rolling", "none", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"envFrom", "kind: Secret", "env-hash"} {
		if strings.Contains(m, bad) {
			t.Errorf("a project without env must not render %q", bad)
		}
	}
}

func TestRenderManifestEnvCarriesValuesInASecret(t *testing.T) {
	env := map[string]string{"DATABASE_URL": "postgres://u:p@h/db?sslmode=require", "bad-name": "x", "S3_BUCKET": "b: \"q\"\n---"}
	m, err := renderManifestEnv("p1", "ghcr.io/x/a:1", "rolling", "none", "", env)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"envFrom:", "secretRef:", "name: " + appLabel("p1") + "-env", "kind: Secret",
		"DATABASE_URL: " + base64.StdEncoding.EncodeToString([]byte(env["DATABASE_URL"])),
		"S3_BUCKET: " + base64.StdEncoding.EncodeToString([]byte(env["S3_BUCKET"])),
		"bordo.io/env-hash",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("manifest lacks %q:\n%s", want, m)
		}
	}
	// Values are only ever base64 in the manifest, and invalid names are dropped.
	if strings.Contains(m, "postgres://") || strings.Contains(m, "bad-name") {
		t.Error("plaintext value or invalid name leaked into the manifest")
	}
	// Every document still carries the label the reconciler selects on.
	for _, doc := range strings.Split(m, "\n---\n") {
		if strings.Contains(doc, "kind: Secret") && !strings.Contains(doc, `bordo.io/managed: "true"`) {
			t.Error("the env Secret must carry the managed label")
		}
	}
}

func TestEnvHashChangesWithValues(t *testing.T) {
	_, h1 := envEntries(map[string]string{"A": "1"})
	_, h2 := envEntries(map[string]string{"A": "2"})
	_, h3 := envEntries(map[string]string{"A": "1"})
	if h1 == h2 || h1 != h3 {
		t.Errorf("hash must follow the values: %s %s %s", h1, h2, h3)
	}
}

func TestDesiredStateEnvRendersPerProjectEnv(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE bordo_releases (
		id TEXT, project_id TEXT, image_tag TEXT, region TEXT,
		strategy TEXT, status TEXT, expose TEXT DEFAULT 'none', expose_host TEXT DEFAULT '',
		updated_at DATETIME);
		INSERT INTO bordo_releases (id, project_id, image_tag, region, strategy, status, updated_at) VALUES
		('1','projA','ghcr.io/x/a:1','eu','rolling','deployed','2026-01-01T00:00:00Z'),
		('2','projB','ghcr.io/x/b:1','eu','rolling','deployed','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	src := fakeEnv{vals: map[string]map[string]string{"projA": {"DATABASE_URL": "postgres://secret"}}}
	ds, _, err := DesiredStateEnv(context.Background(), db, "eu", src)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(ds, "kind: Secret") != 1 || !strings.Contains(ds, appLabel("projA")+"-env") {
		t.Errorf("only projA has env:\n%s", ds)
	}
	if strings.Contains(ds, appLabel("projB")+"-env") {
		t.Error("projB must not reference an env Secret")
	}
	if strings.Contains(ds, "kind: Namespace") {
		t.Error("namespace must still be stripped")
	}
	// A failing source never fails the release.
	ds, _, err = DesiredStateEnv(context.Background(), db, "eu", fakeEnv{err: errors.New("boom")})
	if err != nil || strings.Contains(ds, "kind: Secret") {
		t.Errorf("failing env source: err=%v", err)
	}
}
