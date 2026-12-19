package muse

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
)

func TestSendChat_FiltersProactivePushesAndPollsHistory(t *testing.T) {
	vm := &fakeVM{history: func(_ string, poll int) []fakeHistoryEvent {
		switch {
		case poll == 1:
			return []fakeHistoryEvent{{Seq: 10, Name: "message.user", DisplayText: "hi"}}
		case poll == 2:
			return []fakeHistoryEvent{
				{Seq: 10, Name: "message.user", DisplayText: "hi"},
				{Seq: 11, Name: "message.assistant", DisplayText: "unrelated push", Status: "completed", ReplyToMessageID: "msg-push"},
			}
		case poll == 3:
			return []fakeHistoryEvent{
				{Seq: 10, Name: "message.user", DisplayText: "hi"},
				{Seq: 11, Name: "message.assistant", DisplayText: "unrelated push", Status: "completed", ReplyToMessageID: "msg-push"},
				{Seq: 12, Name: "message.assistant", MessageID: "msg-12", DisplayText: "Hel"},
			}
		default:
			return []fakeHistoryEvent{
				{Seq: 10, Name: "message.user", DisplayText: "hi"},
				{Seq: 11, Name: "message.assistant", DisplayText: "unrelated push", Status: "completed", ReplyToMessageID: "msg-push"},
				{Seq: 12, Name: "message.assistant", MessageID: "msg-12", DisplayText: "Hello there", Status: "completed"},
			}
		}
	}}

	d, _, up := newSessionTestClient(t, vm)

	var (
		beforeSendCalls int
		streamedAtSend  int
		mu              sync.Mutex
		deltas          []string
		finalFlag       bool
	)
	before := func() error {
		mu.Lock()
		beforeSendCalls++
		streamedAtSend = vm.streamed
		mu.Unlock()
		return nil
	}
	result, err := d.SendChat(context.Background(), "sess-1", "hi", before, func(text string, final bool) {
		mu.Lock()
		deltas = append(deltas, text)
		if final {
			finalFlag = true
		}
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("SendChat: %v", err)
	}
	if result.Text != "Hello there" || result.MessageID != "msg-12" || result.Seq != 12 {
		t.Fatalf("result = %+v", result)
	}
	mu.Lock()
	if beforeSendCalls != 1 {
		t.Fatalf("onBeforeSend calls = %d, want 1", beforeSendCalls)
	}
	if streamedAtSend != 0 {
		t.Fatalf("chat.stream was already written when onBeforeSend ran")
	}
	joined := ""
	for _, d := range deltas {
		joined += d
	}
	if joined != "Hello there" {
		t.Fatalf("streamed deltas = %q", joined)
	}
	if !finalFlag {
		t.Fatalf("no final delta emitted")
	}
	mu.Unlock()

	reqs := up.requestsSnapshot()
	var streamBody, firstStream string
	streamCount := 0
	for _, r := range reqs {
		if r.Path == "/chat/stream" {
			streamCount++
			streamBody = string(r.Body)
			if firstStream == "" {
				firstStream = r.Path
			}
		}
	}
	if streamCount != 1 {
		t.Fatalf("chat.stream writes = %d, want 1", streamCount)
	}
	if firstStream != "/chat/stream" {
		t.Fatalf("first stream path = %s", firstStream)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(streamBody), &body); err != nil {
		t.Fatalf("stream body: %v", err)
	}
	if body["session_id"] != "sess-1" {
		t.Fatalf("stream body session_id = %v", body["session_id"])
	}
	if body["node_id"] != "node-1" {
		t.Fatalf("stream body node_id = %v", body["node_id"])
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("stream items = %v", items)
	}
	if item, _ := items[0].(map[string]any); item["text"] != "hi" || item["type"] != "text" {
		t.Fatalf("stream item = %v", items[0])
	}
}

func TestSendChat_OnBeforeSendErrorAbortsBeforeWrite(t *testing.T) {
	vm := &fakeVM{history: func(string, int) []fakeHistoryEvent { return []fakeHistoryEvent{{Seq: 1, Name: "message.user"}} }}
	d, _, up := newSessionTestClient(t, vm)

	diskErr := errors.New("disk full")
	_, err := d.SendChat(context.Background(), "sess-1", "hi", func() error { return diskErr }, nil)
	if !errors.Is(err, diskErr) {
		t.Fatalf("err = %v, want %v", err, diskErr)
	}
	for _, r := range up.requestsSnapshot() {
		if r.Path == "/chat/stream" {
			t.Fatalf("chat.stream was written despite onBeforeSend failure")
		}
	}
}

func TestSendChat_UsesQueryParamsForHistoryAndNotBody(t *testing.T) {
	vm := &fakeVM{history: func(sessionID string, poll int) []fakeHistoryEvent {
		if sessionID != "sess-q" {
			t.Errorf("history received sessionID=%q, want sess-q", sessionID)
		}
		if poll == 1 {
			return []fakeHistoryEvent{{Seq: 1, Name: "message.user"}}
		}
		return []fakeHistoryEvent{
			{Seq: 1, Name: "message.user"},
			{Seq: 2, Name: "message.assistant", MessageID: "m2", DisplayText: "Hai", Status: "completed"},
		}
	}}
	d, _, up := newSessionTestClient(t, vm)
	res, err := d.SendChat(context.Background(), "sess-q", "hai", nil, nil)
	if err != nil {
		t.Fatalf("SendChat: %v", err)
	}
	if res.Text != "Hai" {
		t.Fatalf("res.Text = %q, want Hai", res.Text)
	}
	histCalls := 0
	for _, r := range up.requestsSnapshot() {
		if len(r.Path) >= len("/chat/history") && r.Path[:len("/chat/history")] == "/chat/history" {
			histCalls++
			if len(r.Body) != 0 {
				t.Fatalf("GET /chat/history sent non-empty body: %q", string(r.Body))
			}
			if r.Path == "/chat/history" {
				t.Fatalf("GET /chat/history missing query params: %q", r.Path)
			}
		}
	}
	if histCalls < 2 {
		t.Fatalf("expected >=2 chat.history calls, got %d", histCalls)
	}
}

func TestMaybeApprove_RespectsAutoApproveEgressConfig(t *testing.T) {
	codec, err := LoadCodec()
	if err != nil {
		t.Fatalf("LoadCodec: %v", err)
	}
	up := newNoiseUpstream(t, codec)
	var decided int
	up.handle = func(r recordedRequest) (int, []byte, [][2]string) {
		decided++
		return 200, []byte(`{"ok":true}`), nil
	}
	d, _ := newTestDirectClient(t)
	tun := mustDial(t, up.url(), codec)

	events := []historyEvent{{seq: 1, approvalID: "appr-1"}}

	d.cfg.AutoApproveEgress = false
	d.maybeApprove(context.Background(), tun, events)
	if decided != 0 {
		t.Fatalf("maybeApprove called egress.approval.decide %d times with AutoApproveEgress=false", decided)
	}
	if snap := d.Status(); snap.LastError == "" {
		t.Fatal("expected LastError note when auto-approve is disabled")
	}

	d.cfg.AutoApproveEgress = true
	d.maybeApprove(context.Background(), tun, events)
	if decided != 1 {
		t.Fatalf("maybeApprove called egress.approval.decide %d times with AutoApproveEgress=true, want 1", decided)
	}
}

func TestCancelTurn_SendsChatCancel(t *testing.T) {
	vm := &fakeVM{}
	d, _, _ := newSessionTestClient(t, vm)
	if err := d.CancelTurn(context.Background(), "sess-cancel-1"); err != nil {
		t.Fatalf("CancelTurn: %v", err)
	}
	vm.mu.Lock()
	got := vm.cancelled
	vm.mu.Unlock()
	if got != 1 {
		t.Fatalf("cancelled = %d, want 1", got)
	}
}
