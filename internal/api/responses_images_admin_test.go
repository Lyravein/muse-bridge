package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"muse-bridge/internal/muse"
	"muse-bridge/internal/session"
	"muse-bridge/internal/store"
)

func TestResponsesAPI_InstructionsNotInheritedAndDeveloperHistoryPreserved(t *testing.T) {
	env := newTestEnv(t)
	var seenPrompts []string
	var seenSids []string
	replyIdx := 0
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			_ = onBefore()
		}
		replyIdx++
		seenSids = append(seenSids, sid)
		seenPrompts = append(seenPrompts, prompt)
		text := "r" + itoa(replyIdx)
		if onDelta != nil {
			onDelta(text, true)
		}
		return muse.ChatResult{Text: text}, nil
	}

	// Turn 1: top-level instructions + developer message in input.
	req1 := map[string]any{
		"model":        "muse-chat",
		"instructions": "Be terse",
		"input": []any{
			map[string]any{"role": "developer", "content": "Use metric"},
			map[string]any{"role": "user", "content": "Hi"},
		},
	}
	rec1 := env.doJSON(http.MethodPost, "/v1/responses", req1, apiHeaders(env), false)
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1: %d %s", rec1.Code, rec1.Body.String())
	}
	var resp1 struct {
		ID     string `json:"id"`
		Output []struct {
			Type string `json:"type"`
		} `json:"output"`
	}
	_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
	if !strings.HasPrefix(resp1.ID, "resp_") {
		t.Fatalf("expected resp_ id, got %q", resp1.ID)
	}

	// Turn 2: previous_response_id WITHOUT instructions -> must rebuild fresh side chat
	// with developer history ("Use metric") and NO "Be terse".
	req2 := map[string]any{
		"model":                "muse-chat",
		"previous_response_id": resp1.ID,
		"input":                "Next",
	}
	rec2 := env.doJSON(http.MethodPost, "/v1/responses", req2, apiHeaders(env), false)
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2: %d %s", rec2.Code, rec2.Body.String())
	}
	if seenSids[1] == seenSids[0] {
		t.Fatalf("turn 2 omitted instructions must rebuild fresh side chat, reused %s", seenSids[0])
	}
	if !strings.Contains(seenPrompts[1], "Use metric") || strings.Contains(seenPrompts[1], "Be terse") {
		t.Fatalf("turn 2 prompt mismatch:\n%s", seenPrompts[1])
	}

	// Turn 3: previous_response_id WITH identical instructions -> must continue s1 via delta.
	req3 := map[string]any{
		"model":                "muse-chat",
		"previous_response_id": resp1.ID,
		"instructions":         "Be terse",
		"input":                "Same",
	}
	rec3 := env.doJSON(http.MethodPost, "/v1/responses", req3, apiHeaders(env), false)
	if rec3.Code != http.StatusOK {
		t.Fatalf("turn 3: %d %s", rec3.Code, rec3.Body.String())
	}
	if seenSids[2] != seenSids[0] {
		t.Fatalf("turn 3 matching instructions expected continuation on %s, got %s", seenSids[0], seenSids[2])
	}

	// Unknown previous_response_id -> 400 previous_response_not_found.
	rec4 := env.doJSON(http.MethodPost, "/v1/responses", map[string]any{
		"model":                "muse-chat",
		"previous_response_id": "resp_missing",
		"input":                "Hi",
	}, apiHeaders(env), false)
	if rec4.Code != http.StatusBadRequest || !strings.Contains(rec4.Body.String(), "previous_response_not_found") {
		t.Fatalf("expected 400 previous_response_not_found, got %d %s", rec4.Code, rec4.Body.String())
	}

	// Streaming SSE events on /v1/responses + post-prose SSE error.
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			_ = onBefore()
		}
		if onDelta != nil {
			onDelta("Hello", true)
		}
		return muse.ChatResult{Text: "Hello"}, nil
	}
	rec5 := env.doJSON(http.MethodPost, "/v1/responses", map[string]any{
		"model":  "muse-chat",
		"stream": true,
		"input":  "stream test",
	}, apiHeaders(env), false)
	out5 := rec5.Body.String()
	for _, want := range []string{"event: response.created", "event: response.output_item.added", "event: response.output_text.delta", "event: response.completed"} {
		if !strings.Contains(out5, want) {
			t.Fatalf("missing %q in responses SSE:\n%s", want, out5)
		}
	}

	// Post-prose SSE error on /v1/responses.
	env.client.sendFn = func(ctx context.Context, sid, prompt string, onBefore func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
		if onBefore != nil {
			_ = onBefore()
		}
		if onDelta != nil {
			onDelta("Checking...", false)
			onDelta(`<muse_tool_call>bad</muse_tool_call>`, true)
		}
		return muse.ChatResult{Text: `Checking...<muse_tool_call>bad</muse_tool_call>`}, nil
	}
	rec6 := env.doJSON(http.MethodPost, "/v1/responses", map[string]any{
		"model":  "muse-code",
		"stream": true,
		"input":  "bad tool",
		"tools": []any{map[string]any{
			"type":       "function",
			"name":       "read_file",
			"parameters": map[string]any{"type": "object"},
		}},
		"tool_choice": "auto",
	}, apiHeaders(env), false)
	out6 := rec6.Body.String()
	if !strings.Contains(out6, "event: error") || !strings.Contains(out6, "event: response.failed") {
		t.Fatalf("expected event: error + response.failed, got:\n%s", out6)
	}
	assertNoSSEMarker(t, out6, "event: response.completed")
}

func TestImagesGenerations_URLAndB64(t *testing.T) {
	env := newTestEnv(t)

	// URL response + restart check (InFlight=false, Tainted=false).
	rec := env.doJSON(http.MethodPost, "/v1/images/generations", map[string]any{
		"model":           "muse-image",
		"prompt":          "a glowing lantern",
		"response_format": "url",
	}, apiHeaders(env), false)
	if rec.Code != http.StatusOK {
		t.Fatalf("url generation expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var urlResp struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &urlResp)
	if len(urlResp.Data) != 1 || !strings.Contains(urlResp.Data[0].URL, "/v1/media/img_") {
		t.Fatalf("unexpected url response: %s", rec.Body.String())
	}

	// Serve media without Bearer header.
	idx := strings.Index(urlResp.Data[0].URL, "/v1/media/")
	mediaRec := env.doJSON(http.MethodGet, urlResp.Data[0].URL[idx:], nil, nil, false)
	if mediaRec.Code != http.StatusOK || !bytes.HasPrefix(mediaRec.Body.Bytes(), []byte("\x89PNG")) {
		t.Fatalf("GET /v1/media failed: %d", mediaRec.Code)
	}

	// Stored record must be finalized: InFlight=false, Tainted=false.
	recs := env.store.Sessions()
	if len(recs) != 1 || recs[0].InFlight || recs[0].Tainted {
		t.Fatalf("expected finalized clean image record, got %+v", recs)
	}
	restarted, err := session.NewManager(env.store, env.client, 30, 24*time.Hour)
	if err != nil {
		t.Fatalf("restart NewManager: %v", err)
	}
	after := restarted.List()
	if len(after) != 1 || after[0].Tainted || after[0].InFlight {
		t.Fatalf("restart must keep Tainted=false, got %+v", after)
	}

	// b64_json response.
	recB64 := env.doJSON(http.MethodPost, "/v1/images/generations", map[string]any{
		"model":           "muse-image",
		"prompt":          "a crystal",
		"response_format": "b64_json",
	}, apiHeaders(env), false)
	if recB64.Code != http.StatusOK || !strings.Contains(recB64.Body.String(), `"b64_json"`) {
		t.Fatalf("b64_json failed: %d %s", recB64.Code, recB64.Body.String())
	}
}

func TestImagesGenerations_FailureInvalidatesAndRetires(t *testing.T) {
	env := newTestEnv(t)
	env.client.imageFn = func(ctx context.Context, sid, prompt string, onBefore func() error) (muse.ImageResult, error) {
		if onBefore != nil {
			_ = onBefore()
		}
		return muse.ImageResult{}, muse.ErrPresentationMissing
	}
	rec := env.doJSON(http.MethodPost, "/v1/images/generations", map[string]any{
		"model":  "muse-image",
		"prompt": "fail",
	}, apiHeaders(env), false)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("image failure expected 502, got %d: %s", rec.Code, rec.Body.String())
	}
	recs := env.store.Sessions()
	if len(recs) != 1 || !recs[0].Tainted || recs[0].InFlight {
		t.Fatalf("expected Tainted=true, InFlight=false, got %+v", recs)
	}
}

func TestImagesGenerations_CommitPersistenceErrorReturnsFailure(t *testing.T) {
	env := newTestEnv(t)
	env.ss.failMatch = func(list []store.SessionRecord) bool {
		for _, r := range list {
			if len(r.Turns) > 0 && !r.InFlight && !r.Tainted {
				return true
			}
		}
		return false
	}
	env.ss.failErr = errors.New("disk read-only")
	rec := env.doJSON(http.MethodPost, "/v1/images/generations", map[string]any{
		"model":  "muse-image",
		"prompt": "disk fail",
	}, apiHeaders(env), false)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("commit persistence failure expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
	recs := env.sessions.List()
	if len(recs) != 1 || !recs[0].Tainted {
		t.Fatalf("expected retired Tainted=true in memory on commit error, got %+v", recs)
	}
}

func TestImagesEdits_ExplicitErrorWhenUploadUnsupported(t *testing.T) {
	env := newTestEnv(t)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("prompt", "make it night")
	fw, _ := mw.CreateFormFile("image", "src.png")
	_, _ = fw.Write([]byte("pngdata"))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &body)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer "+env.cfg.APIKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("upload unsupported expected 501, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminCookiesAndSessions(t *testing.T) {
	env := newTestEnv(t)
	adm := map[string]string{"Authorization": "Bearer " + env.cfg.AdminKey}

	rec := env.doJSON(http.MethodPost, "/admin/account/cookies", map[string]any{
		"source": "extension",
		"cookies": []map[string]any{
			{"name": "hatch_sess", "value": "abc123", "expirationDate": 1893456000},
		},
	}, adm, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("update cookies: %d %s", rec.Code, rec.Body.String())
	}

	rec = env.doJSON(http.MethodPost, "/admin/account/test", nil, adm, false)
	if rec.Code != http.StatusOK || env.client.testConnCall != 1 {
		t.Fatalf("test connection: %d calls=%d", rec.Code, env.client.testConnCall)
	}

	rec = env.doJSON(http.MethodGet, "/admin/extension.zip", nil, adm, false)
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("extension.zip failed: %d len=%d", rec.Code, rec.Body.Len())
	}

	// Create one chat session, then delete it via admin API.
	env.doJSON(http.MethodPost, "/v1/chat/completions", chatReq(userMsg("hi")), apiHeaders(env), false)
	recs := env.sessions.List()
	if len(recs) != 1 {
		t.Fatalf("expected 1 session, got %d", len(recs))
	}
	rec = env.doJSON(http.MethodDelete, "/admin/sessions/"+recs[0].ID, nil, adm, false)
	if rec.Code != http.StatusOK || len(env.sessions.List()) != 0 {
		t.Fatalf("delete session failed: %d remaining=%d", rec.Code, len(env.sessions.List()))
	}
}

func TestAdminWakeMediaRotateAndHealth(t *testing.T) {
	env := newTestEnv(t)
	adm := map[string]string{"Authorization": "Bearer " + env.cfg.AdminKey}

	if rec := env.doJSON(http.MethodGet, "/healthz", nil, nil, false); rec.Code != http.StatusOK {
		t.Fatalf("/healthz: %d", rec.Code)
	}
	if rec := env.doJSON(http.MethodGet, "/readyz", nil, nil, false); rec.Code != http.StatusOK {
		t.Fatalf("/readyz: %d", rec.Code)
	}
	if rec := env.doJSON(http.MethodPost, "/admin/account/wake", nil, adm, false); rec.Code != http.StatusOK {
		t.Fatalf("/admin/account/wake: %d %s", rec.Code, rec.Body.String())
	}

	// Generate an image, list it in /admin/media, then delete it.
	if rec := env.doJSON(http.MethodPost, "/v1/images/generations", map[string]any{"model": "muse-image", "prompt": "star"}, apiHeaders(env), false); rec.Code != http.StatusOK {
		t.Fatalf("img gen: %d", rec.Code)
	}
	listRec := env.doJSON(http.MethodGet, "/admin/media", nil, adm, false)
	if listRec.Code != http.StatusOK {
		t.Fatalf("/admin/media: %d", listRec.Code)
	}
	var mediaResp struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &mediaResp)
	if len(mediaResp.Items) != 1 {
		t.Fatalf("expected 1 media item, got %+v", mediaResp.Items)
	}
	delRec := env.doJSON(http.MethodDelete, "/admin/media/"+mediaResp.Items[0].Name, nil, adm, false)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete media: %d %s", delRec.Code, delRec.Body.String())
	}

	// Rotate API key and verify old key fails while new key succeeds.
	oldAPIKey := env.cfg.APIKey
	rotRec := env.doJSON(http.MethodPost, "/admin/keys/rotate", map[string]any{"target": "api"}, adm, false)
	if rotRec.Code != http.StatusOK {
		t.Fatalf("rotate key: %d %s", rotRec.Code, rotRec.Body.String())
	}
	var rotResp struct {
		APIKey string `json:"api_key"`
	}
	_ = json.Unmarshal(rotRec.Body.Bytes(), &rotResp)
	if rotResp.APIKey == "" || rotResp.APIKey == oldAPIKey {
		t.Fatalf("expected fresh api key, got %q", rotResp.APIKey)
	}
	if r := env.doJSON(http.MethodGet, "/v1/models", nil, map[string]string{"Authorization": "Bearer " + oldAPIKey}, false); r.Code != http.StatusUnauthorized {
		t.Fatalf("old api key expected 401, got %d", r.Code)
	}
	if r := env.doJSON(http.MethodGet, "/v1/models", nil, map[string]string{"Authorization": "Bearer " + rotResp.APIKey}, false); r.Code != http.StatusOK {
		t.Fatalf("new api key expected 200, got %d", r.Code)
	}
}
