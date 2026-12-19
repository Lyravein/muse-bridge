package muse

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"
)

// ErrPresentationMissing reports an image turn whose text reply finished but
// no delta.presentation arrived before the grace window expired.
var ErrPresentationMissing = errors.New("muse: image presentation missing")

// upstreamError carries a non-2xx application status from the Noise tunnel so
// callers can map it onto a sentinel.
type upstreamError struct {
	Method string
	Status int
	Body   string
}

func (e *upstreamError) Error() string {
	return fmt.Sprintf("muse: %s -> %d: %s", e.Method, e.Status, truncate(e.Body, 300))
}

// chatPollLimit is the history window used while waiting for a reply.
const chatPollLimit = 20

// StartSideChat creates a persistent empty side chat and applies the title.
// The gateway never writes to the personal main chat, so every conversation
// must begin here.
func (d *DirectClient) StartSideChat(ctx context.Context, title string) (string, error) {
	var sessionID string
	err := d.run(ctx, func(ctx context.Context, tun Tunnel) error {
		res, err := tun.CallJSON(ctx, CallRequest{
			Method: "session.start",
			Body: map[string]any{
				"method": "/api/session/start",
				"params": map[string]any{"origin": "fresh", "lifecycle": "persistent"},
			},
		})
		if err != nil {
			return err
		}
		sessionID = stringField(res, "session_id")
		if sessionID == "" {
			sessionID = stringField(res, "id")
		}
		if sessionID == "" {
			return errors.New("muse: session.start returned no session id")
		}
		if title == "" {
			return nil
		}
		if _, err := tun.CallJSON(ctx, CallRequest{
			Method: "session.rename",
			Body:   map[string]any{"session_id": sessionID, "title": title},
		}); err != nil {
			// The chat exists; a failed rename must not hide its id.
			d.setLastError("rename: " + err.Error())
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return sessionID, nil
}

// DeleteSideChat removes a side chat from the account.
func (d *DirectClient) DeleteSideChat(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return errors.New("muse: DeleteSideChat requires a session id")
	}
	return d.run(ctx, func(ctx context.Context, tun Tunnel) error {
		_, err := tun.CallJSON(ctx, CallRequest{
			Method: "session.delete",
			Body:   map[string]any{"method": "/api/session/delete", "session_id": sessionID},
		})
		return err
	})
}

// UploadWorkspaceFile writes bytes into the VM workspace. The direct protocol
// support for this is unverified upstream, so an unreachable or refusing
// route maps to ErrUploadUnsupported instead of silently dropping the data.
func (d *DirectClient) UploadWorkspaceFile(ctx context.Context, path string, data []byte) error {
	if path == "" {
		return errf(ErrUploadUnsupported, "upload requires a path")
	}
	body := map[string]any{
		"path": path,
		"data": base64.StdEncoding.EncodeToString(data),
	}
	return d.run(ctx, func(ctx context.Context, tun Tunnel) error {
		_, _, err := tun.Do(ctx, CallRequest{Method: "fs.write", Body: body})
		if err == nil {
			return nil
		}
		var ue *upstreamError
		if errors.As(err, &ue) {
			return errf(ErrUploadUnsupported, "fs.write -> %d", ue.Status)
		}
		return errf(ErrUploadUnsupported, "fs.write: %v", err)
	})
}

// SendChat runs one chat turn: baseline history read, onBeforeSend, prompt
// write, then history polling until a finalized assistant reply appears.
//
// The turn is only "possibly dispatched" once onBeforeSend has succeeded. Every
// failure after that boundary wraps ErrPossiblyDispatched and is never
// replayed, because the VM may already be answering.
func (d *DirectClient) SendChat(ctx context.Context, sessionID string, prompt string, onBeforeSend func() error, onDelta func(text string, final bool)) (ChatResult, error) {
	if sessionID == "" {
		return ChatResult{}, errors.New("muse: SendChat requires a side chat id; never use the main chat")
	}
	var result ChatResult
	err := d.run(ctx, func(ctx context.Context, tun Tunnel) error {
		baseline, err := readBaseline(ctx, tun, sessionID)
		if err != nil {
			return err
		}
		if onBeforeSend != nil {
			if err := onBeforeSend(); err != nil {
				return err
			}
		}
		res, err := pollChat(ctx, d, tun, sessionID, prompt, baseline, onDelta)
		if err != nil {
			return wrapDispatched(err, true)
		}
		result = res
		return nil
	})
	return result, err
}

// readBaseline returns the newest seq in the side chat before the prompt is
// written. It runs before onBeforeSend so a pre-send reconnect is safe.
func readBaseline(ctx context.Context, tun Tunnel, sessionID string) (int64, error) {
	reply, err := tun.CallJSON(ctx, CallRequest{
		Method: "chat.history",
		Query:  url.Values{"limit": {"1"}, "session_id": {sessionID}},
	})
	if err != nil {
		return 0, err
	}
	return maxSeq(historyEvents(reply)), nil
}

// pollChat writes the prompt then polls history until the assistant reply is
// finalized, the caller cancels, or the chat timeout elapses.
func pollChat(ctx context.Context, d *DirectClient, tun Tunnel, sessionID, prompt string, baseline int64, onDelta func(text string, final bool)) (ChatResult, error) {
	acct := d.st.Account()
	if _, err := tun.Send(ctx, CallRequest{
		Method: "chat.stream",
		Body: map[string]any{
			"items":        []map[string]any{{"type": "text", "text": prompt}},
			"node_id":      acct.NodeID,
			"capabilities": map[string]any{},
			"session_id":   sessionID,
		},
	}); err != nil {
		return ChatResult{}, err
	}

	deadline := time.Now().Add(d.timeout(d.cfg.ChatTimeout, defaultChatTimeout))
	emitted := ""
	for {
		if err := ctx.Err(); err != nil {
			d.sendCancel(tun, sessionID)
			return ChatResult{}, err
		}
		if time.Now().After(deadline) {
			d.sendCancel(tun, sessionID)
			return ChatResult{}, ErrTunnelTimeout
		}
		reply, err := tun.CallJSON(ctx, CallRequest{
			Method: "chat.history",
			Query:  url.Values{"limit": {strconv.Itoa(chatPollLimit)}, "session_id": {sessionID}},
		})
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				// A cancelled read still must stop the upstream turn.
				d.sendCancel(tun, sessionID)
				return ChatResult{}, ctxErr
			}
			return ChatResult{}, err
		}
		events := historyEvents(reply)
		d.maybeApprove(ctx, tun, events)
		candidate := newestReply(events, baseline)
		if candidate == nil {
			if err := sleepCtx(ctx, d.cfg.PollInterval); err != nil {
				d.sendCancel(tun, sessionID)
				return ChatResult{}, err
			}
			continue
		}
		emitted = emitDelta(onDelta, emitted, candidate.text, candidate.final)
		if candidate.final {
			return ChatResult{MessageID: candidate.messageID, Seq: candidate.seq, Text: candidate.text}, nil
		}
		if err := sleepCtx(ctx, d.cfg.PollInterval); err != nil {
			d.sendCancel(tun, sessionID)
			return ChatResult{}, err
		}
	}
}

// CancelTurn asks the upstream VM to stop any in-flight turn in sessionID.
// Used before sending a bridge correction retry so a rogue cloud VM tool run
// does not keep executing in the background.
func (d *DirectClient) CancelTurn(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	return d.run(ctx, func(ctx context.Context, tun Tunnel) error {
		cancelCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, err := tun.CallJSON(cancelCtx, CallRequest{
			Method:  "chat.cancel",
			Body:    map[string]any{"session_id": sessionID},
			Timeout: 5 * time.Second,
		})
		return err
	})
}

// sendCancel tells the VM to stop the in-flight turn. It uses an independent
// bounded context so an already-cancelled request still releases the turn.
func (d *DirectClient) sendCancel(tun Tunnel, sessionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = tun.Send(ctx, CallRequest{
		Method: "chat.cancel",
		Body:   map[string]any{"session_id": sessionID},
	})
}

// maybeApprove auto-approves an egress approval raised for this turn. It is
// best effort: a failure only records the error and the poll continues.
func (d *DirectClient) maybeApprove(ctx context.Context, tun Tunnel, events []historyEvent) {
	for _, ev := range events {
		if ev.approvalID == "" {
			continue
		}
		if d.cfg != nil && !d.cfg.AutoApproveEgress {
			d.setLastError("egress approval skipped (auto-approve disabled): " + ev.approvalID)
			continue
		}
		_, err := tun.CallJSON(ctx, CallRequest{
			Method:     "egress.approval.decide",
			PathParams: map[string]string{"approval_id": ev.approvalID},
			Body:       map[string]any{"decision": "approve"},
		})
		if err != nil {
			d.setLastError("approval: " + err.Error())
		}
	}
}

func (d *DirectClient) timeout(cfg time.Duration, fallback time.Duration) time.Duration {
	if cfg > 0 {
		return cfg
	}
	return fallback
}

const defaultChatTimeout = 10 * time.Minute

// wrapDispatched marks post-write failures as possibly dispatched so the
// worker never replays the prompt.
func wrapDispatched(err error, dispatched bool) error {
	if !dispatched || err == nil || errors.Is(err, ErrPossiblyDispatched) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrPossiblyDispatched, err)
}

// historyEvent is one decoded chat.history entry the operations care about.
type historyEvent struct {
	seq          int64
	name         string
	messageID    string
	replyTo      string
	text         string
	status       string
	final        bool
	approvalID   string
	presentation *presentationEvent
}

// presentationEvent is one delta.presentation with image resources.
type presentationEvent struct {
	messageID string
	images    []presentationImage
}

// presentationImage is one image variant inside a presentation.
type presentationImage struct {
	path    string
	mime    string
	width   int
	height  int
	caption string
}

// historyEvents decodes the chat_events array from a chat.history reply.
func historyEvents(reply map[string]any) []historyEvent {
	raw, ok := reply["chat_events"].([]any)
	if !ok {
		return nil
	}
	events := make([]historyEvent, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		events = append(events, decodeHistoryEvent(m))
	}
	return events
}

func decodeHistoryEvent(m map[string]any) historyEvent {
	ev := historyEvent{
		seq:       int64(numberField(m, "seq")),
		name:      stringField(m, "event_name"),
		messageID: stringField(m, "message_id"),
		replyTo:   stringField(m, "reply_to_message_id"),
	}
	payload, _ := m["payload"].(map[string]any)
	if payload != nil {
		if ev.replyTo == "" {
			ev.replyTo = stringField(payload, "reply_to_message_id")
		}
		ev.text = stringField(payload, "display_text")
		if ev.text == "" {
			ev.text = stringField(payload, "content")
		}
		if ev.messageID == "" {
			ev.messageID = stringField(payload, "message_id")
		}
		ev.status = stringField(payload, "status")
		ev.final = ev.status != ""
		ev.approvalID = stringField(payload, "approval_id")
		if ev.name == "delta.presentation" {
			ev.presentation = decodePresentation(payload)
		}
	}
	if ev.text == "" {
		ev.text = stringField(m, "display_text")
	}
	if ev.text == "" {
		ev.text = stringField(m, "text")
	}
	if ev.text == "" {
		ev.text = stringField(m, "content")
	}
	return ev
}

func decodePresentation(payload map[string]any) *presentationEvent {
	if stringField(payload, "kind") != "image" {
		return nil
	}
	data, _ := payload["data"].(map[string]any)
	if data == nil {
		return nil
	}
	rawImages, _ := data["images"].([]any)
	if len(rawImages) == 0 {
		return nil
	}
	p := &presentationEvent{messageID: stringField(payload, "message_id")}
	for _, raw := range rawImages {
		im, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		img := presentationImage{
			mime:    stringField(im, "mime_type"),
			width:   int(numberField(im, "width")),
			height:  int(numberField(im, "height")),
			caption: stringField(im, "caption"),
		}
		if variants, ok := im["variants"].(map[string]any); ok {
			img.path = stringField(variants, "original")
		}
		if img.path == "" {
			img.path = stringField(im, "path")
		}
		if img.path == "" {
			continue
		}
		p.images = append(p.images, img)
	}
	if len(p.images) == 0 {
		return nil
	}
	return p
}

// replyCandidate is the best assistant reply newer than the baseline.
type replyCandidate struct {
	seq       int64
	messageID string
	text      string
	final     bool
}

// newestReply picks the newest genuine assistant reply. Proactive pushes are
// self-referential (non-empty reply_to_message_id) and are ignored.
func newestReply(events []historyEvent, baseline int64) *replyCandidate {
	var best *replyCandidate
	for i := range events {
		ev := &events[i]
		if ev.seq <= baseline || ev.name != "message.assistant" || ev.replyTo != "" || ev.text == "" {
			continue
		}
		if best == nil || ev.seq > best.seq || (ev.seq == best.seq && ev.final) {
			best = &replyCandidate{seq: ev.seq, messageID: ev.messageID, text: ev.text, final: ev.final}
		}
	}
	return best
}

// emitDelta reports only the newly appended slice of the reply text so
// consumers never see rewritten prefixes.
func emitDelta(onDelta func(text string, final bool), emitted, text string, final bool) string {
	if onDelta == nil {
		return text
	}
	if final {
		delta := text
		if len(emitted) <= len(text) && text[:len(emitted)] == emitted {
			delta = text[len(emitted):]
		}
		if delta != "" || final {
			onDelta(delta, true)
		}
		return text
	}
	if len(text) > len(emitted) && text[:len(emitted)] == emitted {
		onDelta(text[len(emitted):], false)
		return text
	}
	return emitted
}

func maxSeq(events []historyEvent) int64 {
	var m int64
	for _, ev := range events {
		if ev.seq > m {
			m = ev.seq
		}
	}
	return m
}

func numberField(m map[string]any, key string) float64 {
	switch v := m[key].(type) {
	case float64:
		return v
	case int64:
		return float64(v)
	case int:
		return float64(v)
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return f
		}
	case string:
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return 0
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		d = time.Millisecond
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
