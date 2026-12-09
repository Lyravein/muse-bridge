package api_test

import (
	"bytes"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAuth_RejectsQueryKey(t *testing.T) {
	env := newTestEnv(t)

	// Query-param key on admin endpoint must be rejected with 401.
	rec := env.doJSON(http.MethodGet, "/admin/logs?key="+env.cfg.AdminKey, nil, nil, false)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("query key expected 401, got %d: %s", rec.Code, rec.Body.String())
	}

	// Admin Bearer over loopback returns 200.
	rec = env.doJSON(http.MethodGet, "/admin/logs", nil, map[string]string{
		"Authorization": "Bearer " + env.cfg.AdminKey,
	}, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin bearer over loopback expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// API key passes /v1/* and is rejected (403/401) on /admin/*.
	rec = env.doJSON(http.MethodGet, "/v1/models", nil, map[string]string{
		"Authorization": "Bearer " + env.cfg.APIKey,
	}, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("api key /v1/models expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = env.doJSON(http.MethodGet, "/admin/logs", nil, map[string]string{
		"Authorization": "Bearer " + env.cfg.APIKey,
	}, false)
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Fatalf("api key on /admin/logs expected 401/403, got %d", rec.Code)
	}
}

func TestAuth_AdminRejectsRemoteCleartextHTTP(t *testing.T) {
	env := newTestEnv(t)

	// Non-loopback cleartext HTTP with valid X-Admin-Key -> 403.
	req := httptest.NewRequest(http.MethodGet, "/admin/logs", nil)
	req.RemoteAddr = "192.168.1.50:54321"
	req.Header.Set("X-Admin-Key", env.cfg.AdminKey)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("remote cleartext HTTP expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Loopback proxy downgraded with X-Forwarded-Proto: http -> 403.
	req = httptest.NewRequest(http.MethodGet, "/admin/logs", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("X-Admin-Key", env.cfg.AdminKey)
	req.Header.Set("X-Forwarded-Proto", "http")
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("loopback X-Forwarded-Proto: http expected 403, got %d", rec.Code)
	}

	// Active TLS (non-loopback client ok when r.TLS != nil) -> 200.
	req = httptest.NewRequest(http.MethodGet, "/admin/logs", nil)
	req.RemoteAddr = "192.168.1.50:54321"
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("X-Admin-Key", env.cfg.AdminKey)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("TLS request expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Loopback with X-Forwarded-Proto: https -> 200.
	req = httptest.NewRequest(http.MethodGet, "/admin/logs", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("X-Admin-Key", env.cfg.AdminKey)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("loopback https proxy expected 200, got %d", rec.Code)
	}
}

func TestSecurityHeaders_AppliedAcrossRoutes(t *testing.T) {
	env := newTestEnv(t)

	// Base routes get nosniff, DENY framing, and no-referrer.
	rec := env.doJSON(http.MethodGet, "/healthz", nil, nil, false)
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing X-Content-Type-Options on /healthz: %q", rec.Header().Get("X-Content-Type-Options"))
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing X-Frame-Options on /healthz: %q", rec.Header().Get("X-Frame-Options"))
	}
	if rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing Referrer-Policy on /healthz: %q", rec.Header().Get("Referrer-Policy"))
	}

	// Dashboard gets strict self-only CSP.
	req := httptest.NewRequest(http.MethodGet, "/dashboard/", nil)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("unexpected dashboard CSP: %q", csp)
	}

	// Media serving gets sandboxed CSP.
	item, err := env.media.Save([]byte("\x89PNG\r\n\x1a\n"), "image/png")
	if err != nil {
		t.Fatalf("Save media: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/media/"+item.Name, nil)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	mediaCSP := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(mediaCSP, "default-src 'none'") || !strings.Contains(mediaCSP, "sandbox") {
		t.Fatalf("unexpected media CSP: %q", mediaCSP)
	}
}

func TestBodySizeLimits_RejectOversizedJSONWith413(t *testing.T) {
	env := newTestEnv(t)
	oversized := bytes.Repeat([]byte("a"), (1<<20)+1024)
	payload := append(append([]byte(`{"prompt":"`), oversized...), []byte(`"}`)...)

	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader(payload))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer "+env.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "payload_too_large") {
		t.Fatalf("/v1/images/generations oversized expected 413 payload_too_large, got %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/admin/account/cookies", bytes.NewReader(payload))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("X-Admin-Key", env.cfg.AdminKey)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "payload_too_large") {
		t.Fatalf("/admin/account/cookies oversized expected 413 payload_too_large, got %d: %s", rec.Code, rec.Body.String())
	}
}
