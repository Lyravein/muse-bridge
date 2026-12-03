package muse

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestGenerateImage_WaitsPastTextReplyForPresentation(t *testing.T) {
	vm := &fakeVM{
		media: map[string][]byte{"workspace/gen/one.png": []byte("PNGDATA")},
		history: func(_ string, poll int) []fakeHistoryEvent {
			switch {
			case poll == 1:
				return nil
			case poll == 2:
				return []fakeHistoryEvent{{
					Seq: 20, Name: "message.assistant", MessageID: "msg-20",
					DisplayText: "Creating image...", Status: "completed",
				}}
			default:
				return []fakeHistoryEvent{
					{Seq: 20, Name: "message.assistant", MessageID: "msg-20", DisplayText: "Creating image...", Status: "completed"},
					{Seq: 21, Name: "delta.presentation", Presentations: []fakePresentation{{
						Kind:      "image",
						MessageID: "msg-21",
						Images: []fakePresentationImage{{
							MIMEType: "image/png", Width: 1024, Height: 768,
							Caption: "a cat", Path: "workspace/gen/one.png",
						}},
					}}},
				}
			}
		},
	}
	d, _, up := newSessionTestClient(t, vm)
	d.cfg.PollInterval = time.Millisecond

	calls := 0
	img, err := d.GenerateImage(context.Background(), "sess-img", "a cat", func() error {
		calls++
		return nil
	})
	if err != nil {
		t.Fatalf("GenerateImage: %v", err)
	}
	if string(img.Data) != "PNGDATA" || img.MIME != "image/png" || img.Width != 1024 || img.Height != 768 || img.Caption != "a cat" {
		t.Fatalf("image = %+v", img)
	}
	if calls != 1 {
		t.Fatalf("onBeforeSend calls = %d, want 1", calls)
	}
	var sawMedia bool
	for _, r := range up.requestsSnapshot() {
		if p, ok := trimRawPath(r.Path); ok && p == "workspace/gen/one.png" && r.Verb == "GET" {
			sawMedia = true
		}
		if r.Path == "/chat/stream" {
			var body map[string]any
			_ = json.Unmarshal(r.Body, &body)
			if body["session_id"] != "sess-img" {
				t.Fatalf("image stream session = %v", body["session_id"])
			}
		}
	}
	if !sawMedia {
		t.Fatalf("image was never downloaded over the tunnel")
	}
	if got := vm.pollCount("sess-img"); got < 3 {
		t.Fatalf("polls = %d, want at least 3 (text before presentation)", got)
	}
}

func TestGenerateImage_FailsCleanlyAfterGraceWithoutPresentation(t *testing.T) {
	vm := &fakeVM{history: func(_ string, poll int) []fakeHistoryEvent {
		if poll == 1 {
			return nil
		}
		return []fakeHistoryEvent{{
			Seq: 30, Name: "message.assistant", MessageID: "msg-30",
			DisplayText: "I cannot create images of that.", Status: "completed",
		}}
	}}
	d, _, _ := newSessionTestClient(t, vm)
	d.cfg.PollInterval = time.Millisecond
	d.imageGrace = 30 * time.Millisecond
	d.cfg.ImageTimeout = 2 * time.Second

	_, err := d.GenerateImage(context.Background(), "sess-img", "nope", func() error { return nil })
	if err == nil {
		t.Fatalf("expected an explicit error when no presentation arrives")
	}
	if !errors.Is(err, ErrPresentationMissing) {
		t.Fatalf("err = %v, want ErrPresentationMissing", err)
	}
}

func TestMediaRawPath_NormalizesAndRejectsTraversal(t *testing.T) {
	cases := map[string]string{
		"sandbox://workspace/gen/a.png":             "/media/raw/workspace/gen/a.png",
		"/media/raw/workspace/gen/a.png":            "/media/raw/workspace/gen/a.png",
		"https://vm.metaaivm.com/media/raw/w/a.png": "/media/raw/w/a.png",
		"workspace/a%20b.png":                       "/media/raw/workspace/a b.png",
	}
	for in, want := range cases {
		got, err := mediaRawPath(in)
		if err != nil {
			t.Fatalf("mediaRawPath(%q): %v", in, err)
		}
		if got != want {
			t.Fatalf("mediaRawPath(%q) = %q, want %q", in, got, want)
		}
	}
	for _, bad := range []string{"", "sandbox://workspace/../../etc/passwd", "workspace/../a.png"} {
		if _, err := mediaRawPath(bad); err == nil {
			t.Fatalf("mediaRawPath(%q) accepted a traversal or empty path", bad)
		}
	}
}
