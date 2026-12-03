package muse

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// imageGraceDefault is how long GenerateImage keeps polling after the
// assistant text bubble finished, because upstream emits delta.presentation
// well after the text message (observed ~10 to 30s).
const imageGraceDefault = 60 * time.Second

// GenerateImage opens the image turn and polls until a presentation arrives.
//
// A finished assistant text bubble is not the end of the turn: upstream emits
// the image as a separate delta.presentation event later. The loop therefore
// keeps polling through a post-text grace window and only fails once it
// expires or the overall image timeout is hit.
func (d *DirectClient) GenerateImage(ctx context.Context, sessionID string, prompt string, onBeforeSend func() error) (ImageResult, error) {
	if sessionID == "" {
		return ImageResult{}, errors.New("muse: GenerateImage requires a side chat id; never use the main chat")
	}
	var result ImageResult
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
			return wrapDispatched(err, true)
		}
		img, err := d.pollPresentation(ctx, tun, sessionID, baseline)
		if err != nil {
			return wrapDispatched(err, true)
		}
		result = img
		return nil
	})
	return result, err
}

// pollPresentation waits for a delta.presentation image and downloads it.
func (d *DirectClient) pollPresentation(ctx context.Context, tun Tunnel, sessionID string, baseline int64) (ImageResult, error) {
	overall := time.Now().Add(d.timeout(d.cfg.ImageTimeout, defaultImageTimeout))
	grace := d.imageGrace
	if grace <= 0 {
		grace = imageGraceDefault
	}

	var textFinishedAt time.Time
	for {
		if err := ctx.Err(); err != nil {
			d.sendCancel(tun, sessionID)
			return ImageResult{}, err
		}
		now := time.Now()
		if now.After(overall) {
			d.sendCancel(tun, sessionID)
			return ImageResult{}, errf(ErrPresentationMissing, "image timeout %s elapsed", d.cfg.ImageTimeout)
		}
		if !textFinishedAt.IsZero() && now.Sub(textFinishedAt) > grace {
			return ImageResult{}, errf(ErrPresentationMissing, "no image presentation within %s of the text reply", grace)
		}

		reply, err := tun.CallJSON(ctx, CallRequest{
			Method: "chat.history",
			Query:  url.Values{"limit": {strconv.Itoa(chatPollLimit)}, "session_id": {sessionID}},
		})
		if err != nil {
			return ImageResult{}, err
		}
		events := historyEvents(reply)
		d.maybeApprove(ctx, tun, events)
		if pres := newestPresentation(events, baseline); pres != nil {
			return d.downloadPresentation(ctx, tun, pres)
		}
		if textFinishedAt.IsZero() && hasFinalAssistantText(events, baseline) {
			textFinishedAt = now
		}
		if err := sleepCtx(ctx, d.cfg.PollInterval); err != nil {
			d.sendCancel(tun, sessionID)
			return ImageResult{}, err
		}
	}
}

const defaultImageTimeout = 5 * time.Minute

// downloadPresentation fetches the original variant over the Noise tunnel.
func (d *DirectClient) downloadPresentation(ctx context.Context, tun Tunnel, pres *presentationEvent) (ImageResult, error) {
	img := pres.images[0]
	path, err := mediaRawPath(img.path)
	if err != nil {
		return ImageResult{}, err
	}
	data, headers, err := tun.Download(ctx, CallRequest{
		Method:       "media.raw",
		PathOverride: path,
		Timeout:      d.timeout(d.cfg.ImageTimeout, defaultImageTimeout),
	}, maxImageBytes)
	if err != nil {
		return ImageResult{}, fmt.Errorf("muse: download image: %w", err)
	}
	out := ImageResult{
		Data:    data,
		MIME:    firstNonEmpty(headers["content-type"], img.mime, sniffImageMIME(data)),
		Width:   img.width,
		Height:  img.height,
		Caption: img.caption,
	}
	return out, nil
}

// maxImageBytes caps one generated image download.
const maxImageBytes = 32 << 20

// newestPresentation returns the newest image presentation newer than the
// baseline, ignoring proactive pushes.
func newestPresentation(events []historyEvent, baseline int64) *presentationEvent {
	var best *presentationEvent
	var bestSeq int64
	for i := range events {
		ev := &events[i]
		if ev.seq <= baseline || ev.replyTo != "" || ev.presentation == nil {
			continue
		}
		if best == nil || ev.seq > bestSeq {
			best = ev.presentation
			bestSeq = ev.seq
		}
	}
	return best
}

// hasFinalAssistantText reports a finished assistant text bubble, which starts
// the presentation grace window.
func hasFinalAssistantText(events []historyEvent, baseline int64) bool {
	for i := range events {
		ev := &events[i]
		if ev.seq > baseline && ev.replyTo == "" && (ev.name == "message.assistant" || ev.name == "delta.message.assistant") && ev.final && ev.text != "" {
			return true
		}
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func sniffImageMIME(data []byte) string {
	if len(data) >= 8 && string(data[1:4]) == "PNG" {
		return "image/png"
	}
	if len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return "image/jpeg"
	}
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	return "application/octet-stream"
}

// mediaRawPath maps a sandbox path, media URL, or /media/raw reference onto the
// GET path the VM serves, rejecting traversal.
func mediaRawPath(ref string) (string, error) {
	rel := ref
	switch {
	case strings.HasPrefix(rel, "sandbox://"):
		rel = strings.TrimPrefix(rel, "sandbox://")
	case strings.HasPrefix(rel, "https://"), strings.HasPrefix(rel, "http://"):
		if u, err := url.Parse(rel); err == nil {
			rel = u.Path
		}
	}
	rel = strings.TrimPrefix(rel, "/")
	rel = strings.TrimPrefix(rel, "media/raw/")
	rel = strings.TrimPrefix(rel, "/")
	if decoded, err := url.PathUnescape(rel); err == nil {
		rel = decoded
	}
	if rel == "" {
		return "", errf(ErrPresentationMissing, "presentation has no path")
	}
	for _, segment := range strings.Split(rel, "/") {
		if segment == ".." {
			return "", errf(ErrPresentationMissing, "unsafe media path %q", ref)
		}
	}
	return "/media/raw/" + rel, nil
}
