package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// Permission group ids, verified against the live API. GET /user/tokens/permission-groups is not
// routable for OAuth tokens, so they are constants rather than looked up by name.
const (
	permDNSWrite            = "4755a26eedb94da69e1066d98aa820be" // DNS Write
	permZoneRead            = "c8fed203ed3043cba015a93ad1616f1f" // Zone Read
	permTunnelWrite         = "c07321b023e944ff818fec44d8203567" // Cloudflare Tunnel Write
	permAccountSettingsRead = "c1fde68c7bcc44588cbb6ddbc16d6480" // Account Settings Read
)

// ErrSensitiveScopeMissing means the token may not create API tokens (HTTP 403); callers can fall back
// to asking the user for a token.
var ErrSensitiveScopeMissing = errors.New("cloudflare: the token cannot create API tokens (missing user-api-tokens.write)")

// MintNarrowToken creates a user-owned API token with DNS Write and Zone Read on one zone only. The
// value is shown by Cloudflare once; keep it secret. Account-owned token creation is not used because
// it is refused for OAuth tokens.
func (c *Client) MintNarrowToken(ctx context.Context, zoneID, name string) (value, id string, err error) {
	if zoneID == "" || name == "" {
		return "", "", errors.New("cloudflare: zone id and token name are required")
	}
	return c.createToken(ctx, name, []map[string]any{zonePolicy(zoneID)})
}

// MintAgentToken creates the user-owned API token the agent keeps on the server to publish apps on
// domains: on one zone, DNS Write and Zone Read; on the account, Cloudflare Tunnel Write and Account
// Settings Read. Like MintNarrowToken it is a user token (an OAuth token cannot create account-owned
// ones) and the value is shown once by Cloudflare.
func (c *Client) MintAgentToken(ctx context.Context, accountID, zoneID, name string) (value, id string, err error) {
	if accountID == "" || zoneID == "" || name == "" {
		return "", "", errors.New("cloudflare: account id, zone id and token name are required")
	}
	return c.createToken(ctx, name, []map[string]any{
		zonePolicy(zoneID),
		{
			"effect":    "allow",
			"resources": map[string]string{"com.cloudflare.api.account." + accountID: "*"},
			"permission_groups": []map[string]string{
				{"id": permTunnelWrite},
				{"id": permAccountSettingsRead},
			},
		},
	})
}

func zonePolicy(zoneID string) map[string]any {
	return map[string]any{
		"effect":    "allow",
		"resources": map[string]string{"com.cloudflare.api.account.zone." + zoneID: "*"},
		"permission_groups": []map[string]string{
			{"id": permDNSWrite},
			{"id": permZoneRead},
		},
	}
}

func (c *Client) createToken(ctx context.Context, name string, policies []map[string]any) (value, id string, err error) {
	body := map[string]any{"name": name, "policies": policies}
	var out struct {
		ID    string `json:"id"`
		Value string `json:"value"`
	}
	if _, err = c.do(ctx, http.MethodPost, "/user/tokens", body, &out); err != nil {
		if IsPermission(err) {
			return "", "", fmt.Errorf("%w: %w", ErrSensitiveScopeMissing, err)
		}
		return "", "", err
	}
	if out.Value == "" || out.ID == "" {
		return "", "", errors.New("cloudflare: token created but the response had no value")
	}
	return out.Value, out.ID, nil
}

// RevokeToken deletes a user token by id. A token that is already gone is not an error.
func (c *Client) RevokeToken(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("cloudflare: token id is required")
	}
	_, err := c.do(ctx, http.MethodDelete, "/user/tokens/"+id, nil, nil)
	if err != nil && !IsNotFound(err) {
		if IsPermission(err) {
			return fmt.Errorf("%w: %w", ErrSensitiveScopeMissing, err)
		}
		return err
	}
	return nil
}
