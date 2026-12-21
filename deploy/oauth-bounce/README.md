# oauth-bounce

A tiny Cloudflare Worker that turns `https://oauth.pairagent.com/callback?...` into a redirect to `bordo://cloudflare/callback?...`.

Why: the Bordo iOS app signs in to Cloudflare with OAuth, and Cloudflare only accepts `http(s)` redirect URIs, not custom schemes like `bordo://`. This page is the https address Cloudflare redirects to; it forwards the query string (the authorization code) to the app.

It holds no secrets and no state: no storage, no environment variables, nothing logged. Any other path returns 404. The authorization code alone is not enough to get a token because the app uses PKCE.

## Deploy

Needs Node and the [`cf` CLI](https://developers.cloudflare.com/) signed in to the Cloudflare account that owns the domain.

```bash
cd deploy/oauth-bounce
npm install        # installs vite, @cloudflare/vite-plugin and cf (already in package.json)
cf deploy
```

## Use a different domain

Edit `domains` in `cloudflare.config.ts` (it is `oauth.pairagent.com` today) to a hostname in a zone on your account, and redeploy. Then the app's redirect URI (`CloudflareOAuth.redirectURI` in `ios/Bordo/Core/CloudflareOAuth.swift`) and the redirect URI registered for the OAuth client must be the same address. The client id in the app is Bordo's own; for your own domain you would register your own OAuth client with Cloudflare.
