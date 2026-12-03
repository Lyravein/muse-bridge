package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"muse-bridge/internal/config"
	"muse-bridge/internal/session"
	"muse-bridge/internal/store"
)

func (s *server) handleResponses(w http.ResponseWriter, r *http.Request) {
	startedAt := time.Now()
	var req responsesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid JSON request body", "invalid_request_error", "invalid_json")
		return
	}

	var prevScope string
	var prevTurns []session.Turn
	if prevID := strings.TrimSpace(req.PreviousResponseID); prevID != "" {
		rec, ok := s.deps.Store.GetResponse(prevID)
		if !ok {
			writeOpenAIError(w, http.StatusBadRequest, fmt.Sprintf("previous response %q not found", prevID), "invalid_request_error", "previous_response_not_found")
			return
		}
		prevScope = rec.SessionScope
		prevTurns = fromStoreTurns(rec.Turns)
	}

	nreq, err := s.normalizeResponsesRequest(r, req, prevScope, prevTurns)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "invalid_request")
		return
	}

	respID := randomID("resp_")
	msgItemID := randomID("msg_")
	created := time.Now().Unix()

	var sseFlusher http.Flusher
	sseHeadersSent := false
	createdSent := false
	msgItemOpen := false
	var streamedMsgText strings.Builder

	emitSSE := func(event string, payload any) {
		if !sseHeadersSent {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			w.WriteHeader(http.StatusOK)
			sseHeadersSent = true
			sseFlusher, _ = w.(http.Flusher)
		}
		b, _ := json.Marshal(payload)
		_, _ = w.Write([]byte("event: " + event + "\ndata: "))
		_, _ = w.Write(b)
		_, _ = w.Write([]byte("\n\n"))
		if sseFlusher != nil {
			sseFlusher.Flush()
		}
	}

	ensureCreated := func() {
		if createdSent {
			return
		}
		createdSent = true
		emitSSE("response.created", map[string]any{
			"type": "response.created",
			"response": map[string]any{
				"id":         respID,
				"object":     "response",
				"created_at": created,
				"status":     "in_progress",
				"model":      nreq.Model,
			},
		})
	}

	var hooks *sseHooks
	if nreq.Stream {
		hooks = &sseHooks{
			OnProseDelta: func(delta string) error {
				ensureCreated()
				if !msgItemOpen {
					msgItemOpen = true
					emitSSE("response.output_item.added", map[string]any{
						"type":         "response.output_item.added",
						"output_index": 0,
						"item": map[string]any{
							"id":      msgItemID,
							"type":    "message",
							"role":    "assistant",
							"status":  "in_progress",
							"content": []any{},
						},
					})
				}
				streamedMsgText.WriteString(delta)
				emitSSE("response.output_text.delta", map[string]any{
					"type":          "response.output_text.delta",
					"item_id":       msgItemID,
					"output_index":  0,
					"content_index": 0,
					"delta":         delta,
				})
				return nil
			},
		}
	}

	res, err := s.executeTextTurn(r.Context(), nreq, hooks)
	if err != nil {
		var tf *turnFailure
		if !errors.As(err, &tf) {
			tf = &turnFailure{httpStatus: http.StatusInternalServerError, code: "internal_error", message: err.Error()}
		}
		s.appendRequestLog(store.RequestLog{
			Path:       "/v1/responses",
			Model:      nreq.Model,
			Mode:       string(nreq.Mode.Mode),
			SessionKey: nreq.Scope,
			Status:     tf.httpStatus,
			LatencyMs:  time.Since(startedAt).Milliseconds(),
			Error:      tf.message,
		})
		if sseHeadersSent || tf.sseStarted {
			ensureCreated()
			emitSSE("error", map[string]any{
				"type": "error",
				"error": map[string]any{
					"message": tf.message,
					"type":    "server_error",
					"code":    tf.code,
				},
			})
			emitSSE("response.failed", map[string]any{
				"type": "response.failed",
				"response": map[string]any{
					"id":     respID,
					"object": "response",
					"status": "failed",
					"error": map[string]any{
						"message": tf.message,
						"code":    tf.code,
					},
				},
			})
			return
		}
		writeOpenAIError(w, tf.httpStatus, tf.message, "server_error", tf.code)
		return
	}

	if err := s.deps.Store.SaveResponse(store.ResponseRecord{
		ID:                  respID,
		SessionScope:        res.Resolution.Scope,
		MuseSessionID:       res.Resolution.MuseSessionID,
		Mode:                res.Mode,
		TopInstructionsHash: res.TopHash,
		Turns:               toStoreTurns(res.FinalTurns),
		CreatedAt:           time.Now().UTC(),
	}); err != nil {
		if sseHeadersSent {
			ensureCreated()
			emitSSE("error", map[string]any{"type": "error", "error": map[string]any{"message": err.Error(), "type": "server_error", "code": "persistence_error"}})
			emitSSE("response.failed", map[string]any{"type": "response.failed", "response": map[string]any{"id": respID, "object": "response", "status": "failed"}})
			return
		}
		writeOpenAIError(w, http.StatusInternalServerError, err.Error(), "server_error", "persistence_error")
		return
	}

	s.appendRequestLog(store.RequestLog{
		Path:       "/v1/responses",
		Model:      nreq.Model,
		Mode:       res.Mode,
		SessionKey: res.Resolution.MuseSessionID,
		Status:     http.StatusOK,
		LatencyMs:  time.Since(startedAt).Milliseconds(),
		ToolCalls:  len(res.Calls),
		Repaired:   res.Repaired,
		Retried:    res.Retried,
		Detail: &store.RequestDetail{
			PromptPreview: res.PromptPreview,
			RawReply:      truncateStr(res.RawReply, 1000),
			ParsedTools:   toToolNames(res.Calls),
		},
	})

	outputItems := buildResponsesOutput(msgItemID, res)
	respObj := map[string]any{
		"id":          respID,
		"object":      "response",
		"created_at":  created,
		"status":      "completed",
		"model":       nreq.Model,
		"output":      outputItems,
		"output_text": res.Prose,
	}

	if nreq.Stream {
		ensureCreated()
		outIdx := 0
		if msgItemOpen {
			text := streamedMsgText.String()
			emitSSE("response.output_text.done", map[string]any{
				"type":          "response.output_text.done",
				"item_id":       msgItemID,
				"output_index":  0,
				"content_index": 0,
				"text":          text,
			})
			emitSSE("response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": 0,
				"item": map[string]any{
					"id":      msgItemID,
					"type":    "message",
					"role":    "assistant",
					"status":  "completed",
					"content": []map[string]any{{"type": "output_text", "text": text}},
				},
			})
			outIdx = 1
		}
		for _, c := range res.Calls {
			fcID := randomID("fc_")
			emitSSE("response.output_item.added", map[string]any{
				"type":         "response.output_item.added",
				"output_index": outIdx,
				"item": map[string]any{
					"id":        fcID,
					"type":      "function_call",
					"call_id":   c.ID,
					"name":      c.Name,
					"arguments": "",
					"status":    "in_progress",
				},
			})
			emitSSE("response.function_call_arguments.delta", map[string]any{
				"type":         "response.function_call_arguments.delta",
				"item_id":      fcID,
				"output_index": outIdx,
				"call_id":      c.ID,
				"delta":        c.Arguments,
			})
			emitSSE("response.function_call_arguments.done", map[string]any{
				"type":         "response.function_call_arguments.done",
				"item_id":      fcID,
				"output_index": outIdx,
				"call_id":      c.ID,
				"arguments":    c.Arguments,
			})
			emitSSE("response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": outIdx,
				"item": map[string]any{
					"id":        fcID,
					"type":      "function_call",
					"call_id":   c.ID,
					"name":      c.Name,
					"arguments": c.Arguments,
					"status":    "completed",
				},
			})
			outIdx++
		}
		emitSSE("response.completed", map[string]any{
			"type":     "response.completed",
			"response": respObj,
		})
		return
	}

	writeJSON(w, http.StatusOK, respObj)
}

func (s *server) normalizeResponsesRequest(r *http.Request, req responsesRequest, prevScope string, prevTurns []session.Turn) (normalizedTextReq, error) {
	newTurns, imgs, hasUnparsed, err := parseResponsesInput(req.Input)
	if err != nil {
		return normalizedTextReq{}, err
	}
	turns := make([]session.Turn, 0, len(prevTurns)+len(newTurns))
	turns = append(turns, prevTurns...)
	turns = append(turns, newTurns...)
	if len(turns) == 0 {
		return normalizedTextReq{}, fmt.Errorf("input must not be empty")
	}

	parallel := true
	if req.ParallelToolCalls != nil {
		parallel = *req.ParallelToolCalls
	}
	choice, err := parseToolChoice(req.ToolChoice)
	if err != nil {
		return normalizedTextReq{}, err
	}

	modelName := strings.TrimSpace(req.Model)
	if modelName == "" {
		modelName = "muse-chat"
	}

	return normalizedTextReq{
		Scope:             session.BuildScope(convHeader(r), prevScope, req.User),
		Model:             modelName,
		Mode:              config.ResolveModel(modelName),
		TopInstructions:   req.Instructions,
		Turns:             turns,
		Tools:             convertTools(req.Tools),
		ToolChoice:        choice,
		ParallelToolCalls: parallel,
		Stream:            req.Stream,
		Attachments:       imgs,
		HasUnparsedImages: hasUnparsed,
	}, nil
}

func parseResponsesInput(raw json.RawMessage) ([]session.Turn, []imageAttachment, bool, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil, false, nil
	}
	var asStr string
	if err := json.Unmarshal(raw, &asStr); err == nil {
		return []session.Turn{{Role: "user", Text: asStr}}, nil, false, nil
	}
	var items []struct {
		Type      string          `json:"type"`
		Role      string          `json:"role"`
		Content   json.RawMessage `json:"content"`
		ID        string          `json:"id"`
		CallID    string          `json:"call_id"`
		Name      string          `json:"name"`
		Arguments string          `json:"arguments"`
		Output    json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, nil, false, fmt.Errorf("invalid responses input")
	}

	var turns []session.Turn
	var imgs []imageAttachment
	hasUnparsed := false
	var pendingCalls []canonicalToolCall

	flushCalls := func() {
		if len(pendingCalls) == 0 {
			return
		}
		b, _ := json.Marshal(pendingCalls)
		if len(turns) > 0 && turns[len(turns)-1].Role == "assistant" && turns[len(turns)-1].ToolCallsRaw == "" {
			turns[len(turns)-1].ToolCallsRaw = string(b)
		} else {
			turns = append(turns, session.Turn{Role: "assistant", ToolCallsRaw: string(b)})
		}
		pendingCalls = nil
	}

	for _, item := range items {
		switch strings.ToLower(strings.TrimSpace(item.Type)) {
		case "function_call":
			cid := strings.TrimSpace(item.CallID)
			if cid == "" {
				cid = item.ID
			}
			pendingCalls = append(pendingCalls, canonicalToolCall{
				ID:        cid,
				Name:      item.Name,
				Arguments: compactJSONString(item.Arguments),
			})
		case "function_call_output":
			flushCalls()
			outText, itemImgs, itemUnparsed, _ := extractContent(item.Output)
			imgs = append(imgs, itemImgs...)
			if itemUnparsed {
				hasUnparsed = true
			}
			turns = append(turns, session.Turn{
				Role:       "tool",
				Text:       outText,
				ToolCallID: strings.TrimSpace(item.CallID),
			})
		default:
			flushCalls()
			text, itemImgs, itemUnparsed, err := extractContent(item.Content)
			if err != nil {
				return nil, nil, false, err
			}
			imgs = append(imgs, itemImgs...)
			if itemUnparsed {
				hasUnparsed = true
			}
			role := strings.ToLower(strings.TrimSpace(item.Role))
			if role == "" {
				role = "user"
			}
			turns = append(turns, session.Turn{Role: role, Text: text})
		}
	}
	flushCalls()
	return turns, imgs, hasUnparsed, nil
}

func buildResponsesOutput(msgID string, res *textTurnResult) []map[string]any {
	var out []map[string]any
	if strings.TrimSpace(res.Prose) != "" || len(res.Calls) == 0 {
		out = append(out, map[string]any{
			"id":     msgID,
			"type":   "message",
			"role":   "assistant",
			"status": "completed",
			"content": []map[string]any{{
				"type": "output_text",
				"text": res.Prose,
			}},
		})
	}
	for _, c := range res.Calls {
		out = append(out, map[string]any{
			"id":        randomID("fc_"),
			"type":      "function_call",
			"call_id":   c.ID,
			"name":      c.Name,
			"arguments": c.Arguments,
			"status":    "completed",
		})
	}
	return out
}

func toStoreTurns(in []session.Turn) []store.TurnRecord {
	out := make([]store.TurnRecord, len(in))
	for i, t := range in {
		out[i] = store.TurnRecord{
			Role:         t.Role,
			Text:         t.Text,
			ToolCallID:   t.ToolCallID,
			ToolCallsRaw: t.ToolCallsRaw,
		}
	}
	return out
}

func fromStoreTurns(in []store.TurnRecord) []session.Turn {
	out := make([]session.Turn, len(in))
	for i, t := range in {
		out[i] = session.Turn(t)
	}
	return out
}
