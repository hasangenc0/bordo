package server

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"unicode"
)

// The catalog is the list of MCP servers the app offers with one tap. It is embedded in the binary:
// nothing is fetched at runtime, so a remote party cannot add an entry, and a request names a server
// only by its catalog id.

//go:embed catalog.json
var embeddedCatalog []byte

const maxCatalogToken = 4096

// auth kinds: oauth (the app signs in with the provider), none, token (the user pastes one) and github
// (Bordo's own GitHub login is the bearer; the token object is the manual fallback).
var catalogAuths = map[string]bool{"oauth": true, "none": true, "token": true, "github": true}

// catalogToken says how to ask the user for a token and where to create one.
type catalogToken struct {
	Header      string `json:"header"`
	Prefix      string `json:"prefix"`
	Label       string `json:"label"`
	Placeholder string `json:"placeholder"`
	CreateURL   string `json:"create_url"`
	Help        string `json:"help"`
}

type catalogEntry struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Description string        `json:"description"`
	Category    string        `json:"category"`
	Auth        string        `json:"auth"` // oauth, none, token, github
	URL         string        `json:"url"`
	Token       *catalogToken `json:"token,omitempty"`
}

type catalogFile struct {
	Version int            `json:"version"`
	Entries []catalogEntry `json:"entries"`
}

// testCatalog replaces the embedded entries in tests, so they can point at httptest servers.
// Production code never sets it, and entries are validated the same way either way.
var testCatalog []catalogEntry

var (
	catalogOnce sync.Once
	catalogData []catalogEntry
	catalogErr  error
)

func loadCatalog() ([]catalogEntry, error) {
	if testCatalog != nil {
		return testCatalog, nil
	}
	catalogOnce.Do(func() {
		var f catalogFile
		if err := json.Unmarshal(embeddedCatalog, &f); err != nil {
			catalogErr = fmt.Errorf("catalog.json is not valid: %w", err)
			return
		}
		if err := validateCatalog(f.Entries); err != nil {
			catalogErr = err
			return
		}
		catalogData = f.Entries
	})
	return catalogData, catalogErr
}

// validateCatalog checks the structure of entries. Whether a URL is acceptable to the manual add
// path is checked separately (checkServerURL), because that depends on the running configuration.
func validateCatalog(entries []catalogEntry) error {
	ids, urls := map[string]bool{}, map[string]bool{}
	for _, e := range entries {
		switch {
		case !appNameRe.MatchString(e.ID) || e.ID == "oauth" || e.ID == "catalog":
			return fmt.Errorf("catalog: invalid id %q", e.ID)
		case ids[e.ID]:
			return fmt.Errorf("catalog: duplicate id %q", e.ID)
		case strings.TrimSpace(e.Name) == "" || strings.TrimSpace(e.Description) == "" || strings.TrimSpace(e.Category) == "":
			return fmt.Errorf("catalog: %s needs a name, description and category", e.ID)
		case !catalogAuths[e.Auth]:
			return fmt.Errorf("catalog: %s has unknown auth %q", e.ID, e.Auth)
		case urls[normalizeURL(e.URL)]:
			return fmt.Errorf("catalog: duplicate url for %s", e.ID)
		}
		ids[e.ID], urls[normalizeURL(e.URL)] = true, true
		if e.Auth == "token" || e.Auth == "github" {
			t := e.Token
			if t == nil || t.Header == "" || t.Label == "" || t.Placeholder == "" || t.Help == "" || t.CreateURL == "" {
				return fmt.Errorf("catalog: token entry %s is incomplete", e.ID)
			}
			if !headerNameRe.MatchString(t.Header) || reservedHeaders[strings.ToLower(t.Header)] {
				return fmt.Errorf("catalog: token entry %s has an unusable header name", e.ID)
			}
			if u, err := url.Parse(t.CreateURL); err != nil || u.Scheme != "https" || u.Host == "" {
				return fmt.Errorf("catalog: token entry %s has a create_url that is not https", e.ID)
			}
		} else if e.Token != nil {
			return fmt.Errorf("catalog: %s has token settings but auth %q", e.ID, e.Auth)
		}
	}
	return nil
}

func normalizeURL(u string) string { return strings.TrimRight(strings.ToLower(u), "/") }

// catalogView is an entry as the app sees it, with whether the server is already set up.
type catalogView struct {
	catalogEntry
	Installed bool   `json:"installed"`
	State     string `json:"state,omitempty"`
}

func (i *integrations) catalogList(w http.ResponseWriter, r *http.Request) {
	entries, err := loadCatalog()
	if err != nil {
		i.log.Error("integrations: the catalog is unusable", "reason", err.Error())
		fail(w, http.StatusInternalServerError, "the catalog is unavailable")
		return
	}
	status := i.mcp.Status()
	out := make([]catalogView, 0, len(entries))
	for _, e := range entries {
		v := catalogView{catalogEntry: e}
		for _, st := range status {
			// The name wins over the url: a server added by hand under the same name is the same entry.
			if st.Name == e.ID || (st.URL != "" && normalizeURL(st.URL) == normalizeURL(e.URL)) {
				v.Installed, v.State = true, st.State
				if st.Name == e.ID {
					break
				}
			}
		}
		out = append(out, v)
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].Category != out[b].Category {
			return out[a].Category < out[b].Category
		}
		return strings.ToLower(out[a].Name) < strings.ToLower(out[b].Name)
	})
	writeJSON(w, http.StatusOK, map[string]any{"entries": out})
}

type catalogAddReq struct {
	ID    string `json:"id"`
	Token string `json:"token"`
}

// checkCatalogToken validates a pasted token. It is never echoed back, including in errors.
func checkCatalogToken(t string) (string, error) {
	t = strings.TrimSpace(t)
	if t == "" {
		return "", errors.New("a token is required for this server")
	}
	if len(t) > maxCatalogToken {
		return "", errors.New("the token is too long")
	}
	for _, r := range t {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", errors.New("the token contains spaces or control characters")
		}
	}
	return t, nil
}

func (i *integrations) catalogAdd(w http.ResponseWriter, r *http.Request) {
	var req catalogAddReq
	if !decode(w, r, &req) {
		return
	}
	entries, err := loadCatalog()
	if err != nil {
		i.log.Error("integrations: the catalog is unusable", "reason", err.Error())
		fail(w, http.StatusInternalServerError, "the catalog is unavailable")
		return
	}
	var e *catalogEntry
	for k := range entries {
		if entries[k].ID == req.ID {
			e = &entries[k]
			break
		}
	}
	if e == nil {
		fail(w, http.StatusBadRequest, "unknown catalog entry")
		return
	}
	// The catalog is trusted input, but it goes through the same URL rules as a manual add.
	if err := i.checkServerURL(e.URL); err != nil {
		i.log.Error("integrations: a catalog url is not acceptable", "id", e.ID, "reason", err.Error())
		fail(w, http.StatusInternalServerError, "the catalog entry is unusable")
		return
	}
	spec := addSpec{Name: e.ID, URL: e.URL}
	// A github entry takes a pasted token like a token entry; without one it uses Bordo's GitHub login.
	authKind := e.Auth
	if e.Auth == "github" && strings.TrimSpace(req.Token) != "" {
		authKind = "token"
	}
	switch authKind {
	case "oauth":
		if strings.TrimSpace(req.Token) != "" {
			fail(w, http.StatusBadRequest, "this server signs in with your account, not a token")
			return
		}
		spec.OAuth = &oauthReq{}
	case "none":
		if strings.TrimSpace(req.Token) != "" {
			fail(w, http.StatusBadRequest, "this server does not use a token")
			return
		}
	case "github":
		if i.gh == nil {
			fail(w, http.StatusServiceUnavailable, "GitHub sign-in is not available on this server")
			return
		}
		_, connected, err := i.gh.Token(r.Context())
		switch {
		case err != nil:
			// The reason is not logged: it comes from another service and must never be able to carry a token.
			i.log.Warn("integrations: could not check the GitHub login")
			fail(w, http.StatusBadGateway, "could not check whether GitHub is connected")
			return
		case !connected:
			// The only error with a machine-readable code: the app answers it by running the GitHub sign-in.
			writeJSON(w, http.StatusConflict, map[string]string{"error": "GitHub is not connected yet: connect it first", "code": "github_not_connected"})
			return
		}
		spec.GitHub = true
	case "token":
		tok, err := checkCatalogToken(req.Token)
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		if len(e.Token.Prefix)+len(tok) > 4096 {
			fail(w, http.StatusBadRequest, "the token is too long")
			return
		}
		spec.Headers = map[string]string{e.Token.Header: e.Token.Prefix + tok}
		if err := validateHeaders(spec.Headers); err != nil {
			fail(w, http.StatusBadRequest, "the token cannot be used as a header value")
			return
		}
	}
	v, code, msg := i.addServer(r.Context(), spec)
	if msg != "" {
		fail(w, code, msg)
		return
	}
	i.log.Info("integrations: catalog server added", "server", e.ID, "auth", e.Auth)
	writeJSON(w, http.StatusCreated, v)
}

// enableGitHubForAgent adds the catalog's GitHub server, which signs in with Bordo's own GitHub
// login, exactly as the app's switch does. Already being there is fine. service_connect calls it
// when a sign-in finishes, so the chat agent has its GitHub tools without anyone visiting Settings.
func (s *Server) enableGitHubForAgent(ctx context.Context) error {
	if s.integ == nil {
		return errors.New("integrations are unavailable")
	}
	req := httptest.NewRequest(http.MethodPost, "/integrations/mcp/catalog", strings.NewReader(`{"id":"github"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.integ.catalogAdd(rec, req)
	switch rec.Code {
	case http.StatusOK, http.StatusCreated, http.StatusConflict:
		return nil
	}
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	if e.Error == "" {
		e.Error = fmt.Sprintf("HTTP %d", rec.Code)
	}
	return errors.New(e.Error)
}
