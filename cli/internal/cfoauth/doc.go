// Package cfoauth implements Cloudflare's OAuth 2.0 authorization-code flow with PKCE for a
// public client (no client secret).
//
// Flow:
//
//  1. NewPKCE and NewState produce the code verifier/challenge and the anti-CSRF state.
//  2. Endpoints.BuildAuthURL builds the https://dash.cloudflare.com/oauth2/auth URL the user opens.
//  3. Cloudflare redirects to https://oauth.pairagent.com/callback?code=...&state=... Cloudflare
//     does not accept custom-scheme redirects, so that https "bounce page" forwards the browser to
//     the app's custom scheme (bordo://cloudflare/callback?...). ParseCallback accepts either
//     URL form, checks the state in constant time and surfaces ?error=/error_description=.
//  4. Endpoints.Exchange trades the code plus verifier for a Token; Endpoints.Refresh renews it.
//  5. Source hands out a valid access token, refreshing within 60s of expiry, and reports
//     rotated tokens through OnRotate so the caller can persist them.
//
// The user may switch off sensitive scopes (user-api-tokens.write) on the consent screen; the
// granted list comes back in the callback and token response, so check Token.HasScope.
//
// Tokens never print: String, GoString and fmt verbs yield "<redacted>", and MarshalJSON emits a
// redacted placeholder. Use Token.Export / StoredToken to persist deliberately.
package cfoauth
