package tools

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/vault"
)

// The phone app logs in to Cloudflare with OAuth and can mint a narrow API token for the server. It
// sends that token here (PUT /cloudflare/token), so a server made without one, or whose token was
// declined or revoked, is repaired from the phone with no dashboard step. The token is kept in the
// agent's encrypted vault, keyed by BORDO_TOKEN like the other stored credentials, and is read on
// every call, so no restart is needed.

const (
	cfVaultFile = "cloudflare.vault.enc"
	cfVaultName = "cloudflare"
)

func cfVaultPath() string { return filepath.Join(bordoHomeDir(), cfVaultFile) }

// StoredCloudflareToken returns the token the phone sent, or "" when there is none or it cannot be read.
func StoredCloudflareToken() string {
	secret := os.Getenv("BORDO_TOKEN")
	if secret == "" {
		return ""
	}
	v, err := vault.Open(cfVaultPath(), secret)
	if err != nil {
		return ""
	}
	c, err := v.Get(cfVaultName)
	if err != nil || c == nil {
		return ""
	}
	return strings.TrimSpace(c.Headers["token"])
}

// StoreCloudflareToken checks the token with Cloudflare, then keeps it. An empty token disconnects.
func StoreCloudflareToken(ctx context.Context, token string) error {
	return storeCloudflareToken(ctx, cfAPIBase, token)
}

func storeCloudflareToken(ctx context.Context, apiBase, token string) error {
	secret := os.Getenv("BORDO_TOKEN")
	if secret == "" {
		return errors.New("this server cannot store credentials (no BORDO_TOKEN)")
	}
	v, err := vault.Open(cfVaultPath(), secret)
	if err != nil {
		return err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		if err := v.Delete(cfVaultName); err != nil && !errors.Is(err, vault.ErrNotFound) {
			return err
		}
		return nil
	}
	c := &cfClient{base: apiBase, token: token, hc: &http.Client{Timeout: 20 * time.Second}}
	var st struct {
		Status string `json:"status"`
	}
	if err := c.do(ctx, http.MethodGet, "/user/tokens/verify", nil, &st); err != nil {
		return errors.New("Cloudflare did not accept that token: " + c.scrub(err.Error()))
	}
	if st.Status != "active" {
		return errors.New("that Cloudflare token is not active (status " + st.Status + ")")
	}
	return v.Put(cfVaultName, &vault.Credential{Headers: map[string]string{"token": token}})
}

// CloudflareSource says where the token in use comes from: "phone", "environment" or "".
func CloudflareSource() string {
	if StoredCloudflareToken() != "" {
		return "phone"
	}
	if os.Getenv("CLOUDFLARE_API_TOKEN") != "" {
		return "environment"
	}
	return ""
}

func (c *cfClient) scrub(s string) string {
	if t := c.tok(); t != "" {
		return strings.ReplaceAll(s, t, "[hidden]")
	}
	return s
}
