package main

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"muse-bridge/internal/config"
)

func TestBuildRuntime_WiresAllModulesAndRoutes(t *testing.T) {
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	rt, err := buildRuntime(cfg)
	if err != nil {
		t.Fatalf("buildRuntime: %v", err)
	}
	defer rt.Close()

	// Healthz works without auth.
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	rt.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz expected 200, got %d", rec.Code)
	}

	// Dashboard HTML is embedded and served.
	req = httptest.NewRequest(http.MethodGet, "/dashboard/", nil)
	rec = httptest.NewRecorder()
	rt.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("muse-bridge Console")) {
		t.Fatalf("/dashboard/ expected 200 dashboard HTML, got %d", rec.Code)
	}

	// Extension ZIP is served to authenticated loopback admin requests.
	req = httptest.NewRequest(http.MethodGet, "/admin/extension.zip", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("X-Admin-Key", cfg.AdminKey)
	rec = httptest.NewRecorder()
	rt.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/admin/extension.zip expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len())); err != nil {
		t.Fatalf("invalid extension zip: %v", err)
	}
}
