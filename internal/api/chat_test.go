package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"muse-bridge/internal/muse"
	"muse-bridge/internal/store"
)

func apiHeaders(env *testEnv) map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + env.cfg.APIKey,
		"X-Session-Id":  "conv-1",
	}
}

func chatReq(messages ...map[string]any) map[string]any {
	return map[string]any{
		"model":    "muse-code",
		"messages": messages,
	}
}

func userMsg(text string) map[string]any {
	return map[string]any{"role": "user", "content": text}
}

func assistantMsg(text string) map[string]any {
	return map[string]any{"role": "assistant", "content": text}
}

func TestChatCompletions_ConcurrentSamePrefixBranchesCleanly(t *testing.T) {
	env := newTestEnv(t)
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			if err := onBefore(); err != nil {
				return muse.ChatResult{}, err
			}
		}
		return muse.ChatResult{Text: "a1"}, nil
	}
	rec := env.doJSON(http.MethodPost, "/v1/chat/completions", chatReq(userMsg("u1")), apiHeaders(env), false)
	if rec.Code != http.StatusOK {
		t.Fatalf("turn 1 failed: %d %s", rec.Code, rec.Body.String())
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	seenSids := []string{}
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			if err := onBefore(); err != nil {
				return muse.ChatResult{}, err
			}
		}
		mu.Lock()
		seenSids = append(seenSids, sid)
		first := len(seenSids) == 1
		mu.Unlock()
		if first {
			close(entered)
			<-release
		}
		return muse.ChatResult{Text: "reply"}, nil
	}

	var wg sync.WaitGroup
	codes := make([]int, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		r := env.doJSON(http.MethodPost, "/v1/chat/completions", chatReq(userMsg("u1"), assistantMsg("a1"), userMsg("u2_a")), apiHeaders(env), false)
		codes[0] = r.Code
	}()
	<-entered
	go func() {
		defer wg.Done()
		r := env.doJSON(http.MethodPost, "/v1/chat/completions", chatReq(userMsg("u1"), assistantMsg("a1"), userMsg("u2_b")), apiHeaders(env), false)
		codes[1] = r.Code
	}()
	time.Sleep(30 * time.Millisecond)
	close(release)
	wg.Wait()

	if codes[0] != http.StatusOK || codes[1] != http.StatusOK {
		t.Fatalf("expected both concurrent requests 200, got %v", codes)
	}
	if len(seenSids) != 2 || seenSids[0] == seenSids[1] {
		t.Fatalf("expected 1st on s1 and 2nd on fresh s2, got %v", seenSids)
	}
	if env.client.startedCount() != 2 {
		t.Fatalf("expected 2 total side chats started, got %d", env.client.startedCount())
	}
}

func TestChatCompletions_CodeModeNarratedVMActionCancelsAndRetries(t *testing.T) {
	env := newTestEnv(t)
	attempt := 0
	var seenSids []string
	var retryPrompt string
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			_ = onBefore()
		}
		attempt++
		seenSids = append(seenSids, sid)
		if attempt == 1 {
			text := "Bikin project kalkulator Rust di folder kalkulator sekarang, sekalian saya cek dulu isi workspace dan ketersediaan Cargo."
			if onDelta != nil {
				onDelta(text, true)
			}
			return muse.ChatResult{Text: text}, nil
		}
		retryPrompt = prompt
		text := `<muse_tool_call>{"name":"bash","arguments":{"command":"mkdir -p kalkulator"}}</muse_tool_call>`
		if onDelta != nil {
			onDelta(text, true)
		}
		return muse.ChatResult{Text: text}, nil
	}

	payload := map[string]any{
		"model":    "muse-code",
		"messages": []any{userMsg("bikin project baru. kalkulator. pake rust.")},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "bash",
				"description": "Run shell command locally",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"command": map[string]any{"type": "string"}},
					"required":   []string{"command"},
				},
			},
		}},
	}
	rec := env.doJSON(http.MethodPost, "/v1/chat/completions", payload, apiHeaders(env), false)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 after rescue retry, got %d: %s", rec.Code, rec.Body.String())
	}
	if attempt != 2 {
		t.Fatalf("expected 2 attempts (initial + rescue retry), got %d", attempt)
	}
	env.client.mu.Lock()
	cancelled := append([]string(nil), env.client.cancelCalls...)
	env.client.mu.Unlock()
	if len(cancelled) != 1 {
		t.Fatalf("expected CancelTurn called once before retry, got %v", cancelled)
	}
	if len(seenSids) != 2 || seenSids[0] == seenSids[1] {
		t.Fatalf("expected retry on brand-new side chat, got sids=%v", seenSids)
	}
	env.client.mu.Lock()
	deleted := append([]string(nil), env.client.deletedIDs...)
	env.client.mu.Unlock()
	if len(deleted) != 1 || deleted[0] != seenSids[0] {
		t.Fatalf("expected polluted side chat %q deleted, got %v", seenSids[0], deleted)
	}
	if !strings.Contains(retryPrompt, "[Retry Override - Strict Tool Call Only]") {
		t.Fatalf("retry prompt missing strict override marker: %q", retryPrompt)
	}
	if !strings.Contains(rec.Body.String(), `"finish_reason":"tool_calls"`) || !strings.Contains(rec.Body.String(), `"name":"bash"`) {
		t.Fatalf("expected rescued tool_calls response, got: %s", rec.Body.String())
	}
}

func TestChatCompletions_DisconnectDuringSendInvalidatesAndNeverReplays(t *testing.T) {
	env := newTestEnv(t)
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			_ = onBefore()
		}
		return muse.ChatResult{Text: "a1"}, nil
	}
	if r := env.doJSON(http.MethodPost, "/v1/chat/completions", chatReq(userMsg("u1")), apiHeaders(env), false); r.Code != http.StatusOK {
		t.Fatalf("turn 1: %d", r.Code)
	}

	callsBefore := env.client.sendCount()
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			if err := onBefore(); err != nil {
				return muse.ChatResult{}, err
			}
		}
		return muse.ChatResult{}, fmt.Errorf("%w: unexpected EOF", muse.ErrPossiblyDispatched)
	}
	rec := env.doJSON(http.MethodPost, "/v1/chat/completions", chatReq(userMsg("u1"), assistantMsg("a1"), userMsg("u2")), apiHeaders(env), false)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("disconnect during send expected 502, got %d: %s", rec.Code, rec.Body.String())
	}
	if env.client.sendCount()-callsBefore != 1 {
		t.Fatalf("expected prompt sent strictly once, got %d", env.client.sendCount()-callsBefore)
	}

	// s1 must be tainted; Turn 3 with same prefix must start s2.
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			_ = onBefore()
		}
		return muse.ChatResult{Text: "a3"}, nil
	}
	rec = env.doJSON(http.MethodPost, "/v1/chat/completions", chatReq(userMsg("u1"), assistantMsg("a1"), userMsg("u2_alt")), apiHeaders(env), false)
	if rec.Code != http.StatusOK {
		t.Fatalf("turn 3: %d %s", rec.Code, rec.Body.String())
	}
	if env.client.startedCount() != 2 {
		t.Fatalf("expected Turn 3 to open s2 (total 2), got %d", env.client.startedCount())
	}
}

func TestChatCompletions_FailedRetryInvalidatesSideChat(t *testing.T) {
	env := newTestEnv(t)
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			_ = onBefore()
		}
		return muse.ChatResult{Text: "a1"}, nil
	}
	env.doJSON(http.MethodPost, "/v1/chat/completions", chatReq(userMsg("u1")), apiHeaders(env), false)

	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			_ = onBefore()
		}
		return muse.ChatResult{Text: `<muse_tool_call>not json</muse_tool_call>`}, nil
	}
	body := map[string]any{
		"model":    "muse-code",
		"messages": []any{userMsg("u1"), assistantMsg("a1"), userMsg("u2")},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":       "read_file",
				"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}},
			},
		}},
		"tool_choice": "required",
	}
	rec := env.doJSON(http.MethodPost, "/v1/chat/completions", body, apiHeaders(env), false)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("failed retry expected 502, got %d: %s", rec.Code, rec.Body.String())
	}

	env.client.sendFn = nil
	rec = env.doJSON(http.MethodPost, "/v1/chat/completions", chatReq(userMsg("u1"), assistantMsg("a1"), userMsg("u2_alt")), apiHeaders(env), false)
	if rec.Code != http.StatusOK || env.client.startedCount() != 2 {
		t.Fatalf("expected s2 started after invalidation, code=%d started=%d", rec.Code, env.client.startedCount())
	}
}

func TestChatCompletions_PostDispatchCancelInvalidatesSideChat(t *testing.T) {
	env := newTestEnv(t)
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			_ = onBefore()
		}
		return muse.ChatResult{Text: "a1"}, nil
	}
	env.doJSON(http.MethodPost, "/v1/chat/completions", chatReq(userMsg("u1")), apiHeaders(env), false)

	ctx, cancel := context.WithCancel(context.Background())
	startedPoll := make(chan struct{})
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			_ = onBefore()
		}
		close(startedPoll)
		<-ctx.Done()
		return muse.ChatResult{}, fmt.Errorf("%w: %w", muse.ErrPossiblyDispatched, ctx.Err())
	}

	rawBody, _ := json.Marshal(chatReq(userMsg("u1"), assistantMsg("a1"), userMsg("u2")))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(rawBody))).WithContext(ctx)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer "+env.cfg.APIKey)
	req.Header.Set("X-Session-Id", "conv-1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	go func() {
		<-startedPoll
		cancel()
	}()
	env.handler.ServeHTTP(rec, req)

	env.client.sendFn = nil
	rec2 := env.doJSON(http.MethodPost, "/v1/chat/completions", chatReq(userMsg("u1"), assistantMsg("a1"), userMsg("u2_alt")), apiHeaders(env), false)
	if rec2.Code != http.StatusOK || env.client.startedCount() != 2 {
		t.Fatalf("expected s2 after cancel, code=%d started=%d", rec2.Code, env.client.startedCount())
	}
}

func TestChatCompletions_PolicyViolationFailsCleanlyAfterRetry(t *testing.T) {
	toolsPayload := []any{
		map[string]any{"type": "function", "function": map[string]any{"name": "X", "parameters": map[string]any{"type": "object"}}},
		map[string]any{"type": "function", "function": map[string]any{"name": "Y", "parameters": map[string]any{"type": "object"}}},
	}

	for _, tc := range []struct {
		name       string
		toolChoice any
		parallel   bool
	}{
		{"forced_function_extra_call", map[string]any{"type": "function", "function": map[string]any{"name": "X"}}, true},
		{"parallel_false_two_calls", "auto", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
				if onBefore != nil {
					_ = onBefore()
				}
				return muse.ChatResult{Text: `<muse_tool_call>{"name":"X","arguments":{}}</muse_tool_call><muse_tool_call>{"name":"Y","arguments":{}}</muse_tool_call>`}, nil
			}
			body := map[string]any{
				"model":               "muse-code",
				"messages":            []any{userMsg("run")},
				"tools":               toolsPayload,
				"tool_choice":         tc.toolChoice,
				"parallel_tool_calls": tc.parallel,
			}
			rec := env.doJSON(http.MethodPost, "/v1/chat/completions", body, apiHeaders(env), false)
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("expected 502, got %d: %s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), `"tool_calls"`) {
				t.Fatalf("must not emit invalid tool_calls: %s", rec.Body.String())
			}
			recs := env.store.Sessions()
			if len(recs) == 0 || !recs[0].Tainted {
				t.Fatalf("expected side chat tainted after policy violation: %+v", recs)
			}
		})
	}
}

func TestChatCompletions_SSEErrorEventAfterProseFlushed(t *testing.T) {
	env := newTestEnv(t)
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			_ = onBefore()
		}
		if onDelta != nil {
			onDelta("Checking...", false)
			onDelta(`<muse_tool_call>broken json</muse_tool_call>`, true)
		}
		return muse.ChatResult{Text: `Checking...<muse_tool_call>broken json</muse_tool_call>`}, nil
	}
	body := map[string]any{
		"model":    "muse-code",
		"stream":   true,
		"messages": []any{userMsg("read")},
		"tools": []any{map[string]any{
			"type":     "function",
			"function": map[string]any{"name": "read_file", "parameters": map[string]any{"type": "object"}},
		}},
		"tool_choice": "auto",
	}
	rec := env.doJSON(http.MethodPost, "/v1/chat/completions", body, apiHeaders(env), false)
	if rec.Code != http.StatusOK {
		t.Fatalf("stream already flushed expects 200, got %d", rec.Code)
	}
	out := rec.Body.String()
	if !strings.Contains(out, `"Checking..."`) || !strings.Contains(out, `"tool_validation_failed"`) {
		t.Fatalf("expected streamed prose + tool_validation_failed error event, got:\n%s", out)
	}
	assertNoSSEMarker(t, out, `"tool_calls"`)
	assertNoSSEMarker(t, out, `"finish_reason":"stop"`)
	assertNoSSEMarker(t, out, `"finish_reason":"tool_calls"`)
	assertNoSSEMarker(t, out, `[DONE]`)
	recs := env.store.Sessions()
	if len(recs) == 0 || !recs[0].Tainted {
		t.Fatalf("expected session invalidated after post-flush failure")
	}
}

func TestChatCompletions_PersistenceErrorReportedAndSessionRetired(t *testing.T) {
	env := newTestEnv(t)
	env.ss.failMatch = func(list []store.SessionRecord) bool {
		// Fail when Commit writes non-empty Turns.
		for _, r := range list {
			if len(r.Turns) > 0 && !r.InFlight && !r.Tainted {
				return true
			}
		}
		return false
	}
	env.ss.failErr = errors.New("disk full")

	rec := env.doJSON(http.MethodPost, "/v1/chat/completions", chatReq(userMsg("hello")), apiHeaders(env), false)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("commit persistence failure expected 500, got %d: %s", rec.Code, rec.Body.String())
	}

	// Retired in memory, so next call must open s2.
	env.ss.failMatch = nil
	rec2 := env.doJSON(http.MethodPost, "/v1/chat/completions", chatReq(userMsg("hello"), assistantMsg("ok"), userMsg("next")), apiHeaders(env), false)
	if rec2.Code != http.StatusOK || env.client.startedCount() != 2 {
		t.Fatalf("expected fresh s2 after in-memory retire, code=%d started=%d", rec2.Code, env.client.startedCount())
	}

	// Streaming SSE persistence failure after prose flushed emits error event and no [DONE].
	env.ss.failMatch = func(list []store.SessionRecord) bool {
		for _, r := range list {
			if len(r.Turns) > 0 && r.Turns[0].Text == "stream disk fail" && !r.InFlight && !r.Tainted {
				return true
			}
		}
		return false
	}
	streamBody := map[string]any{
		"model":    "muse-code",
		"stream":   true,
		"messages": []any{userMsg("stream disk fail")},
	}
	rec3 := env.doJSON(http.MethodPost, "/v1/chat/completions", streamBody, apiHeaders(env), false)
	if rec3.Code != http.StatusOK {
		t.Fatalf("post-prose persistence fail expected 200 SSE stream, got %d", rec3.Code)
	}
	if !strings.Contains(rec3.Body.String(), `"persistence_error"`) {
		t.Fatalf("expected persistence_error SSE event, got:\n%s", rec3.Body.String())
	}
	assertNoSSEMarker(t, rec3.Body.String(), `[DONE]`)
}

func TestChatCompletions_StreamingProseAndToolCallsWithRetry(t *testing.T) {
	env := newTestEnv(t)
	attempt := 0
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		attempt++
		if onBefore != nil {
			_ = onBefore()
		}
		if attempt == 1 {
			if onDelta != nil {
				onDelta("Reading file...", false)
				onDelta(`<muse_tool_call>{"name":"read_file","arguments":{}}</muse_tool_call>`, true)
			}
			return muse.ChatResult{Text: `Reading file...<muse_tool_call>{"name":"read_file","arguments":{}}</muse_tool_call>`}, nil
		}
		if onDelta != nil {
			onDelta(`<muse_tool_call>{"name":"read_file","arguments":{"path":"go.mod"}}</muse_tool_call>`, true)
		}
		return muse.ChatResult{Text: `<muse_tool_call>{"name":"read_file","arguments":{"path":"go.mod"}}</muse_tool_call>`}, nil
	}
	body := map[string]any{
		"model":    "muse-code",
		"stream":   true,
		"messages": []any{userMsg("inspect go.mod")},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":       "read_file",
				"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}},
			},
		}},
		"tool_choice": "auto",
	}
	rec := env.doJSON(http.MethodPost, "/v1/chat/completions", body, apiHeaders(env), false)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	if !strings.Contains(out, `"Reading file..."`) || !strings.Contains(out, `"read_file"`) || !strings.Contains(out, `"finish_reason":"tool_calls"`) || !strings.Contains(out, "[DONE]") {
		t.Fatalf("unexpected SSE stream:\n%s", out)
	}
	if attempt != 2 {
		t.Fatalf("expected 1 retry (2 attempts), got %d", attempt)
	}
	recs := env.store.Sessions()
	if len(recs) != 1 || recs[0].InFlight || recs[0].Tainted || len(recs[0].Turns) != 2 {
		t.Fatalf("expected single committed session after retry, got %+v", recs)
	}
}

func TestChatCompletions_VisionImageUploadUnsupportedReturns501(t *testing.T) {
	env := newTestEnv(t)
	body := map[string]any{
		"model": "muse-chat",
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "describe"},
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,iVBORw0KGgo="}},
				},
			},
		},
	}
	rec := env.doJSON(http.MethodPost, "/v1/chat/completions", body, apiHeaders(env), false)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("vision image unsupported expected 501, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestChatCompletions_AutoToolVMNotFoundRetriesOnceOnlyBeforeToolOutput(t *testing.T) {
	env := newTestEnv(t)
	attempt := 0
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		attempt++
		if onBefore != nil {
			_ = onBefore()
		}
		if attempt == 1 {
			return muse.ChatResult{Text: "File go.mod tidak ditemukan di sini, jadi aku tidak bisa baca nama modulnya."}, nil
		}
		return muse.ChatResult{Text: `<muse_tool_call>{"name":"read_file","arguments":{"path":"go.mod"}}</muse_tool_call>`}, nil
	}
	toolSchema := []any{map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":       "read_file",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}},
		},
	}}
	rec := env.doJSON(http.MethodPost, "/v1/chat/completions", map[string]any{
		"model":       "muse-code",
		"messages":    []any{userMsg("Baca baris pertama go.mod")},
		"tools":       toolSchema,
		"tool_choice": "auto",
	}, apiHeaders(env), false)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if attempt != 2 {
		t.Fatalf("expected 1 retry (2 attempts), got %d", attempt)
	}
	if !strings.Contains(rec.Body.String(), `"read_file"`) {
		t.Fatalf("expected repaired tool_calls response, got: %s", rec.Body.String())
	}

	// Once the client has returned a tool error, "not found" is genuine and must not retry.
	attemptAfterTool := 0
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		attemptAfterTool++
		if onBefore != nil {
			_ = onBefore()
		}
		return muse.ChatResult{Text: "File missing.txt tidak ditemukan."}, nil
	}
	rec2 := env.doJSON(http.MethodPost, "/v1/chat/completions", map[string]any{
		"model": "muse-code",
		"messages": []any{
			userMsg("Baca missing.txt"),
			map[string]any{
				"role":    "assistant",
				"content": nil,
				"tool_calls": []any{map[string]any{
					"id":       "call_1",
					"type":     "function",
					"function": map[string]any{"name": "read_file", "arguments": `{"path":"missing.txt"}`},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "ENOENT: no such file"},
		},
		"tools":       toolSchema,
		"tool_choice": "auto",
	}, apiHeaders(env), false)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec2.Code, rec2.Body.String())
	}
	if attemptAfterTool != 1 {
		t.Fatalf("must not retry after real tool output; got %d attempts", attemptAfterTool)
	}
}

func TestChatCompletions_StreamingRetryReusesSideChatWhenClientEchoesStreamedProse(t *testing.T) {
	env := newTestEnv(t)
	attempt := 0
	var seenSids []string
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		seenSids = append(seenSids, sid)
		attempt++
		if onBefore != nil {
			_ = onBefore()
		}
		switch attempt {
		case 1:
			if onDelta != nil {
				onDelta("Membaca bar", false)
				onDelta("is... File go.mod tidak ditemukan di sini.", true)
			}
			return muse.ChatResult{Text: "Membaca baris... File go.mod tidak ditemukan di sini."}, nil
		case 2:
			if onDelta != nil {
				onDelta(`<muse_tool_call>{"name":"read_file","arguments":{"path":"go.mod"}}</muse_tool_call>`, true)
			}
			return muse.ChatResult{Text: `<muse_tool_call>{"name":"read_file","arguments":{"path":"go.mod"}}</muse_tool_call>`}, nil
		default:
			return muse.ChatResult{Text: "muse-bridge"}, nil
		}
	}
	toolSchema := []any{map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":       "read_file",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}},
		},
	}}
	rec1 := env.doJSON(http.MethodPost, "/v1/chat/completions", map[string]any{
		"model":       "muse-code",
		"stream":      true,
		"messages":    []any{userMsg("Baca go.mod")},
		"tools":       toolSchema,
		"tool_choice": "auto",
	}, apiHeaders(env), false)
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if !strings.Contains(rec1.Body.String(), `"Membaca bar"`) {
		t.Fatalf("expected streamed partial prose before retry: %s", rec1.Body.String())
	}

	// Next turn echoes back the streamed prefix plus tool_calls and the tool output;
	// the gateway must reuse the exact same side chat instead of branching.
	rec2 := env.doJSON(http.MethodPost, "/v1/chat/completions", map[string]any{
		"model":  "muse-code",
		"stream": true,
		"messages": []any{
			userMsg("Baca go.mod"),
			map[string]any{
				"role":    "assistant",
				"content": "Membaca baris... File go.mod tidak ditemukan di sini.",
				"tool_calls": []any{map[string]any{
					"id":       "call_1",
					"type":     "function",
					"function": map[string]any{"name": "read_file", "arguments": `{"path":"go.mod"}`},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "module muse-bridge"},
		},
		"tools":       toolSchema,
		"tool_choice": "auto",
	}, apiHeaders(env), false)
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if env.client.startedCount() != 1 {
		t.Fatalf("expected side chat reuse (1 side chat started), got %d (seen sids=%v)", env.client.startedCount(), seenSids)
	}
}

func TestChatCompletions_StreamingSameChunkProseAndToolCallReusesSideChat(t *testing.T) {
	env := newTestEnv(t)
	attempt := 0
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		attempt++
		if onBefore != nil {
			_ = onBefore()
		}
		if attempt == 1 {
			reply := "Mencari:\n\n<muse_tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"go.mod\"}}</muse_tool_call>"
			if onDelta != nil {
				onDelta(reply, true)
			}
			return muse.ChatResult{Text: reply}, nil
		}
		return muse.ChatResult{Text: "done"}, nil
	}
	toolSchema := []any{map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":       "read_file",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}},
		},
	}}
	rec1 := env.doJSON(http.MethodPost, "/v1/chat/completions", map[string]any{
		"model":       "muse-code",
		"stream":      true,
		"messages":    []any{userMsg("baca go.mod")},
		"tools":       toolSchema,
		"tool_choice": "auto",
	}, apiHeaders(env), false)
	if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), `"Mencari:`) {
		t.Fatalf("turn 1 lost prose before tag: code=%d body=%s", rec1.Code, rec1.Body.String())
	}

	rec2 := env.doJSON(http.MethodPost, "/v1/chat/completions", map[string]any{
		"model":  "muse-code",
		"stream": true,
		"messages": []any{
			userMsg("baca go.mod"),
			map[string]any{
				"role":    "assistant",
				"content": "Mencari:\n\n",
				"tool_calls": []any{map[string]any{
					"id":       "call_1",
					"type":     "function",
					"function": map[string]any{"name": "read_file", "arguments": `{"path":"go.mod"}`},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "module muse-bridge"},
		},
		"tools":       toolSchema,
		"tool_choice": "auto",
	}, apiHeaders(env), false)
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2 failed: %d %s", rec2.Code, rec2.Body.String())
	}
	if env.client.startedCount() != 1 {
		t.Fatalf("expected side chat reuse, got %d", env.client.startedCount())
	}
}
