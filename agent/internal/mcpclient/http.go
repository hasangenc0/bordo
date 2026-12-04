package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"time"
)

const maxHTTPBody = 16 << 20

var errSessionExpired = errors.New("mcp session expired")

// blockedIP reports addresses an untrusted HTTP server must not resolve to: this machine, private
// and link-local networks (cloud metadata), CGNAT/tailnet ranges.
func blockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1]&0xC0 == 64 { // 100.64.0.0/10
		return true
	}
	return false
}

func newHTTPClient(trusted bool) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if !trusted {
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if blockedIP(net.ParseIP(host)) {
				return fmt.Errorf("refusing to connect to non-public address %s (set \"trusted\": true on the server to allow it)", host)
			}
			return nil
		}
	}
	return &http.Client{Transport: &http.Transport{
		Proxy:               nil, // a proxy would dial on our behalf and skip the address check
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        4,
		IdleConnTimeout:     60 * time.Second,
	}}
}

// httpTransport is the MCP streamable HTTP transport: each message is a POST whose response is a
// JSON body or an SSE stream carrying the reply (and possibly server requests and notifications).
type httpTransport struct {
	url     string
	headers map[string]string
	auth    TokenSource
	hc      *http.Client
	handler func([]byte)

	mu      sync.Mutex
	session string
	proto   string
}

func newHTTPTransport(cfg ServerConfig, handler func([]byte)) *httpTransport {
	return &httpTransport{url: cfg.URL, headers: cfg.Headers, auth: cfg.Auth, hc: newHTTPClient(cfg.Trusted), handler: handler}
}

func (t *httpTransport) inlineResponse() bool { return true }

func (t *httpTransport) setProtocol(v string) {
	t.mu.Lock()
	t.proto = v
	t.mu.Unlock()
}

// request builds one HTTP request and returns the bearer token it carries ("" when none), so a 401
// can tell the token source which token was rejected.
func (t *httpTransport) request(ctx context.Context, method string, body []byte) (*http.Request, string, error) {
	req, err := http.NewRequestWithContext(ctx, method, t.url, bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	var token string
	if t.auth != nil {
		tok, err := t.auth.Token(ctx)
		switch {
		case err == nil && tok != "":
			token = tok
			req.Header.Set("Authorization", "Bearer "+tok)
		case err != nil && !errors.Is(err, ErrNeedsAuth):
			return nil, "", err
		}
		// With no token the request goes out unauthenticated, so the server's 401 challenge tells us
		// where to sign in.
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	t.mu.Lock()
	if t.session != "" {
		req.Header.Set("Mcp-Session-Id", t.session)
	}
	if t.proto != "" {
		req.Header.Set("MCP-Protocol-Version", t.proto)
	}
	t.mu.Unlock()
	return req, token, nil
}

func (t *httpTransport) send(ctx context.Context, msg []byte) error {
	for attempt := 0; ; attempt++ {
		req, token, err := t.request(ctx, http.MethodPost, msg)
		if err != nil {
			return err
		}
		resp, err := t.hc.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusUnauthorized {
			challenge := challengeFrom(resp.Header)
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			if t.auth != nil && token != "" && attempt == 0 {
				// The token may have expired between the check and the call: renew it once.
				t.auth.Invalidate(token)
				continue
			}
			return challenge
		}
		err = t.handle(resp)
		resp.Body.Close()
		return err
	}
}

// handle processes a non-401 response.
func (t *httpTransport) handle(resp *http.Response) error {
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		t.mu.Lock()
		t.session = sid
		t.mu.Unlock()
	}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	if resp.StatusCode == http.StatusNotFound {
		t.mu.Lock()
		had := t.session != ""
		t.mu.Unlock()
		if had {
			return errSessionExpired
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mt == "text/event-stream" {
		return t.readSSE(resp.Body)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBody))
	if err != nil {
		return err
	}
	t.handler(data)
	return nil
}

func (t *httpTransport) readSSE(r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxHTTPBody)
	var data []string
	flush := func() {
		if len(data) > 0 {
			t.handler([]byte(strings.Join(data, "\n")))
			data = nil
		}
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	flush()
	return sc.Err()
}

func (t *httpTransport) close() {
	t.mu.Lock()
	sid := t.session
	t.mu.Unlock()
	if sid == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if req, _, err := t.request(ctx, http.MethodDelete, nil); err == nil {
		if resp, err := t.hc.Do(req); err == nil {
			resp.Body.Close()
		}
	}
	t.hc.CloseIdleConnections()
}
