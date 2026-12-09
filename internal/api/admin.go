package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"muse-bridge/internal/config"
	"muse-bridge/internal/media"
	"muse-bridge/internal/muse"
	"muse-bridge/internal/session"
)

func (s *server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	snap := s.deps.Client.Status()
	status := http.StatusOK
	ready := snap.HasCookies
	if !ready {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{
		"ready":          ready,
		"connected":      snap.Connected,
		"vm_state":       snap.VMState,
		"session_status": snap.SessionStatus,
	})
}

func (s *server) handleModels(w http.ResponseWriter, _ *http.Request) {
	specs := config.AllModels()
	data := make([]map[string]any, len(specs))
	for i, m := range specs {
		data[i] = map[string]any{
			"id":          m.ID,
			"object":      "model",
			"created":     1700000000,
			"owned_by":    "muse-bridge",
			"mode":        m.Mode,
			"description": m.Description,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

func (s *server) handleAdminAccountStatus(w http.ResponseWriter, _ *http.Request) {
	snap := s.deps.Client.Status()
	apiKey, _ := s.currentKeys()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":        snap,
		"api_key":       apiKey,
		"models":        config.AllModels(),
		"session_count": len(s.deps.Sessions.List()),
	})
}

func (s *server) handleAdminCookies(w http.ResponseWriter, r *http.Request) {
	var raw json.RawMessage
	if !decodeJSONBody(w, r, maxSmallBodyBytes, &raw, "invalid JSON cookie payload") {
		return
	}
	var envelope struct {
		Source string `json:"source"`
	}
	_ = json.Unmarshal(raw, &envelope)
	fromExt := strings.EqualFold(strings.TrimSpace(envelope.Source), "extension")

	cookies, expires, err := muse.ParseCookiesInput(raw)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "invalid_cookies")
		return
	}
	snap, err := s.deps.Client.UpdateCookies(r.Context(), cookies, expires, fromExt)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, err.Error(), "server_error", "cookie_update_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": snap, "cookie_count": len(cookies)})
}

func (s *server) handleAdminWake(w http.ResponseWriter, r *http.Request) {
	snap, err := s.deps.Client.RenewAndWake(r.Context())
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, err.Error(), "server_error", "wake_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": snap})
}

func (s *server) handleAdminTest(w http.ResponseWriter, r *http.Request) {
	snap, err := s.deps.Client.TestConnection(r.Context())
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, err.Error(), "server_error", "test_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": snap})
}

func (s *server) handleAdminSessionsList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions": s.deps.Sessions.List(),
	})
}

func (s *server) handleAdminSessionsDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.deps.Sessions.Delete(r.Context(), id); err != nil {
		if errors.Is(err, session.ErrSessionNotFound) {
			writeOpenAIError(w, http.StatusNotFound, "session not found", "invalid_request_error", "not_found")
			return
		}
		writeOpenAIError(w, http.StatusBadGateway, err.Error(), "server_error", "session_delete_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func (s *server) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	logs, err := s.deps.Store.ListLogs(limit)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, err.Error(), "server_error", "logs_read_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs})
}

func (s *server) handleAdminMediaList(w http.ResponseWriter, _ *http.Request) {
	items, err := s.deps.Media.List()
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, err.Error(), "server_error", "media_list_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *server) handleAdminMediaDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.deps.Media.Delete(name); err != nil {
		if errors.Is(err, media.ErrNotFound) {
			writeOpenAIError(w, http.StatusNotFound, "media file not found", "invalid_request_error", "not_found")
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "invalid_filename")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": name})
}

func (s *server) handleAdminKeysRotate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Target string `json:"target"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSmallBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request body too large", "invalid_request_error", "payload_too_large")
			return
		}
	}
	target := strings.ToLower(strings.TrimSpace(body.Target))
	if target == "" {
		target = "api"
	}

	s.keyMu.Lock()
	defer s.keyMu.Unlock()

	newAPI := s.deps.Config.APIKey
	newAdmin := s.deps.Config.AdminKey
	var err error
	if target == "api" || target == "both" {
		newAPI, err = freshKey("m2a_")
		if err != nil {
			writeOpenAIError(w, http.StatusInternalServerError, err.Error(), "server_error", "key_rotate_failed")
			return
		}
	}
	if target == "admin" || target == "both" {
		newAdmin, err = freshKey("m2a_adm_")
		if err != nil {
			writeOpenAIError(w, http.StatusInternalServerError, err.Error(), "server_error", "key_rotate_failed")
			return
		}
	}
	if err := s.deps.Config.SaveKeys(newAPI, newAdmin); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, err.Error(), "server_error", "key_persist_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"api_key":   newAPI,
		"admin_key": newAdmin,
	})
}

func (s *server) handleAdminExtensionZip(w http.ResponseWriter, _ *http.Request) {
	if len(s.deps.ExtensionZip) == 0 {
		writeOpenAIError(w, http.StatusNotFound, "extension package unavailable", "server_error", "not_found")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="muse-bridge-extension.zip"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(s.deps.ExtensionZip)
}

func freshKey(prefix string) (string, error) {
	var buf [24]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf[:]), nil
}
