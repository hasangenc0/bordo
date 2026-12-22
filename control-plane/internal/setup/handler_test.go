package setup

import (
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	"github.com/hasangenc0/bordo/control-plane/internal/settings"
	"github.com/hasangenc0/bordo/control-plane/internal/store"
)

func newHandler(t *testing.T) (*Handler, *settings.Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bordod.db")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	st, err := settings.New(db, path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := New(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return h, st
}

func post(t *testing.T, h *Handler, body string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.HandleSetup(rec, req)
	return rec.Code
}

func TestSetupAnthropicStoresNoDeepSeekKey(t *testing.T) {
	for name, key := range map[string]string{
		"no key":             "",
		"legacy placeholder": LegacyAnthropicPlaceholder,
		"stray key":          "sk-something",
	} {
		t.Run(name, func(t *testing.T) {
			h, st := newHandler(t)
			body := `{"setup_token":"` + h.SetupToken() + `","llm_provider":"anthropic","deepseek_api_key":"` + key + `","base_url":"https://x"}`
			if code := post(t, h, body); code != http.StatusOK {
				t.Fatalf("status %d, want 200", code)
			}
			if v, ok, _ := st.Get(settings.KeyDeepSeekKey); ok || v != "" {
				t.Fatalf("a DeepSeek key was stored for an Anthropic setup: %q", v)
			}
			if ok, _ := st.IsConfigured(); !ok {
				t.Fatal("setup did not complete")
			}
		})
	}
}

// An older CLI sends only the placeholder, with no llm_provider.
func TestSetupLegacyPlaceholderIsNeverStored(t *testing.T) {
	h, st := newHandler(t)
	body := `{"setup_token":"` + h.SetupToken() + `","deepseek_api_key":"` + LegacyAnthropicPlaceholder + `","base_url":"https://x"}`
	if code := post(t, h, body); code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}
	if _, ok, _ := st.Get(settings.KeyDeepSeekKey); ok {
		t.Fatal("the placeholder was stored as a DeepSeek key")
	}
}

func TestSetupDeepSeekStillNeedsAKey(t *testing.T) {
	h, _ := newHandler(t)
	for _, p := range []string{"", `"llm_provider":"deepseek",`} {
		if code := post(t, h, `{"setup_token":"`+h.SetupToken()+`",`+p+`"base_url":"https://x"}`); code != http.StatusBadRequest {
			t.Fatalf("status %d, want 400 for %q", code, p)
		}
	}
	h2, st := newHandler(t)
	if code := post(t, h2, `{"setup_token":"`+h2.SetupToken()+`","llm_provider":"deepseek","deepseek_api_key":"sk-real","base_url":"https://x"}`); code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}
	if v, _, _ := st.Get(settings.KeyDeepSeekKey); v != "sk-real" {
		t.Fatalf("deepseek key = %q", v)
	}
}

func TestSetupRejectsUnknownProvider(t *testing.T) {
	h, _ := newHandler(t)
	if code := post(t, h, `{"setup_token":"`+h.SetupToken()+`","llm_provider":"openai","deepseek_api_key":"k","base_url":"https://x"}`); code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", code)
	}
}
