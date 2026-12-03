package muse

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"muse-bridge/internal/store"
)

func TestStartAndDeleteSideChat(t *testing.T) {
	vm := &fakeVM{}
	d, _, up := newSessionTestClient(t, vm)

	sid, err := d.StartSideChat(context.Background(), "VS Code session")
	if err != nil {
		t.Fatalf("StartSideChat: %v", err)
	}
	if sid != "sess-new" {
		t.Fatalf("session id = %q", sid)
	}
	vm.mu.Lock()
	if len(vm.renamed) != 1 {
		t.Fatalf("renames = %v", vm.renamed)
	}
	var rename map[string]any
	_ = json.Unmarshal([]byte(vm.renamed[0]), &rename)
	vm.mu.Unlock()
	if rename["session_id"] != "sess-new" || rename["title"] != "VS Code session" {
		t.Fatalf("rename body = %v", rename)
	}
	var startBody map[string]any
	for _, r := range up.requestsSnapshot() {
		if r.Path == "/session/start" {
			_ = json.Unmarshal(r.Body, &startBody)
		}
	}
	params, _ := startBody["params"].(map[string]any)
	if params["origin"] != "fresh" || params["lifecycle"] != "persistent" {
		t.Fatalf("session.start body = %v", startBody)
	}
	if startBody["method"] != "/api/session/start" {
		t.Fatalf("session.start method = %v", startBody["method"])
	}

	if err := d.DeleteSideChat(context.Background(), "sess-new"); err != nil {
		t.Fatalf("DeleteSideChat: %v", err)
	}
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if len(vm.deleted) != 1 {
		t.Fatalf("deletes = %v", vm.deleted)
	}
}

func TestUploadWorkspaceFile_MapsUnsupportedToSentinel(t *testing.T) {
	vm := &fakeVM{uploadFail: true}
	d, _, _ := newSessionTestClient(t, vm)
	err := d.UploadWorkspaceFile(context.Background(), "inbox/a.png", []byte("x"))
	if !errors.Is(err, ErrUploadUnsupported) {
		t.Fatalf("err = %v, want ErrUploadUnsupported", err)
	}
}

func TestSendChat_CancelSendsChatCancel(t *testing.T) {
	vm := &fakeVM{history: func(string, int) []fakeHistoryEvent { return nil }}
	d, _, up := newSessionTestClient(t, vm)
	d.cfg.PollInterval = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	_, err := d.SendChat(ctx, "sess-cancel", "hi", func() error { return nil }, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// chat.cancel is fire-and-forget, so allow the upstream goroutine a
	// moment to record it before asserting.
	var cancelBody []byte
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range up.requestsSnapshot() {
			if r.Path == "/chat/cancel" {
				cancelBody = r.Body
			}
		}
		if cancelBody != nil {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if cancelBody == nil {
		t.Fatalf("chat.cancel was never sent for the cancelled turn")
	}
	if len(cancelBody) == 0 {
		t.Fatalf("chat.cancel had an empty body")
	}
}

func TestChatOperationsRejectEmptySessionID(t *testing.T) {
	vm := &fakeVM{}
	d, _, up := newSessionTestClient(t, vm)

	type chatCall struct {
		name string
		call func() error
	}
	calls := []chatCall{
		{"SendChat", func() error {
			_, err := d.SendChat(context.Background(), "", "hi", nil, nil)
			return err
		}},
		{"GenerateImage", func() error {
			_, err := d.GenerateImage(context.Background(), "", "cat", nil)
			return err
		}},
		{"DeleteSideChat", func() error {
			return d.DeleteSideChat(context.Background(), "")
		}},
	}
	for _, c := range calls {
		if err := c.call(); err == nil {
			t.Fatalf("%s accepted an empty session id, which would target the main chat", c.name)
		}
	}
	for _, r := range up.requestsSnapshot() {
		if r.Path == "/chat/stream" || strings.HasPrefix(r.Path, "/chat/history") {
			t.Fatalf("%s issued an unscoped upstream chat request", r.Path)
		}
	}
}

func TestTestConnection_VerifiesTunnelWithOneHistoryRead(t *testing.T) {
	vm := &fakeVM{history: func(string, int) []fakeHistoryEvent {
		return []fakeHistoryEvent{{Seq: 1, Name: "message.user"}}
	}}
	d, st, up := newSessionTestClient(t, vm)
	if _, err := d.StartSideChat(context.Background(), "probe"); err != nil {
		t.Fatalf("StartSideChat: %v", err)
	}

	snap, err := d.TestConnection(context.Background())
	if err != nil {
		t.Fatalf("TestConnection: %v", err)
	}
	if !snap.Connected || !snap.HasCookies {
		t.Fatalf("snapshot = %+v", snap)
	}

	var historyReads, streamWrites int
	for _, r := range up.requestsSnapshot() {
		switch {
		case strings.HasPrefix(r.Path, "/chat/history"):
			historyReads++
		case r.Path == "/chat/stream":
			streamWrites++
		}
	}
	if historyReads != 1 {
		t.Fatalf("history reads = %d, want exactly 1", historyReads)
	}
	if streamWrites != 0 {
		t.Fatalf("TestConnection wrote %d chat.stream prompts; it must not spend chat quota", streamWrites)
	}
	if acct := st.Account(); acct.LastRenewedAt.IsZero() {
		t.Fatalf("renewal timestamp was not persisted")
	}
}

func TestRenewAndWake_RotatesAndPersistsCookies(t *testing.T) {
	var wakeCalls int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session":
			http.SetCookie(w, &http.Cookie{Name: "hatch_sess", Value: "fresh", Path: "/"})
			state := "SLEEPING"
			if atomic.LoadInt32(&wakeCalls) > 0 {
				state = "RUNNING"
			}
			writeJSON(w, map[string]any{"vm_id": "vm-9", "vm_state": state})
		case "/api/auth/check":
			writeJSON(w, map[string]any{"access_token": "at"})
		case "/api/hatch/vm/wake":
			atomic.AddInt32(&wakeCalls, 1)
			writeJSON(w, map[string]any{"ok": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	d, st := newTestDirectClient(t)
	if err := st.SaveAccount(store.AccountState{Cookies: map[string]string{"hatch_sess": "old"}}); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}
	d.auth.baseURL = srv.URL
	d.auth.tlsConfig = testTLSConfig(t, srv)

	if _, err := d.RenewAndWake(context.Background()); err != nil {
		t.Fatalf("RenewAndWake: %v", err)
	}
	acct := st.Account()
	if acct.Cookies["hatch_sess"] != "fresh" {
		t.Fatalf("cookie not rotated: %v", acct.Cookies)
	}
	if acct.VMID != "vm-9" || acct.VMState != "RUNNING" {
		t.Fatalf("account vm = %q %q", acct.VMID, acct.VMState)
	}
	if atomic.LoadInt32(&wakeCalls) != 1 {
		t.Fatalf("wake calls = %d, want 1 (only while sleeping)", wakeCalls)
	}
	// A second renewal must not wake a running VM again.
	if _, err := d.RenewAndWake(context.Background()); err != nil {
		t.Fatalf("second RenewAndWake: %v", err)
	}
	if atomic.LoadInt32(&wakeCalls) != 1 {
		t.Fatalf("wake calls after a RUNNING renewal = %d, want 1", wakeCalls)
	}
}

func TestRenewAndWake_AuthRejectionIsSentinel(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	d, st := newTestDirectClient(t)
	if err := st.SaveAccount(store.AccountState{Cookies: map[string]string{"hatch_sess": "expired"}}); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}
	d.auth.baseURL = srv.URL
	d.auth.tlsConfig = testTLSConfig(t, srv)

	_, err := d.RenewAndWake(context.Background())
	if !errors.Is(err, ErrAuthRejected) {
		t.Fatalf("err = %v, want ErrAuthRejected", err)
	}
}

func TestRenewAndWake_NoCookiesIsAuthRejected(t *testing.T) {
	d, _ := newTestDirectClient(t)
	if _, err := d.RenewAndWake(context.Background()); !errors.Is(err, ErrAuthRejected) {
		t.Fatalf("err = %v, want ErrAuthRejected", err)
	}
}

func TestDial_AutoWakesAndRefreshesSessionOnVMUnavailable(t *testing.T) {
	var (
		sessionCalls int32
		wakeCalls    int32
		hatchCalls   int32
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session":
			atomic.AddInt32(&sessionCalls, 1)
			http.SetCookie(w, &http.Cookie{Name: "hatch_sess", Value: "rotated-after-wake", Path: "/"})
			writeJSON(w, map[string]any{"vm_id": "vm-fresh", "vm_state": "UNKNOWN", "status": "assigned"})
		case "/api/auth/check":
			writeJSON(w, map[string]any{"access_token": "at-1"})
		case "/api/hatch/token":
			n := atomic.AddInt32(&hatchCalls, 1)
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("AsyncSocketException: reset"))
				return
			}
			writeJSON(w, map[string]any{"token": "hatch-tok-2"})
		case "/api/hatch/vm/wake":
			atomic.AddInt32(&wakeCalls, 1)
			writeJSON(w, map[string]any{"ok": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	vm := &fakeVM{}
	d, st, up := newSessionTestClient(t, vm)
	d.dropTunnel()
	d.dialOverride = nil
	if err := st.SaveAccount(store.AccountState{
		Cookies: map[string]string{"hatch_sess": "initial"},
		VMID:    "vm-stale",
	}); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}
	d.auth.baseURL = srv.URL
	d.auth.tlsConfig = testTLSConfig(t, srv)
	d.noiseURLFn = func(vmID, hatch string) string {
		if vmID != "vm-fresh" || hatch != "hatch-tok-2" {
			t.Errorf("noise dial got vm=%q hatch=%q, want vm-fresh/hatch-tok-2", vmID, hatch)
		}
		return up.url()
	}

	if _, err := d.TestConnection(context.Background()); err != nil {
		t.Fatalf("TestConnection after 503 auto-wake: %v", err)
	}
	if atomic.LoadInt32(&wakeCalls) == 0 {
		t.Fatalf("expected /api/hatch/vm/wake to be called on ErrVMUnavailable")
	}
	if atomic.LoadInt32(&sessionCalls) == 0 {
		t.Fatalf("expected /api/session refresh on ErrVMUnavailable")
	}
	acct := st.Account()
	if acct.VMID != "vm-fresh" || acct.Cookies["hatch_sess"] != "rotated-after-wake" {
		t.Fatalf("account not refreshed: %+v", acct)
	}
}
