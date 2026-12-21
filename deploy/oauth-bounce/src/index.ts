// Static bounce: Cloudflare redirects here (https), we forward the query
// string to the app's custom scheme. Holds no secrets and no state.
export default {
  async fetch(req: Request): Promise<Response> {
    const u = new URL(req.url);
    if (u.pathname !== "/callback") return new Response("Not found", { status: 404 });
    const target = "bordo://cloudflare/callback" + u.search;
    const html = `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>Returning to Bordo</title><body style="font:16px system-ui;text-align:center;padding:3rem">
<p>Returning to Bordo…</p><p><a id="a" href="#">Open Bordo</a></p>
<script>var t=${JSON.stringify(target)};document.getElementById("a").href=t;location.replace(t);</script>`;
    return new Response(html, {
      headers: {
        "content-type": "text/html; charset=utf-8",
        "cache-control": "no-store",
        "referrer-policy": "no-referrer",
        "content-security-policy": "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'",
      },
    });
  },
};
