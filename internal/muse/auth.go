package muse

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"

	"muse-bridge/internal/store"
)

const (
	// museOrigin is the web origin whose cookies and fingerprint the direct
	// protocol impersonates.
	museOrigin = "https://muse.ai"
	// gatewayHost is the per-VM gateway hostname used for the Noise socket.
	gatewayHost = "hatch.metaaivm.com"
	// defaultUA mirrors the Chrome UA the web client sends.
	defaultUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/153.0.0.0 Safari/537.36"
	// sessionCookieName is the only cookie muse.ai auth requires.
	sessionCookieName = "hatch_sess"
	// authTimeout bounds one bootstrap HTTPS round trip.
	authTimeout = 20 * time.Second
)

// authClient performs the Chrome-fingerprint HTTPS bootstrap against muse.ai.
type authClient struct {
	baseURL   string
	tlsConfig *tls.Config
	client    *http.Client
	st        *store.Store

	mu       sync.Mutex
	hello    utls.ClientHelloID
	dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)
}

func newAuthClient(st *store.Store) *authClient {
	a := &authClient{
		baseURL: museOrigin,
		st:      st,
		hello:   utls.HelloChrome_Auto,
	}
	a.client = &http.Client{Transport: a.transport()}
	return a
}

// dialUTLSHTTP1 dials addr with a Chrome TLS ClientHello whose ALPN extension
// is rewritten to http/1.1 only. Without rewriting the preset ClientHelloSpec,
// utls.HelloChrome_Auto advertises h2 and ignores Config.NextProtos, breaking
// HTTP/1.1 bootstrap requests and WebSocket upgrades against Cloudflare/hatch.
func dialUTLSHTTP1(ctx context.Context, timeout time.Duration, network, addr string, baseTLS *tls.Config, hello utls.ClientHelloID) (net.Conn, error) {
	cfg := utlsConfigFor(baseTLS, addr)
	d := &net.Dialer{Timeout: timeout}
	raw, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}

	var uconn *utls.UConn
	if spec, err := utls.UTLSIdToSpec(hello); err == nil {
		filtered := spec.Extensions[:0]
		sawALPN := false
		for _, ext := range spec.Extensions {
			switch e := ext.(type) {
			case *utls.ALPNExtension:
				e.AlpnProtocols = []string{"http/1.1"}
				filtered = append(filtered, e)
				sawALPN = true
			case *utls.ApplicationSettingsExtension, *utls.ApplicationSettingsExtensionNew:
				// ALPS is valid only with HTTP/2; omit for HTTP/1.1 connections.
				continue
			default:
				filtered = append(filtered, ext)
			}
		}
		if !sawALPN {
			filtered = append(filtered, &utls.ALPNExtension{AlpnProtocols: []string{"http/1.1"}})
		}
		spec.Extensions = filtered
		uconn = utls.UClient(raw, cfg, utls.HelloCustom)
		if err := uconn.ApplyPreset(&spec); err != nil {
			_ = raw.Close()
			return nil, fmt.Errorf("muse: apply utls spec: %w", err)
		}
	} else {
		uconn = utls.UClient(raw, cfg, hello)
	}

	if err := uconn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("muse: chrome tls handshake: %w", err)
	}
	return uconn, nil
}

// transport builds an HTTP/1.1-only transport that dials TLS with a Chrome
// ClientHello. WebSocket upgrades and bootstrap POSTs must not negotiate h2.
func (a *authClient) transport() http.RoundTripper {
	return &http.Transport{
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if a.dialFunc != nil {
				return a.dialFunc(ctx, network, addr)
			}
			return dialUTLSHTTP1(ctx, authTimeout, network, addr, a.tlsConfig, a.hello)
		},
		ForceAttemptHTTP2: false,
		MaxIdleConns:      4,
		IdleConnTimeout:   60 * time.Second,
	}
}

// utlsConfigFor derives the uTLS config for addr. HTTP/1.1 is the only
// offered ALPN protocol: a negotiated h2 connection would break both the
// bootstrap POSTs the web client shapes and the WebSocket upgrade.
func utlsConfigFor(base *tls.Config, addr string) *utls.Config {
	if base == nil {
		base = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	cfg := &utls.Config{
		RootCAs:            base.RootCAs,
		InsecureSkipVerify: base.InsecureSkipVerify,
		MinVersion:         base.MinVersion,
		ServerName:         base.ServerName,
		NextProtos:         []string{"http/1.1"},
	}
	if cfg.ServerName == "" {
		if host, _, err := net.SplitHostPort(addr); err == nil {
			cfg.ServerName = host
		}
	}
	return cfg
}

// hatchHeaders builds the browser-shaped header set used on every bootstrap
// request. The caller supplies the serialized Cookie header.
func hatchHeaders(cookies map[string]string, accessToken string) http.Header {
	h := http.Header{}
	h.Set("User-Agent", defaultUA)
	h.Set("Referer", museOrigin+"/")
	h.Set("Origin", museOrigin)
	h.Set("Sec-Fetch-Site", "same-origin")
	h.Set("Sec-Fetch-Mode", "cors")
	h.Set("Sec-Fetch-Dest", "empty")
	h.Set("Accept", "application/json")
	h.Set("Content-Type", "application/json")
	if c := serializeCookies(cookies); c != "" {
		h.Set("Cookie", c)
	}
	if accessToken != "" {
		h.Set("Authorization", "Bearer "+accessToken)
	}
	return h
}

func serializeCookies(cookies map[string]string) string {
	if len(cookies) == 0 {
		return ""
	}
	parts := make([]string, 0, len(cookies))
	for k, v := range cookies {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, "; ")
}

// do performs one bootstrap request and returns the decoded JSON object plus
// any Set-Cookie rotation keyed by cookie name.
func (a *authClient) do(ctx context.Context, method, path string, cookies map[string]string, accessToken string, body any) (map[string]any, map[string]string, error) {
	var payload []byte
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		payload = raw
	}
	req, err := http.NewRequestWithContext(ctx, method, a.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	req.Header = hatchHeaders(cookies, accessToken)

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("muse: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, nil, fmt.Errorf("muse: %s %s read: %w", method, path, err)
	}

	rotated := map[string]string{}
	for _, c := range resp.Cookies() {
		if c.Value == "" {
			delete(rotated, c.Name)
			continue
		}
		rotated[c.Name] = c.Value
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, rotated, errf(ErrAuthRejected, "%s %s -> %d", method, path, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout {
		return nil, rotated, errf(ErrVMUnavailable, "%s %s -> %d: %s", method, path, resp.StatusCode, truncate(string(raw), 160))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, rotated, fmt.Errorf("muse: %s %s -> %d: %s", method, path, resp.StatusCode, truncate(string(raw), 160))
	}
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) == 0 {
		return out, rotated, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, rotated, fmt.Errorf("muse: %s %s non-JSON body: %s", method, path, truncate(string(raw), 160))
	}
	return out, rotated, nil
}

// session reads /api/session, which reports the assigned VM and rotates the
// session cookie on most calls.
func (a *authClient) session(ctx context.Context, cookies map[string]string) (map[string]any, map[string]string, error) {
	info, rotated, err := a.do(ctx, http.MethodGet, "/api/session", cookies, "", nil)
	if err != nil {
		return nil, rotated, err
	}
	if _, ok := info["vm_id"]; !ok {
		return info, rotated, errf(ErrVMUnavailable, "session reports no vm_id: %s", truncate(mustJSON(info), 160))
	}
	return info, rotated, nil
}

// accessToken exchanges cookies for the short-lived bearer token.
func (a *authClient) accessToken(ctx context.Context, cookies map[string]string) (string, error) {
	info, _, err := a.do(ctx, http.MethodPost, "/api/auth/check", cookies, "", nil)
	if err != nil {
		return "", err
	}
	tok, _ := info["access_token"].(string)
	if tok == "" {
		return "", errf(ErrAuthRejected, "auth/check returned no access_token")
	}
	return tok, nil
}

// hatchToken mints the Noise socket token for the given VM.
func (a *authClient) hatchToken(ctx context.Context, cookies map[string]string, accessToken, vmID string) (string, error) {
	body := map[string]any{
		"vmAddress": "wss://" + vmID + ".metaaivm.com/",
		"vmName":    vmID,
	}
	info, _, err := a.do(ctx, http.MethodPost, "/api/hatch/token", cookies, accessToken, body)
	if err != nil {
		return "", err
	}
	tok, _ := info["token"].(string)
	if tok == "" {
		return "", errf(ErrAuthRejected, "hatch/token returned no token")
	}
	return tok, nil
}

// wake asks muse.ai to start the sleeping VM.
func (a *authClient) wake(ctx context.Context, cookies map[string]string, vmID string) error {
	if vmID == "" {
		return errf(ErrVMUnavailable, "wake requested without a vm id")
	}
	tok, err := a.accessToken(ctx, cookies)
	if err != nil {
		return err
	}
	_, _, err = a.do(ctx, http.MethodPost, "/api/hatch/vm/wake", cookies, tok,
		map[string]any{"vm_id": vmID, "retry_count": 0})
	return err
}

// NoiseSocketURL builds the authenticated gateway socket URL.
func NoiseSocketURL(vmID, hatchToken string) string {
	return fmt.Sprintf("wss://%s/v1/noise?vm_id=%s&auth_token=%s",
		gatewayHost, url.QueryEscape(vmID), url.QueryEscape(hatchToken))
}

// ParseCookiesInput accepts the cookie shapes the dashboard and extension
// send: a raw `Cookie:` header string, a `{"cookies":{...}}` wrapper, a flat
// name/value object, or an EditThisCookie JSON array. A missing or empty
// hatch_sess is an auth rejection because no other cookie authenticates.
func ParseCookiesInput(raw json.RawMessage) (map[string]string, map[string]int64, error) {
	return parseCookiesInputDepth(raw, 0)
}

func parseCookiesInputDepth(raw json.RawMessage, depth int) (map[string]string, map[string]int64, error) {
	if depth > 4 {
		return nil, nil, errf(ErrAuthRejected, "cookie wrapper nested too deeply")
	}
	cookies := map[string]string{}
	expires := map[string]int64{}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil, errf(ErrAuthRejected, "no cookies supplied")
	}

	var asString string
	if err := json.Unmarshal(trimmed, &asString); err == nil {
		parseCookieHeader(asString, cookies)
	} else if trimmed[0] == '[' {
		var rows []struct {
			Name           string  `json:"name"`
			Value          string  `json:"value"`
			ExpirationDate float64 `json:"expirationDate"`
		}
		if err := json.Unmarshal(trimmed, &rows); err != nil {
			return nil, nil, fmt.Errorf("muse: cookie array: %w", err)
		}
		for _, r := range rows {
			if r.Name == "" || r.Value == "" {
				continue
			}
			cookies[r.Name] = r.Value
			if r.ExpirationDate > 0 {
				expires[r.Name] = int64(r.ExpirationDate)
			}
		}
	} else {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil, nil, fmt.Errorf("muse: cookie object: %w", err)
		}
		if nested, ok := obj["cookies"]; ok {
			nestedCookies, nestedExpires, err := parseCookiesInputDepth(nested, depth+1)
			if err != nil {
				return nil, nil, err
			}
			if nestedExpires == nil {
				nestedExpires = map[string]int64{}
			}
			if exp, hasExp := obj["expires"]; hasExp {
				_ = json.Unmarshal(exp, &nestedExpires)
			}
			if len(nestedExpires) == 0 {
				nestedExpires = nil
			}
			return nestedCookies, nestedExpires, nil
		}
		for k, v := range obj {
			if k == "expires" || k == "expirationDate" {
				continue
			}
			var val string
			if err := json.Unmarshal(v, &val); err != nil {
				continue
			}
			if val == "" {
				continue
			}
			cookies[k] = val
		}
		if exp, ok := obj["expires"]; ok {
			_ = json.Unmarshal(exp, &expires)
		}
	}

	if cookies[sessionCookieName] == "" {
		return nil, nil, errf(ErrAuthRejected, "cookies missing %s", sessionCookieName)
	}
	if len(expires) == 0 {
		expires = nil
	}
	return cookies, expires, nil
}

// parseCookieHeader splits a `Cookie:` header (with or without the prefix).
func parseCookieHeader(raw string, out map[string]string) {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "Cookie:")
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" || !strings.Contains(part, "=") {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "" || v == "" {
			continue
		}
		out[k] = v
	}
}

func mustJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
