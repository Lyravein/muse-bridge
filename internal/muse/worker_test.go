package muse

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorker_CancelReleasesQueueAndSendsCancel(t *testing.T) {
	vm := &fakeVM{history: func(sessionID string, poll int) []fakeHistoryEvent {
		if sessionID != "sess-B" {
			return nil
		}
		if poll == 1 {
			return []fakeHistoryEvent{{Seq: 1, Name: "message.user"}}
		}
		return []fakeHistoryEvent{
			{Seq: 1, Name: "message.user"},
			{Seq: 2, Name: "message.assistant", MessageID: "mB", DisplayText: "B done", Status: "completed"},
		}
	}}
	d, _, up := newSessionTestClient(t, vm)
	d.cfg.PollInterval = 5 * time.Millisecond

	var secondRan int32
	ctxA, cancelA := context.WithCancel(context.Background())
	doneA := make(chan error, 1)
	go func() {
		_, err := d.SendChat(ctxA, "sess-A", "first", func() error { return nil }, nil)
		doneA <- err
	}()

	// Wait until A is polling so B is queued behind it.
	deadline := time.Now().Add(2 * time.Second)
	for vm.pollCount("sess-A") == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	doneB := make(chan error, 1)
	go func() {
		_, err := d.SendChat(context.Background(), "sess-B", "second", func() error {
			atomic.StoreInt32(&secondRan, 1)
			return nil
		}, nil)
		doneB <- err
	}()

	cancelA()
	select {
	case err := <-doneA:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("A err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("request A did not return after cancellation")
	}

	select {
	case err := <-doneB:
		if err != nil {
			t.Fatalf("B err = %v (sess-B polls=%d, sess-A polls=%d)", err, vm.pollCount("sess-B"), vm.pollCount("sess-A"))
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("request B did not start after A released the queue")
	}
	if atomic.LoadInt32(&secondRan) != 1 {
		t.Fatalf("request B never reached onBeforeSend")
	}

	vm.mu.Lock()
	cancelled := vm.cancelled
	vm.mu.Unlock()
	if cancelled == 0 {
		t.Fatalf("chat.cancel was never sent")
	}
	var cancelBody map[string]any
	for _, r := range up.requestsSnapshot() {
		if r.Path == "/chat/cancel" {
			_ = json.Unmarshal(r.Body, &cancelBody)
		}
	}
	if cancelBody["session_id"] != "sess-A" {
		t.Fatalf("chat.cancel session = %v, want sess-A", cancelBody["session_id"])
	}
}

func TestWorker_AutoReconnectsOnlyBeforeSendWrite(t *testing.T) {
	vm := &fakeVM{history: func(_ string, poll int) []fakeHistoryEvent {
		if poll == 1 {
			return []fakeHistoryEvent{{Seq: 5, Name: "message.user"}}
		}
		return []fakeHistoryEvent{
			{Seq: 5, Name: "message.user"},
			{Seq: 6, Name: "message.assistant", MessageID: "m6", DisplayText: "done", Status: "completed"},
		}
	}}
	d, _, up := newSessionTestClient(t, vm)
	d.cfg.PollInterval = time.Millisecond

	// The first tunnel dies during the baseline history read, which happens
	// strictly before onBeforeSend, so a pre-send reconnect is safe.
	var dropped int32
	up.dropHook = func(r recordedRequest) bool {
		if strings.HasPrefix(r.Path, "/chat/history") && atomic.CompareAndSwapInt32(&dropped, 0, 1) {
			return true
		}
		return false
	}

	var beforeSendCalls int32
	result, err := d.SendChat(context.Background(), "sess-R", "hi", func() error {
		atomic.AddInt32(&beforeSendCalls, 1)
		return nil
	}, nil)
	if err != nil {
		t.Fatalf("SendChat: %v", err)
	}
	if result.Text != "done" {
		t.Fatalf("result = %+v", result)
	}
	if got := atomic.LoadInt32(&beforeSendCalls); got != 1 {
		t.Fatalf("onBeforeSend calls = %d, want exactly 1 (reconnect happened pre-send)", got)
	}
}

func TestWorker_NoAutoReplayWhenSendWriteFails(t *testing.T) {
	vm := &fakeVM{history: func(string, int) []fakeHistoryEvent { return []fakeHistoryEvent{{Seq: 1, Name: "message.user"}} }}
	d, _, up := newSessionTestClient(t, vm)
	d.cfg.PollInterval = time.Millisecond

	// Drop the socket right after the chat.stream write is received, which is
	// the possibly-dispatched boundary: the VM may already be answering.
	vm.onStream = func() { atomic.StoreInt32(&up.dropsAfterWrite, 1) }

	var streamWrites int32
	baseHandle := vm.handle
	up.handle = func(r recordedRequest) (int, []byte, [][2]string) {
		if r.Path == "/chat/stream" {
			atomic.AddInt32(&streamWrites, 1)
		}
		return baseHandle(r)
	}

	var beforeSendCalls int32
	_, err := d.SendChat(context.Background(), "sess-D", "hi", func() error {
		atomic.AddInt32(&beforeSendCalls, 1)
		return nil
	}, nil)
	if err == nil {
		t.Fatalf("expected an error after the socket died mid-send")
	}
	if !errors.Is(err, ErrPossiblyDispatched) {
		t.Fatalf("err = %v, want ErrPossiblyDispatched", err)
	}
	if got := atomic.LoadInt32(&beforeSendCalls); got != 1 {
		t.Fatalf("onBeforeSend calls = %d, want exactly 1", got)
	}
	if got := atomic.LoadInt32(&streamWrites); got != 1 {
		t.Fatalf("chat.stream writes = %d, want exactly 1 (no replay)", got)
	}
}

func TestWorker_FIFOOrderAndDepth(t *testing.T) {
	vm := &fakeVM{history: func(string, int) []fakeHistoryEvent { return nil }}
	d, _, _ := newSessionTestClient(t, vm)

	var (
		mu    sync.Mutex
		order []string
	)
	var wg sync.WaitGroup
	for _, name := range []string{"a", "b", "c"} {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			err := d.run(context.Background(), func(ctx context.Context, tun Tunnel) error {
				mu.Lock()
				order = append(order, name)
				mu.Unlock()
				return nil
			})
			if err != nil {
				t.Errorf("run %s: %v", name, err)
			}
		}(name)
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(order) != 3 {
		t.Fatalf("ran %d operations, want 3", len(order))
	}
	for i := 1; i < len(order); i++ {
		if order[i] == order[i-1] {
			t.Fatalf("duplicate execution: %v", order)
		}
	}
	if depth := d.w.depth(); depth != 0 {
		t.Fatalf("queue depth = %d after drain, want 0", depth)
	}
}

func TestWorker_CancelledWhileQueuedNeverRuns(t *testing.T) {
	vm := &fakeVM{history: func(string, int) []fakeHistoryEvent { return nil }}
	d, _, _ := newSessionTestClient(t, vm)

	release := make(chan struct{})
	started := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- d.run(context.Background(), func(ctx context.Context, tun Tunnel) error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started

	ctx, cancel := context.WithCancel(context.Background())
	var secondRan int32
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- d.run(ctx, func(ctx context.Context, tun Tunnel) error {
			atomic.StoreInt32(&secondRan, 1)
			return nil
		})
	}()
	cancel()
	if err := <-secondDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("queued-cancel err = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first err = %v", err)
	}
	if atomic.LoadInt32(&secondRan) != 0 {
		t.Fatalf("cancelled queued job executed")
	}
}

func TestWorker_UpdateCookiesMidChatDoesNotKillActiveTunnel(t *testing.T) {
	vm := &fakeVM{history: func(_ string, poll int) []fakeHistoryEvent {
		if poll <= 2 {
			return []fakeHistoryEvent{{Seq: 1, Name: "message.user"}}
		}
		return []fakeHistoryEvent{
			{Seq: 1, Name: "message.user"},
			{Seq: 2, Name: "message.assistant", MessageID: "m2", DisplayText: "alive", Status: "completed"},
		}
	}}
	d, _, _ := newSessionTestClient(t, vm)
	d.cfg.PollInterval = 15 * time.Millisecond

	var dials int32
	origDial := d.dialOverride
	d.dialOverride = func(ctx context.Context) (Tunnel, error) {
		atomic.AddInt32(&dials, 1)
		return origDial(ctx)
	}

	done := make(chan error, 1)
	var text string
	go func() {
		r, err := d.SendChat(context.Background(), "sess-sync", "hi", nil, nil)
		text = r.Text
		done <- err
	}()

	// Wait until SendChat is actively polling on poll 1, then push extension cookies concurrently.
	deadline := time.Now().Add(2 * time.Second)
	for vm.pollCount("sess-sync") == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if _, err := d.UpdateCookies(context.Background(), map[string]string{"hatch_sess": "rotated-ext"}, nil, true); err != nil {
		t.Fatalf("UpdateCookies: %v", err)
	}

	if err := <-done; err != nil {
		t.Fatalf("SendChat interrupted by UpdateCookies: %v", err)
	}
	if text != "alive" {
		t.Fatalf("text = %q, want alive", text)
	}

	// Subsequent job must reconnect lazily to pick up updated cookies.
	if _, err := d.StartSideChat(context.Background(), "after-sync"); err != nil {
		t.Fatalf("StartSideChat after sync: %v", err)
	}
	if atomic.LoadInt32(&dials) < 1 {
		t.Fatalf("expected subsequent job to dial fresh tunnel after cookie update, dials=%d", atomic.LoadInt32(&dials))
	}
}
