// Package api provides the OpenAI-compatible HTTP endpoints, media serving,
// admin REST endpoints, and static dashboard/extension serving for muse-bridge.
package api

import (
	"io/fs"
	"net/http"
	"strings"
	"sync"

	"muse-bridge/internal/config"
	"muse-bridge/internal/media"
	"muse-bridge/internal/muse"
	"muse-bridge/internal/session"
	"muse-bridge/internal/store"
)

// ServerDeps groups all external collaborators required by the HTTP layer.
type ServerDeps struct {
	Config       *config.Config
	Store        *store.Store
	Client       muse.Client
	Sessions     *session.Manager
	Media        *media.Manager
	DashboardFS  fs.FS
	ExtensionZip []byte
}

// server holds the wired dependencies and synchronizes live key rotation.
type server struct {
	deps  ServerDeps
	keyMu sync.RWMutex
}

// NewHandler constructs the Go 1.22+ HTTP router for OpenAI, media, admin, and
// dashboard traffic.
func NewHandler(deps ServerDeps) http.Handler {
	s := &server{deps: deps}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)

	mux.HandleFunc("GET /v1/models", s.requireAPIAuth(s.handleModels))
	mux.HandleFunc("POST /v1/chat/completions", s.requireAPIAuth(s.handleChatCompletions))
	mux.HandleFunc("POST /v1/responses", s.requireAPIAuth(s.handleResponses))
	mux.HandleFunc("POST /v1/images/generations", s.requireAPIAuth(s.handleImagesGenerations))
	mux.HandleFunc("POST /v1/images/edits", s.requireAPIAuth(s.handleImagesEdits))
	mux.HandleFunc("GET /v1/media/{name}", s.handleMediaServe)

	mux.HandleFunc("GET /admin/account/status", s.requireAdminAuth(s.handleAdminAccountStatus))
	mux.HandleFunc("POST /admin/account/cookies", s.requireAdminAuth(s.handleAdminCookies))
	mux.HandleFunc("POST /admin/account/wake", s.requireAdminAuth(s.handleAdminWake))
	mux.HandleFunc("POST /admin/account/test", s.requireAdminAuth(s.handleAdminTest))
	mux.HandleFunc("GET /admin/sessions", s.requireAdminAuth(s.handleAdminSessionsList))
	mux.HandleFunc("DELETE /admin/sessions/{id}", s.requireAdminAuth(s.handleAdminSessionsDelete))
	mux.HandleFunc("GET /admin/logs", s.requireAdminAuth(s.handleAdminLogs))
	mux.HandleFunc("GET /admin/media", s.requireAdminAuth(s.handleAdminMediaList))
	mux.HandleFunc("DELETE /admin/media/{name}", s.requireAdminAuth(s.handleAdminMediaDelete))
	mux.HandleFunc("POST /admin/keys/rotate", s.requireAdminAuth(s.handleAdminKeysRotate))
	mux.HandleFunc("GET /admin/extension.zip", s.requireAdminAuth(s.handleAdminExtensionZip))

	if deps.DashboardFS != nil {
		fileServer := http.FileServer(http.FS(deps.DashboardFS))
		mux.Handle("GET /dashboard/", http.StripPrefix("/dashboard/", fileServer))
		mux.HandleFunc("GET /dashboard", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/dashboard/", http.StatusMovedPermanently)
		})
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/dashboard/", http.StatusFound)
	})

	return withSecurityHeaders(mux)
}

const (
	dashboardCSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; connect-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'; form-action 'self'"
	mediaCSP     = "default-src 'none'; img-src 'self'; sandbox"
)

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		switch {
		case r.URL.Path == "/dashboard" || strings.HasPrefix(r.URL.Path, "/dashboard/"):
			h.Set("Content-Security-Policy", dashboardCSP)
		case strings.HasPrefix(r.URL.Path, "/v1/media/"):
			h.Set("Content-Security-Policy", mediaCSP)
		}
		next.ServeHTTP(w, r)
	})
}
