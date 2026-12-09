package api

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"muse-bridge/internal/store"
)

func (s *server) currentKeys() (apiKey, adminKey string) {
	s.keyMu.RLock()
	defer s.keyMu.RUnlock()
	if s.deps.Config == nil {
		return "", ""
	}
	return s.deps.Config.APIKey, s.deps.Config.AdminKey
}

func hasQuerySecret(r *http.Request) bool {
	q := r.URL.Query()
	for _, k := range []string{"key", "api_key", "admin_key", "token"} {
		if q.Get(k) != "" {
			return true
		}
	}
	return false
}

func bearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

func constEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func isLoopbackRemote(remoteAddr string) bool {
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isSecureAdminTransport(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if !isLoopbackRemote(r.RemoteAddr) {
		return false
	}
	if proto := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))); proto == "http" {
		return false
	}
	return true
}

func (s *server) requireAPIAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if hasQuerySecret(r) {
			writeOpenAIError(w, http.StatusUnauthorized, "query parameter authentication is not allowed; use Authorization header", "authentication_error", "invalid_api_key")
			return
		}
		tok := bearerToken(r)
		if tok == "" {
			writeOpenAIError(w, http.StatusUnauthorized, "missing Authorization Bearer API key", "authentication_error", "invalid_api_key")
			return
		}
		apiKey, adminKey := s.currentKeys()
		if !constEqual(tok, apiKey) && !constEqual(tok, adminKey) {
			writeOpenAIError(w, http.StatusUnauthorized, "invalid API key", "authentication_error", "invalid_api_key")
			return
		}
		next(w, r)
	}
}

func (s *server) requireAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if hasQuerySecret(r) {
			writeOpenAIError(w, http.StatusUnauthorized, "query parameter authentication is not allowed; use Authorization or X-Admin-Key header", "authentication_error", "invalid_admin_key")
			return
		}
		if !isSecureAdminTransport(r) {
			writeOpenAIError(w, http.StatusForbidden, "admin endpoints require HTTPS or an encrypted loopback tunnel", "permission_error", "insecure_transport")
			return
		}
		tok := strings.TrimSpace(r.Header.Get("X-Admin-Key"))
		if tok == "" {
			tok = bearerToken(r)
		}
		if tok == "" {
			writeOpenAIError(w, http.StatusUnauthorized, "missing admin key", "authentication_error", "invalid_admin_key")
			return
		}
		_, adminKey := s.currentKeys()
		if !constEqual(tok, adminKey) {
			writeOpenAIError(w, http.StatusForbidden, "invalid admin key", "permission_error", "invalid_admin_key")
			return
		}
		next(w, r)
	}
}

const (
	maxChatBodyBytes  int64 = 16 << 20
	maxSmallBodyBytes int64 = 1 << 20
	maxMultipartBytes int64 = 36 << 20
)

func decodeJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any, invalidMsg string) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request body too large", "invalid_request_error", "payload_too_large")
			return false
		}
		writeOpenAIError(w, http.StatusBadRequest, invalidMsg, "invalid_request_error", "invalid_json")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeOpenAIError(w http.ResponseWriter, status int, msg, errType, code string) {
	var codePtr *string
	if code != "" {
		codePtr = &code
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
			"param":   nil,
			"code":    codePtr,
		},
	})
}

func randomID(prefix string) string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return prefix + "fallback"
	}
	return prefix + hex.EncodeToString(buf[:])
}

func (s *server) appendRequestLog(entry store.RequestLog) {
	if s.deps.Store == nil {
		return
	}
	if entry.ID == "" {
		entry.ID = randomID("req_")
	}
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	}
	_ = s.deps.Store.AppendLog(entry)
}

func truncateStr(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
