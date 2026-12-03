package muse

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"muse-bridge/internal/store"
)

// fakeHistoryEvent is one fake chat.history entry.
type fakeHistoryEvent struct {
	Seq              int64
	Name             string
	MessageID        string
	ReplyToMessageID string
	DisplayText      string
	Status           string
	Presentations    []fakePresentation
}

type fakePresentation struct {
	Kind      string
	MessageID string
	Images    []fakePresentationImage
}

type fakePresentationImage struct {
	MIMEType string
	Width    int
	Height   int
	Caption  string
	Path     string
}

func (p fakePresentation) MarshalJSON() ([]byte, error) {
	images := make([]map[string]any, 0, len(p.Images))
	for _, im := range p.Images {
		images = append(images, map[string]any{
			"mime_type": im.MIMEType,
			"width":     im.Width,
			"height":    im.Height,
			"caption":   im.Caption,
			"variants":  map[string]any{"original": "sandbox://" + im.Path},
		})
	}
	return json.Marshal(map[string]any{
		"kind":       p.Kind,
		"message_id": p.MessageID,
		"data":       map[string]any{"images": images},
	})
}

func (e fakeHistoryEvent) toJSON() map[string]any {
	payload := map[string]any{}
	if e.MessageID != "" {
		payload["message_id"] = e.MessageID
	}
	if e.DisplayText != "" {
		payload["display_text"] = e.DisplayText
		payload["content"] = e.DisplayText
	}
	if e.Status != "" {
		payload["status"] = e.Status
	}
	ev := map[string]any{
		"seq":        e.Seq,
		"event_name": e.Name,
		"payload":    payload,
	}
	if e.ReplyToMessageID != "" {
		ev["reply_to_message_id"] = e.ReplyToMessageID
	}
	if len(e.Presentations) > 0 {
		payload["role"] = "assistant"
		ev["event_name"] = "delta.presentation"
		ev["payload"] = e.Presentations[0]
	}
	return ev
}

// fakeVM is a scriptable chat.history responder keyed by poll count.
type fakeVM struct {
	mu        sync.Mutex
	polls     int
	sessPolls map[string]int
	history   func(sessionID string, poll int) []fakeHistoryEvent
	media     map[string][]byte
	mediaErr  error
	onStream  func()
	// streamErr responds to chat.stream with this status when non-zero.
	streamStatus int

	streamed   int
	cancelled  int
	renamed    []string
	deleted    []string
	uploadFail bool
}

func (f *fakeVM) pollCount(sessionID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessPolls[sessionID]
}

func (f *fakeVM) recordStream() {
	f.mu.Lock()
	f.streamed++
	fn := f.onStream
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (f *fakeVM) handle(req recordedRequest) (int, []byte, [][2]string) {
	basePath := req.Path
	if u, err := url.Parse(req.Path); err == nil && u.Path != "" {
		basePath = u.Path
	}
	switch basePath {
	case "/session/start":
		return 200, []byte(`{"ok":true,"result":{"session_id":"sess-new"}}`), nil
	case "/session/rename":
		f.mu.Lock()
		f.renamed = append(f.renamed, string(req.Body))
		f.mu.Unlock()
		return 200, []byte(`{"ok":true}`), nil
	case "/session/delete":
		f.mu.Lock()
		f.deleted = append(f.deleted, string(req.Body))
		f.mu.Unlock()
		return 200, []byte(`{"ok":true}`), nil
	case "/chat/cancel":
		f.mu.Lock()
		f.cancelled++
		f.mu.Unlock()
		return 200, []byte(`{"ok":true}`), nil
	case "/chat/stream":
		f.recordStream()
		if f.streamStatus != 0 {
			return f.streamStatus, []byte(`{"error":"stream rejected"}`), nil
		}
		return 200, []byte(`{"ok":true}`), nil
	case "/chat/history":
		return f.historyReply(req)
	}
	if path, ok := trimRawPath(req.Path); ok {
		f.mu.Lock()
		data, present := f.media[path]
		err := f.mediaErr
		f.mu.Unlock()
		if err != nil {
			return 500, []byte(`{"error":"media failure"}`), nil
		}
		if !present {
			return 404, []byte(`{"error":"not found"}`), nil
		}
		return 200, data, [][2]string{{"content-type", "image/png"}}
	}
	if req.Path == "/fs/write" {
		if f.uploadFail {
			return 501, []byte(`{"error":"unsupported"}`), nil
		}
		return 200, []byte(`{"ok":true}`), nil
	}
	return 404, []byte(`{"error":"unexpected path"}`), nil
}

func trimRawPath(path string) (string, bool) {
	const prefix = "/media/raw/"
	if len(path) > len(prefix) && path[:len(prefix)] == prefix {
		return path[len(prefix):], true
	}
	return "", false
}

func (f *fakeVM) historyReply(req recordedRequest) (int, []byte, [][2]string) {
	sessionID := ""
	if u, err := url.Parse(req.Path); err == nil {
		sessionID = u.Query().Get("session_id")
	}
	if sessionID == "" {
		var scope map[string]any
		if err := json.Unmarshal(req.Body, &scope); err == nil {
			if s, ok := scope["session_id"].(string); ok {
				sessionID = s
			}
		}
	}
	f.mu.Lock()
	f.polls++
	if f.sessPolls == nil {
		f.sessPolls = map[string]int{}
	}
	f.sessPolls[sessionID]++
	poll := f.sessPolls[sessionID]
	hist := f.history
	f.mu.Unlock()
	events := []fakeHistoryEvent{}
	if hist != nil {
		events = hist(sessionID, poll)
	}
	rows := make([]map[string]any, 0, len(events))
	for _, e := range events {
		rows = append(rows, e.toJSON())
	}
	body, err := json.Marshal(map[string]any{"ok": true, "result": map[string]any{"chat_events": rows}})
	if err != nil {
		return 500, []byte(`{"error":"marshal"}`), nil
	}
	return 200, body, nil
}

// newSessionTestClient wires a DirectClient to the fake upstream.
func newSessionTestClient(t *testing.T, vm *fakeVM) (*DirectClient, *store.Store, *noiseUpstream) {
	t.Helper()
	d, st := newTestDirectClient(t)
	if err := st.SaveAccount(store.AccountState{
		Cookies: map[string]string{"hatch_sess": "abc"},
		VMID:    "vm-1",
		NodeID:  "node-1",
	}); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}
	up := newNoiseUpstream(t, d.codec)
	up.handle = vm.handle
	d.tunnel = mustDial(t, up.url(), d.codec)
	d.dialOverride = func(context.Context) (Tunnel, error) { return mustDial(t, up.url(), d.codec), nil }
	attachStubAuth(t, d)
	return d, st, up
}

// attachStubAuth points the HTTPS bootstrap at an in-process TLS server so
// tests never reach muse.ai.
func attachStubAuth(t *testing.T, d *DirectClient) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session":
			writeJSON(w, map[string]any{"vm_id": "vm-1", "vm_state": "RUNNING", "status": "ok"})
		case "/api/auth/check":
			writeJSON(w, map[string]any{"access_token": "stub-token"})
		case "/api/hatch/token":
			writeJSON(w, map[string]any{"token": "stub-hatch"})
		case "/api/hatch/vm/wake":
			writeJSON(w, map[string]any{"ok": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	d.auth.baseURL = srv.URL
	d.auth.tlsConfig = testTLSConfig(t, srv)
	d.auth.client = &http.Client{Transport: d.auth.transport()}
}

func mustDial(t *testing.T, url string, codec *Codec) Tunnel {
	t.Helper()
	tun, err := DialNoise(context.Background(), url, codec, DialOptions{HandshakeTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("DialNoise: %v", err)
	}
	t.Cleanup(func() { _ = tun.Close() })
	return tun
}
