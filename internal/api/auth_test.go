package api_test

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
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
