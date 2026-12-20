package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

const (
	neonAPIBase    = "https://console.neon.tech/api/v2"
	neonMissingKey = "Neon (the Postgres provider) is not connected yet. Create an API key at console.neon.tech/app/settings/api-keys, " +
		"then store it with: bordo secrets set NEON_API_KEY, and restart the agent"
	r2WritePermission = "Workers R2 Storage Bucket Item Write"
)

// neonClient is a minimal Neon API client. The key never leaves this struct.
type neonClient struct {
	base string
	key  string
	hc   *http.Client
}

func newNeonClient(key string) *neonClient {
	return &neonClient{base: neonAPIBase, key: key, hc: &http.Client{Timeout: 30 * time.Second}}
}

func (n *neonClient) do(ctx context.Context, method, path string, body, out any) (int, error) {
	if n.key == "" {
		return 0, errors.New(neonMissingKey)
	}
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, n.base+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+n.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := n.hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("could not reach Neon: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		// Only Neon's own error message is relayed, never the body: a success body can hold a credential.
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &e)
		msg := e.Message
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			msg += " (check the NEON_API_KEY)"
		}
		return resp.StatusCode, fmt.Errorf("Neon: %s", msg)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, errors.New("Neon answered with something unexpected")
		}
	}
	return resp.StatusCode, nil
}

func (n *neonClient) projectExists(ctx context.Context, name string) (bool, error) {
	var res struct {
		Projects []struct {
			Name string `json:"name"`
		} `json:"projects"`
	}
	if _, err := n.do(ctx, http.MethodGet, "/projects?limit=100&search="+url.QueryEscape(name), nil, &res); err != nil {
		return false, err
	}
	for _, p := range res.Projects {
		if p.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// createProject makes a Neon project and returns its id and the connection string of its default
// database. The branch, role and database Neon creates with it are the app's.
func (n *neonClient) createProject(ctx context.Context, name string) (id, uri string, err error) {
	body := map[string]any{"project": map[string]any{"name": name}}
	if r := os.Getenv("NEON_REGION_ID"); r != "" {
		body["project"].(map[string]any)["region_id"] = r
	}
	var res struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
		ConnectionURIs []struct {
			URI string `json:"connection_uri"`
		} `json:"connection_uris"`
	}
	if _, err := n.do(ctx, http.MethodPost, "/projects", body, &res); err != nil {
		return "", "", err
	}
	if res.Project.ID == "" || len(res.ConnectionURIs) == 0 || res.ConnectionURIs[0].URI == "" {
		return "", "", errors.New("Neon created the project but returned no connection string")
	}
	return res.Project.ID, res.ConnectionURIs[0].URI, nil
}

func (n *neonClient) deleteProject(ctx context.Context, id string) error {
	code, err := n.do(ctx, http.MethodDelete, "/projects/"+url.PathEscape(id), nil, nil)
	if err != nil && code != http.StatusNotFound {
		return err
	}
	return nil
}

// accountID is the Cloudflare account R2 lives in: CLOUDFLARE_ACCOUNT_ID, or the token's only account.
func (c *cfClient) accountID(ctx context.Context) (string, error) {
	if id := os.Getenv("CLOUDFLARE_ACCOUNT_ID"); id != "" {
		return id, nil
	}
	var accts []struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, http.MethodGet, "/accounts", nil, &accts); err != nil {
		return "", err
	}
	switch len(accts) {
	case 1:
		return accts[0].ID, nil
	case 0:
		return "", errors.New("the Cloudflare token cannot see any account")
	}
	return "", errors.New("the Cloudflare token sees several accounts: set CLOUDFLARE_ACCOUNT_ID to the one that should hold the storage")
}

// bucketKeys mints S3 credentials for one bucket: an account API token limited to that bucket's
// objects. R2's S3 API takes the token id as the access key id and the SHA-256 of the token value as
// the secret access key.
func (c *cfClient) bucketKeys(ctx context.Context, account, bucket string) (keyID, secret string, err error) {
	var groups []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := c.do(ctx, http.MethodGet, "/accounts/"+account+"/tokens/permission_groups", nil, &groups); err != nil {
		return "", "", err
	}
	group := ""
	for _, g := range groups {
		if g.Name == r2WritePermission {
			group = g.ID
		}
	}
	if group == "" {
		return "", "", fmt.Errorf("Cloudflare has no %q permission for this account: is R2 enabled?", r2WritePermission)
	}
	var tok struct {
		ID    string `json:"id"`
		Value string `json:"value"`
	}
	err = c.do(ctx, http.MethodPost, "/accounts/"+account+"/tokens", map[string]any{
		"name": "bordo-" + bucket,
		"policies": []any{map[string]any{
			"effect":            "allow",
			"resources":         map[string]any{"com.cloudflare.edge.r2.bucket." + account + "_default_" + bucket: "*"},
			"permission_groups": []any{map[string]any{"id": group}},
		}},
	}, &tok)
	if err != nil {
		return "", "", err
	}
	if tok.ID == "" || tok.Value == "" {
		return "", "", errors.New("Cloudflare created the access token but returned no value")
	}
	sum := sha256.Sum256([]byte(tok.Value))
	return tok.ID, hex.EncodeToString(sum[:]), nil
}
