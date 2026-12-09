package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"muse-bridge/internal/media"
	"muse-bridge/internal/muse"
	"muse-bridge/internal/session"
	"muse-bridge/internal/store"
)

type imageGenRequest struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	N              int    `json:"n"`
	Size           string `json:"size"`
	ResponseFormat string `json:"response_format"`
	User           string `json:"user"`
}

func (s *server) handleImagesGenerations(w http.ResponseWriter, r *http.Request) {
	startedAt := time.Now()
	var req imageGenRequest
	if !decodeJSONBody(w, r, maxSmallBodyBytes, &req, "invalid JSON request body") {
		return
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		writeOpenAIError(w, http.StatusBadRequest, "prompt is required", "invalid_request_error", "invalid_request")
		return
	}
	respFormat := strings.ToLower(strings.TrimSpace(req.ResponseFormat))
	if respFormat == "" {
		respFormat = "url"
	}
	if respFormat != "url" && respFormat != "b64_json" {
		writeOpenAIError(w, http.StatusBadRequest, "response_format must be url or b64_json", "invalid_request_error", "invalid_request")
		return
	}
	modelName := strings.TrimSpace(req.Model)
	if modelName == "" {
		modelName = "muse-image"
	}
	scope := session.BuildScope(convHeader(r), "", req.User)
	fullPrompt := formatImagePrompt(prompt, req.Size)

	s.runImageTurn(w, r, startedAt, "/v1/images/generations", modelName, scope, fullPrompt, respFormat, nil)
}

func (s *server) handleImagesEdits(w http.ResponseWriter, r *http.Request) {
	startedAt := time.Now()
	r.Body = http.MaxBytesReader(w, r.Body, maxMultipartBytes)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "multipart upload too large", "invalid_request_error", "payload_too_large")
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid multipart form data", "invalid_request_error", "invalid_request")
		return
	}
	prompt := strings.TrimSpace(r.FormValue("prompt"))
	if prompt == "" {
		writeOpenAIError(w, http.StatusBadRequest, "prompt is required", "invalid_request_error", "invalid_request")
		return
	}
	file, _, err := r.FormFile("image")
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "image file field is required", "invalid_request_error", "invalid_request")
		return
	}
	defer file.Close()
	imgBytes, err := io.ReadAll(io.LimitReader(file, 32<<20))
	if err != nil || len(imgBytes) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "failed reading uploaded image", "invalid_request_error", "invalid_request")
		return
	}

	respFormat := strings.ToLower(strings.TrimSpace(r.FormValue("response_format")))
	if respFormat == "" {
		respFormat = "url"
	}
	modelName := strings.TrimSpace(r.FormValue("model"))
	if modelName == "" {
		modelName = "muse-image"
	}
	scope := session.BuildScope(convHeader(r), "", r.FormValue("user"))
	fullPrompt := fmt.Sprintf("Edit the uploaded image /workspace/edit_input.png: %s", formatImagePrompt(prompt, r.FormValue("size")))

	s.runImageTurn(w, r, startedAt, "/v1/images/edits", modelName, scope, fullPrompt, respFormat, imgBytes)
}

func (s *server) runImageTurn(w http.ResponseWriter, r *http.Request, startedAt time.Time, path, modelName, scope, fullPrompt, respFormat string, editUpload []byte) {
	var payloadItem map[string]any
	var sessionKey string

	lockErr := s.deps.Sessions.WithTurnLock(r.Context(), func(ctx context.Context) error {
		if len(editUpload) > 0 {
			if err := s.deps.Client.UploadWorkspaceFile(ctx, "/workspace/edit_input.png", editUpload); err != nil {
				status := http.StatusBadGateway
				if errors.Is(err, muse.ErrUploadUnsupported) {
					status = http.StatusNotImplemented
				}
				return &turnFailure{httpStatus: status, code: "image_upload_unsupported", message: err.Error()}
			}
		}

		turns := []session.Turn{{Role: "user", Text: fullPrompt}}
		res, err := s.deps.Sessions.Resolve(ctx, scope, session.ModeImage, "", "", turns)
		if err != nil {
			return &turnFailure{httpStatus: http.StatusBadGateway, code: "upstream_session_error", message: err.Error()}
		}
		sessionKey = res.MuseSessionID

		imgRes, err := s.deps.Client.GenerateImage(ctx, res.MuseSessionID, fullPrompt, func() error {
			return s.deps.Sessions.BeginDispatch(res, session.ModeImage, "", "")
		})
		if err != nil {
			_ = s.deps.Sessions.Invalidate(res)
			status := http.StatusBadGateway
			if errors.Is(err, muse.ErrAuthRejected) {
				status = http.StatusBadGateway
			}
			return &turnFailure{httpStatus: status, code: "image_generation_failed", message: err.Error()}
		}

		saved, err := s.deps.Media.Save(imgRes.Data, imgRes.MIME)
		if err != nil {
			_ = s.deps.Sessions.Invalidate(res)
			return &turnFailure{httpStatus: http.StatusInternalServerError, code: "media_save_failed", message: err.Error()}
		}

		finalTurns := []session.Turn{
			{Role: "user", Text: fullPrompt},
			{Role: "assistant", Text: saved.Name},
		}
		if err := s.deps.Sessions.Commit(res, session.ModeImage, "", "", finalTurns); err != nil {
			return &turnFailure{httpStatus: http.StatusInternalServerError, code: "persistence_error", message: err.Error()}
		}

		if respFormat == "b64_json" {
			payloadItem = map[string]any{"b64_json": base64.StdEncoding.EncodeToString(imgRes.Data)}
		} else {
			payloadItem = map[string]any{"url": media.PublicURL(r, s.deps.Config.PublicBase, saved.Name)}
		}
		if imgRes.Caption != "" {
			payloadItem["revised_prompt"] = imgRes.Caption
		}
		return nil
	})

	if lockErr != nil {
		var tf *turnFailure
		if !errors.As(lockErr, &tf) {
			tf = &turnFailure{httpStatus: http.StatusGatewayTimeout, code: "request_cancelled", message: lockErr.Error()}
		}
		s.appendRequestLog(store.RequestLog{
			Path:       path,
			Model:      modelName,
			Mode:       session.ModeImage,
			SessionKey: sessionKey,
			Status:     tf.httpStatus,
			LatencyMs:  time.Since(startedAt).Milliseconds(),
			Error:      tf.message,
		})
		writeOpenAIError(w, tf.httpStatus, tf.message, "server_error", tf.code)
		return
	}

	s.appendRequestLog(store.RequestLog{
		Path:       path,
		Model:      modelName,
		Mode:       session.ModeImage,
		SessionKey: sessionKey,
		Status:     http.StatusOK,
		LatencyMs:  time.Since(startedAt).Milliseconds(),
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"created": time.Now().Unix(),
		"data":    []map[string]any{payloadItem},
	})
}

func formatImagePrompt(prompt, size string) string {
	aspect := aspectHint(size)
	if aspect == "" {
		return "Generate an image: " + prompt
	}
	return fmt.Sprintf("Generate an image (aspect ratio %s): %s", aspect, prompt)
}

func aspectHint(size string) string {
	switch strings.TrimSpace(size) {
	case "1792x1024", "1536x1024":
		return "16:9 landscape"
	case "1024x1792", "1024x1536":
		return "9:16 portrait"
	case "1024x1024":
		return "1:1 square"
	default:
		return ""
	}
}

func (s *server) handleMediaServe(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	path, err := s.deps.Media.ResolvePath(name)
	if err != nil {
		if errors.Is(err, media.ErrNotFound) {
			writeOpenAIError(w, http.StatusNotFound, "media file not found", "invalid_request_error", "not_found")
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid media filename", "invalid_request_error", "invalid_filename")
		return
	}
	http.ServeFile(w, r, path)
}
