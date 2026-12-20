package secrets

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

// TestDeriveKeyPersistsOnStoreVolume verifies the key is written next to the DB
// (the persistent volume) and is stable across calls — so a container recreate
// does not orphan encrypted data.
func TestDeriveKeyPersistsOnStoreVolume(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BORDO_STORE_PATH", filepath.Join(dir, "bordod.db"))
	t.Setenv("BORDO_SECRET_KEY", "") // ensure env override is off
	t.Setenv("HOME", t.TempDir())    // make sure we are NOT using $HOME

	k1, err := DeriveKey()
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	// The key file must land next to the DB, not in $HOME.
	if _, err := os.Stat(filepath.Join(dir, "secret.key")); err != nil {
		t.Fatalf("expected secret.key next to the DB: %v", err)
	}
	// A second derive (simulating a restart) must return the same key.
	k2, err := DeriveKey()
	if err != nil {
		t.Fatalf("derive again: %v", err)
	}
	if k1 != k2 {
		t.Fatal("key changed across calls — would orphan encrypted data")
	}
}

func TestDeriveKeyEnvOverride(t *testing.T) {
	t.Setenv("BORDO_SECRET_KEY", "a-fixed-passphrase")
	a, err := DeriveKey()
	if err != nil {
		t.Fatal(err)
	}
	b, err := DeriveKey()
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("env-derived key must be deterministic")
	}
}

func TestValuesReturnsDecryptedSecretsOfOneProject(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE bordo_secrets (id TEXT, project_id TEXT, key TEXT, encrypted_value TEXT,
		created_at DATETIME, updated_at DATETIME, UNIQUE(project_id, key))`); err != nil {
		t.Fatal(err)
	}
	s := NewSQLiteStore(db, [32]byte{1})
	ctx := context.Background()
	for _, kv := range [][3]string{{"p1", "A", "one"}, {"p1", "B", "two"}, {"p2", "A", "other"}} {
		if err := s.Set(ctx, kv[0], kv[1], kv[2]); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Values(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["A"] != "one" || got["B"] != "two" {
		t.Errorf("Values(p1) = %v", got)
	}
	// A different key cannot read them: the value is skipped, not returned garbled.
	other := NewSQLiteStore(db, [32]byte{2})
	if got, _ := other.Values(ctx, "p1"); len(got) != 0 {
		t.Errorf("wrong key returned %v", got)
	}
}
