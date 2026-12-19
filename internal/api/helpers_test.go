package api_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"muse-bridge/internal/api"
	"muse-bridge/internal/config"
	"muse-bridge/internal/media"
	"muse-bridge/internal/muse"
	"muse-bridge/internal/session"
	"muse-bridge/internal/store"
)

type fakeMuseClient struct {
	mu           sync.Mutex
	nextSideID   int
	startedIDs   []string
	deletedIDs   []string
	sendCalls    int
	cancelCalls  []string
	imageCalls   int
	status       muse.StatusSnapshot
	testConnCall int

	startFn  func(ctx context.Context, title string) (string, error)
	deleteFn func(ctx context.Context, sessionID string) error
	sendFn   func(ctx context.Context, sessionID, prompt string, onBeforeSend func() error, onDelta func(string, bool)) (muse.ChatResult, error)
	imageFn  func(ctx context.Context, sessionID, prompt string, onBeforeSend func() error) (muse.ImageResult, error)
	uploadFn func(ctx context.Context, path string, data []byte) error
	testFn   func(ctx context.Context) (muse.StatusSnapshot, error)
	wakeFn   func(ctx context.Context) (muse.StatusSnapshot, error)
}

func newFakeMuse() *fakeMuseClient {
	return &fakeMuseClient{
		status: muse.StatusSnapshot{
			Connected:     true,
			HasCookies:    true,
			VMID:          "vm-1",
			VMState:       "RUNNING",
			SessionStatus: "ok",
		},
	}
}

func (f *fakeMuseClient) Status() muse.StatusSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeMuseClient) UpdateCookies(ctx context.Context, cookies map[string]string, expires map[string]int64, fromExt bool) (muse.StatusSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status.HasCookies = len(cookies) > 0
	if fromExt {
		f.status.LastExtSyncAt = time.Now().UTC()
	}
	return f.status, nil
}

func (f *fakeMuseClient) RenewAndWake(ctx context.Context) (muse.StatusSnapshot, error) {
	if f.wakeFn != nil {
		return f.wakeFn(ctx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status.LastRenewedAt = time.Now().UTC()
	return f.status, nil
}

func (f *fakeMuseClient) TestConnection(ctx context.Context) (muse.StatusSnapshot, error) {
	f.mu.Lock()
	f.testConnCall++
	f.mu.Unlock()
	if f.testFn != nil {
		return f.testFn(ctx)
	}
	return f.Status(), nil
}

func (f *fakeMuseClient) StartSideChat(ctx context.Context, title string) (string, error) {
	if f.startFn != nil {
		id, err := f.startFn(ctx, title)
		if err == nil {
			f.mu.Lock()
			f.startedIDs = append(f.startedIDs, id)
			f.mu.Unlock()
		}
		return id, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextSideID++
	id := "muse-side-" + itoa(f.nextSideID)
	f.startedIDs = append(f.startedIDs, id)
	return id, nil
}

func (f *fakeMuseClient) DeleteSideChat(ctx context.Context, sessionID string) error {
	f.mu.Lock()
	f.deletedIDs = append(f.deletedIDs, sessionID)
	f.mu.Unlock()
	if f.deleteFn != nil {
		return f.deleteFn(ctx, sessionID)
	}
	return nil
}

func (f *fakeMuseClient) SendChat(ctx context.Context, sessionID, prompt string, onBeforeSend func() error, onDelta func(string, bool)) (muse.ChatResult, error) {
	f.mu.Lock()
	f.sendCalls++
	fn := f.sendFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, sessionID, prompt, onBeforeSend, onDelta)
	}
	if onBeforeSend != nil {
		if err := onBeforeSend(); err != nil {
			return muse.ChatResult{}, err
		}
	}
	if onDelta != nil {
		onDelta("ok", true)
	}
	return muse.ChatResult{MessageID: "msg-1", Seq: 1, Text: "ok"}, nil
}

func (f *fakeMuseClient) GenerateImage(ctx context.Context, sessionID, prompt string, onBeforeSend func() error) (muse.ImageResult, error) {
	f.mu.Lock()
	f.imageCalls++
	fn := f.imageFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, sessionID, prompt, onBeforeSend)
	}
	if onBeforeSend != nil {
		if err := onBeforeSend(); err != nil {
			return muse.ImageResult{}, err
		}
	}
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	return muse.ImageResult{Data: pngBytes, MIME: "image/png", Width: 512, Height: 512}, nil
}

func (f *fakeMuseClient) UploadWorkspaceFile(ctx context.Context, path string, data []byte) error {
	if f.uploadFn != nil {
		return f.uploadFn(ctx, path, data)
	}
	return muse.ErrUploadUnsupported
}

func (f *fakeMuseClient) CancelTurn(_ context.Context, sessionID string) error {
	f.mu.Lock()
	f.cancelCalls = append(f.cancelCalls, sessionID)
	f.mu.Unlock()
	return nil
}

func (f *fakeMuseClient) Close() error { return nil }

func (f *fakeMuseClient) sendCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sendCalls
}

func (f *fakeMuseClient) startedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.startedIDs)
}

type faultSessionStore struct {
	inner     *store.Store
	mu        sync.Mutex
	failNext  int
	failMatch func([]store.SessionRecord) bool
	failErr   error
}

func (s *faultSessionStore) Sessions() []store.SessionRecord {
	return s.inner.Sessions()
}

func (s *faultSessionStore) SaveSessions(list []store.SessionRecord) error {
	s.mu.Lock()
	shouldFail := false
	if s.failMatch != nil && s.failMatch(list) {
		shouldFail = true
	} else if s.failNext > 0 {
		s.failNext--
		shouldFail = true
	}
	err := s.failErr
	s.mu.Unlock()
	if shouldFail {
		if err == nil {
			err = errors.New("disk write error")
		}
		return err
	}
	return s.inner.SaveSessions(list)
}

type testEnv struct {
	cfg      *config.Config
	store    *store.Store
	ss       *faultSessionStore
	client   *fakeMuseClient
	sessions *session.Manager
	media    *media.Manager
	handler  http.Handler
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st, err := store.Open(dir, 50)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	ss := &faultSessionStore{inner: st}
	client := newFakeMuse()
	mgr, err := session.NewManager(ss, client, 30, 24*time.Hour)
	if err != nil {
		t.Fatalf("session.NewManager: %v", err)
	}
	med, err := media.NewManager(dir+"/media", 7*24*time.Hour)
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	dash := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<html><body>dashboard</body></html>")},
	}
	handler := api.NewHandler(api.ServerDeps{
		Config:       cfg,
		Store:        st,
		Client:       client,
		Sessions:     mgr,
		Media:        med,
		DashboardFS:  dash,
		ExtensionZip: []byte("PK\x03\x04zipbytes"),
	})
	return &testEnv{
		cfg:      cfg,
		store:    st,
		ss:       ss,
		client:   client,
		sessions: mgr,
		media:    med,
		handler:  handler,
	}
}

func (e *testEnv) doJSON(method, path string, body any, headers map[string]string, useTLS bool) *httptest.ResponseRecorder {
	var rdr io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.RemoteAddr = "127.0.0.1:12345"
	if useTLS {
		req.TLS = &tls.ConnectionState{}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func assertNoSSEMarker(t *testing.T, body, forbidden string) {
	t.Helper()
	if strings.Contains(body, forbidden) {
		t.Fatalf("unexpected marker %q in SSE body:\n%s", forbidden, body)
	}
}
