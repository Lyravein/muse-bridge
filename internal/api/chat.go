package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"muse-bridge/internal/config"
	"muse-bridge/internal/muse"
	"muse-bridge/internal/session"
	"muse-bridge/internal/store"
	"muse-bridge/internal/tools"
)

type turnFailure struct {
	httpStatus int
	code       string
	message    string
	sseStarted bool
}

func (f *turnFailure) Error() string { return f.message }

type textTurnResult struct {
	Resolution    session.Resolution
	Mode          string
	TopHash       string
	SchemaHash    string
	FinalTurns    []session.Turn
	Prose         string
	Calls         []tools.ToolCall
	RawReply      string
	PromptPreview string
	Repaired      bool
	Retried       bool
	SSEStarted    bool
}

type sseHooks struct {
	OnProseDelta func(delta string) error
}

// executeTextTurn runs the shared atomic pipeline inside WithTurnLock:
// optional upload validation -> Resolve -> SendChat (+ at most 1 retry) ->
// Commit (before final token/completion emission) or Invalidate on failure.
func (s *server) executeTextTurn(ctx context.Context, nreq normalizedTextReq, hooks *sseHooks) (*textTurnResult, error) {
	if nreq.Mode.Mode == config.ModeImage {
		return nil, &turnFailure{
			httpStatus: http.StatusBadRequest,
			code:       "image_model_requires_images_endpoint",
			message:    fmt.Sprintf("model %q is an image model; use /v1/images/generations", nreq.Model),
		}
	}

	var out *textTurnResult
	lockErr := s.deps.Sessions.WithTurnLock(ctx, func(ctx context.Context) error {
		// Fail loudly rather than silently dropping multimodal image inputs.
		if nreq.HasUnparsedImages && len(nreq.Attachments) == 0 {
			return &turnFailure{
				httpStatus: http.StatusNotImplemented,
				code:       "vision_upload_unsupported",
				message:    "direct protocol image attachments are not supported without inline upload support",
			}
		}
		for _, att := range nreq.Attachments {
			if err := s.deps.Client.UploadWorkspaceFile(ctx, att.Filename, att.Data); err != nil {
				status := http.StatusBadGateway
				if errors.Is(err, muse.ErrUploadUnsupported) {
					status = http.StatusNotImplemented
				}
				return &turnFailure{
					httpStatus: status,
					code:       "vision_upload_unsupported",
					message:    err.Error(),
				}
			}
		}

		topHash := session.HashText(nreq.TopInstructions)
		schemaHash := ""
		if len(nreq.Tools) > 0 {
			schemaHash = tools.SchemaHash(nreq.Tools)
		}

		res, err := s.deps.Sessions.Resolve(ctx, nreq.Scope, string(nreq.Mode.Mode), topHash, schemaHash, nreq.Turns)
		if err != nil {
			return &turnFailure{
				httpStatus: http.StatusBadGateway,
				code:       "upstream_session_error",
				message:    err.Error(),
			}
		}

		dispatched := false
		sseStarted := false
		retried := false
		repairedAny := false
		var emittedProse strings.Builder

		invalidateIfNeeded := func() error {
			if !dispatched && !res.IsNew {
				return nil
			}
			return s.deps.Sessions.Invalidate(res)
		}

		attemptSend := func(prompt string) (muse.ChatResult, *tools.StreamFilter, error) {
			filter := tools.NewStreamFilter(len(nreq.Tools) > 0, nreq.ToolChoice, knownToolNames(nreq.Tools))
			onBeforeSend := func() error {
				if err := s.deps.Sessions.BeginDispatch(res, string(nreq.Mode.Mode), topHash, schemaHash); err != nil {
					return &turnFailure{httpStatus: http.StatusInternalServerError, code: "persistence_error", message: err.Error(), sseStarted: sseStarted}
				}
				dispatched = true
				return nil
			}
			var onDelta func(string, bool)
			if hooks != nil && hooks.OnProseDelta != nil {
				onDelta = func(delta string, _ bool) {
					if delta == "" {
						return
					}
					if emit := filter.Push(delta); emit != "" {
						sseStarted = true
						emittedProse.WriteString(emit)
						_ = hooks.OnProseDelta(emit)
					}
				}
			}
			chatRes, err := s.deps.Client.SendChat(ctx, res.MuseSessionID, prompt, onBeforeSend, onDelta)
			if err != nil {
				var tf *turnFailure
				if errors.As(err, &tf) {
					if res.IsNew {
						_ = s.deps.Sessions.Invalidate(res)
					}
					return muse.ChatResult{}, nil, tf
				}
				if errors.Is(err, muse.ErrPossiblyDispatched) {
					dispatched = true
				}
				_ = invalidateIfNeeded()
				return muse.ChatResult{}, nil, &turnFailure{
					httpStatus: http.StatusBadGateway,
					code:       "upstream_error",
					message:    err.Error(),
					sseStarted: sseStarted,
				}
			}
			return chatRes, filter, nil
		}

		prompt1 := tools.BuildPrompt(tools.PromptOptions{
			Mode:              nreq.Mode.Mode,
			IsNewSession:      res.IsNew,
			TopInstructions:   nreq.TopInstructions,
			Tools:             nreq.Tools,
			ToolChoice:        nreq.ToolChoice,
			ParallelToolCalls: nreq.ParallelToolCalls,
			IncludeTools:      res.IsNew || res.NeedsSchema,
			Turns:             res.DeltaTurns,
			AllTurns:          nreq.Turns,
		})

		chatRes, filter, err := attemptSend(prompt1)
		if err != nil {
			return err
		}

		calls, remText, repaired, parseErr := tools.ParseAndRepair(chatRes.Text, nreq.Tools, nreq.ToolChoice, nreq.ParallelToolCalls)
		repairedAny = repairedAny || repaired

		priorAttemptProse := ""
		if dec := tools.EvaluateCorrection(nreq.Mode.Mode, remText, calls, nreq.Tools, nreq.ToolChoice, nreq.ParallelToolCalls, tools.HasRecentToolOutput(nreq.Turns), parseErr); dec.ShouldRetry {
			retried = true
			priorAttemptProse = emittedProse.String()
			oldMuseID := res.MuseSessionID
			if canceller, ok := s.deps.Client.(interface{ CancelTurn(context.Context, string) error }); ok {
				_ = canceller.CancelTurn(ctx, oldMuseID)
			}
			retryPrompt := dec.Prompt
			if dec.ResetSession {
				_ = s.deps.Sessions.Invalidate(res)
				_ = s.deps.Client.DeleteSideChat(ctx, oldMuseID)
				freshRes, freshErr := s.deps.Sessions.StartFresh(ctx, nreq.Scope, string(nreq.Mode.Mode), nreq.Turns)
				if freshErr != nil {
					return &turnFailure{
						httpStatus: http.StatusBadGateway,
						code:       "upstream_session_error",
						message:    freshErr.Error(),
						sseStarted: sseStarted,
					}
				}
				res = freshRes
				dispatched = false
				freshBase := tools.BuildPrompt(tools.PromptOptions{
					Mode:              nreq.Mode.Mode,
					IsNewSession:      true,
					TopInstructions:   nreq.TopInstructions,
					Tools:             nreq.Tools,
					ToolChoice:        nreq.ToolChoice,
					ParallelToolCalls: nreq.ParallelToolCalls,
					IncludeTools:      true,
					Turns:             res.DeltaTurns,
					AllTurns:          nreq.Turns,
				})
				retryPrompt = freshBase + "\n\n[Retry Override - Strict Tool Call Only]\n" + dec.Prompt + "\nOutput ONLY the <muse_tool_call> tag(s) for the FIRST local step now. No prose, no container execution."
			}
			chatRes, filter, err = attemptSend(retryPrompt)
			if err != nil {
				return err
			}
			calls, remText, repaired, parseErr = tools.ParseAndRepair(chatRes.Text, nreq.Tools, nreq.ToolChoice, nreq.ParallelToolCalls)
			repairedAny = repairedAny || repaired
		}

		if parseErr != nil {
			_ = invalidateIfNeeded()
			return &turnFailure{
				httpStatus: http.StatusBadGateway,
				code:       "tool_validation_failed",
				message:    parseErr.Error(),
				sseStarted: sseStarted,
			}
		}
		if polErr := tools.ValidatePolicy(calls, remText, nreq.ToolChoice, nreq.ParallelToolCalls); polErr != nil {
			_ = invalidateIfNeeded()
			return &turnFailure{
				httpStatus: http.StatusBadGateway,
				code:       "tool_validation_failed",
				message:    polErr.Error(),
				sseStarted: sseStarted,
			}
		}

		// Persist Commit BEFORE releasing trailing prose or terminal SSE markers
		// so persistence errors still fail loudly and keep memory retired.
		finalTurns := make([]session.Turn, 0, len(nreq.Turns)+1)
		finalTurns = append(finalTurns, nreq.Turns...)
		finalTurns = append(finalTurns, session.Turn{
			Role:         "assistant",
			Text:         priorAttemptProse + remText,
			ToolCallsRaw: encodeToolCallsCanonical(calls),
		})
		if err := s.deps.Sessions.Commit(res, string(nreq.Mode.Mode), topHash, schemaHash, finalTurns); err != nil {
			return &turnFailure{
				httpStatus: http.StatusInternalServerError,
				code:       "persistence_error",
				message:    err.Error(),
				sseStarted: sseStarted,
			}
		}

		if hooks != nil && hooks.OnProseDelta != nil {
			if filter != nil {
				tail := filter.Flush()
				if len(nreq.Tools) > 0 && (nreq.ToolChoice.Mode == tools.ChoiceRequired || nreq.ToolChoice.Mode == tools.ChoiceFunction) {
					// Strict modes held all output until validation succeeded; emit clean prose only.
					tail = remText
				}
				if tail != "" {
					sseStarted = true
					_ = hooks.OnProseDelta(tail)
				}
			}
		}

		out = &textTurnResult{
			Resolution:    res,
			Mode:          string(nreq.Mode.Mode),
			TopHash:       topHash,
			SchemaHash:    schemaHash,
			FinalTurns:    finalTurns,
			Prose:         remText,
			Calls:         calls,
			RawReply:      chatRes.Text,
			PromptPreview: truncateStr(prompt1, 400),
			Repaired:      repairedAny,
			Retried:       retried,
			SSEStarted:    sseStarted,
		}
		return nil
	})

	if lockErr != nil {
		var tf *turnFailure
		if errors.As(lockErr, &tf) {
			return nil, tf
		}
		return nil, &turnFailure{httpStatus: http.StatusGatewayTimeout, code: "request_cancelled", message: lockErr.Error()}
	}
	return out, nil
}

func (s *server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	startedAt := time.Now()
	var req chatCompletionsRequest
	if !decodeJSONBody(w, r, maxChatBodyBytes, &req, "invalid JSON request body") {
		return
	}
	nreq, err := normalizeChatRequest(r, req)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "invalid_request")
		return
	}

	cmplID := randomID("chatcmpl-")
	created := time.Now().Unix()

	var sseFlusher http.Flusher
	sseHeadersSent := false
	ensureChatSSE := func() {
		if sseHeadersSent {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		sseHeadersSent = true
		sseFlusher, _ = w.(http.Flusher)
	}
	writeChatChunk := func(delta map[string]any, finishReason *string) {
		ensureChatSSE()
		chunk := map[string]any{
			"id":      cmplID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   nreq.Model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finishReason,
			}},
		}
		b, _ := json.Marshal(chunk)
		_, _ = w.Write([]byte("data: "))
		_, _ = w.Write(b)
		_, _ = w.Write([]byte("\n\n"))
		if sseFlusher != nil {
			sseFlusher.Flush()
		}
	}

	var hooks *sseHooks
	if nreq.Stream {
		first := true
		hooks = &sseHooks{
			OnProseDelta: func(delta string) error {
				d := map[string]any{"content": delta}
				if first {
					d["role"] = "assistant"
					first = false
				}
				writeChatChunk(d, nil)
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
			Path:       "/v1/chat/completions",
			Model:      nreq.Model,
			Mode:       string(nreq.Mode.Mode),
			SessionKey: nreq.Scope,
			Status:     tf.httpStatus,
			LatencyMs:  time.Since(startedAt).Milliseconds(),
			Error:      tf.message,
		})
		if sseHeadersSent || tf.sseStarted {
			ensureChatSSE()
			errObj := map[string]any{
				"error": map[string]any{
					"message": tf.message,
					"type":    "server_error",
					"code":    tf.code,
				},
			}
			b, _ := json.Marshal(errObj)
			_, _ = w.Write([]byte("data: "))
			_, _ = w.Write(b)
			_, _ = w.Write([]byte("\n\n"))
			if sseFlusher != nil {
				sseFlusher.Flush()
			}
			return
		}
		writeOpenAIError(w, tf.httpStatus, tf.message, "server_error", tf.code)
		return
	}

	s.appendRequestLog(store.RequestLog{
		Path:       "/v1/chat/completions",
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

	if nreq.Stream {
		finish := "stop"
		if len(res.Calls) > 0 {
			finish = "tool_calls"
			streamCalls := make([]openAIToolCall, len(res.Calls))
			for i, c := range res.Calls {
				idx := i
				streamCalls[i].Index = &idx
				streamCalls[i].ID = c.ID
				streamCalls[i].Type = "function"
				streamCalls[i].Function.Name = c.Name
				streamCalls[i].Function.Arguments = c.Arguments
			}
			tcDelta := map[string]any{"tool_calls": streamCalls}
			if !sseHeadersSent {
				tcDelta["role"] = "assistant"
			}
			writeChatChunk(tcDelta, nil)
		} else if !sseHeadersSent {
			writeChatChunk(map[string]any{"role": "assistant", "content": ""}, nil)
		}
		writeChatChunk(map[string]any{}, &finish)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if sseFlusher != nil {
			sseFlusher.Flush()
		}
		return
	}

	finish := "stop"
	msgObj := map[string]any{
		"role":    "assistant",
		"content": res.Prose,
	}
	if len(res.Calls) > 0 {
		finish = "tool_calls"
		if strings.TrimSpace(res.Prose) == "" {
			msgObj["content"] = nil
		}
		msgObj["tool_calls"] = toOpenAIToolCalls(res.Calls)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      cmplID,
		"object":  "chat.completion",
		"created": created,
		"model":   nreq.Model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       msgObj,
			"finish_reason": finish,
		}},
		"usage": map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
	})
}
