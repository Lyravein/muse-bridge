package muse

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// buildServiceResponse serializes a ServiceResponse wrapping a ServiceFrame
// with the given stream id, status, body, and end_body, using the dynamic
// types loaded from the embedded descriptors.
func buildServiceResponse(t *testing.T, c *Codec, streamID int64, status int32, body []byte, endBody bool) []byte {
	t.Helper()

	resp, err := c.newMessage("hatch.noise.ServiceResponse")
	if err != nil {
		t.Fatalf("newMessage(ServiceResponse): %v", err)
	}
	frame, err := c.newMessage("hatch.noise.ServiceFrame")
	if err != nil {
		t.Fatalf("newMessage(ServiceFrame): %v", err)
	}
	appResp, err := c.newMessage("hatch.noise.ApplicationResponse")
	if err != nil {
		t.Fatalf("newMessage(ApplicationResponse): %v", err)
	}

	if err := appResp.SetField("status", status); err != nil {
		t.Fatalf("set status: %v", err)
	}
	if err := appResp.SetField("body", body); err != nil {
		t.Fatalf("set body: %v", err)
	}
	if err := appResp.SetField("end_body", endBody); err != nil {
		t.Fatalf("set end_body: %v", err)
	}
	if err := frame.SetField("stream_id", streamID); err != nil {
		t.Fatalf("set stream_id: %v", err)
	}
	if err := frame.SetMessageField("response", appResp); err != nil {
		t.Fatalf("set response: %v", err)
	}
	frameBytes, err := frame.Marshal()
	if err != nil {
		t.Fatalf("marshal ServiceFrame: %v", err)
	}
	if err := resp.SetField("payload", frameBytes); err != nil {
		t.Fatalf("set payload: %v", err)
	}
	respBytes, err := resp.Marshal()
	if err != nil {
		t.Fatalf("marshal ServiceResponse: %v", err)
	}
	return respBytes
}

// splitChunks splits payload into n roughly equal chunks.
func splitChunks(payload []byte, n int) [][]byte {
	size := (len(payload) + n - 1) / n
	var chunks [][]byte
	for len(payload) > 0 {
		end := size
		if end > len(payload) {
			end = len(payload)
		}
		chunks = append(chunks, payload[:end])
		payload = payload[end:]
	}
	return chunks
}

// buildTransportFrames wraps a ServiceResponse payload into numbered
// NoiseTransportFrame datagrams carrying the given chunk_id.
func buildTransportFrames(t *testing.T, c *Codec, chunkID int64, payload []byte, n int) [][]byte {
	t.Helper()

	chunks := splitChunks(payload, n)
	var frames [][]byte
	for i, chunk := range chunks {
		b, err := c.encodeTransportFrame(chunkID, int32(i), int32(n), chunk)
		if err != nil {
			t.Fatalf("encodeTransportFrame: %v", err)
		}
		frames = append(frames, b)
	}
	return frames
}

func mustCodec(t *testing.T) *Codec {
	t.Helper()
	c, err := LoadCodec()
	if err != nil {
		t.Fatalf("LoadCodec: %v", err)
	}
	return c
}

func TestLoadCodec_LoadsDescriptorsAndRoutes(t *testing.T) {
	c := mustCodec(t)

	route, ok := c.LookupRoute("chat.stream")
	if !ok {
		t.Fatal("chat.stream route not found")
	}
	if route.HTTP != "POST" || route.Path != "/chat/stream" {
		t.Fatalf("chat.stream = %s %s, want POST /chat/stream", route.HTTP, route.Path)
	}

	route, ok = c.LookupRoute("chat.history")
	if !ok {
		t.Fatal("chat.history route not found")
	}
	if route.HTTP != "GET" || route.Path != "/chat/history" {
		t.Fatalf("chat.history = %s %s, want GET /chat/history", route.HTTP, route.Path)
	}

	if _, ok := c.LookupRoute("session.start"); !ok {
		t.Fatal("session.start route not found")
	}
}

func TestBuildTransportFrame_RoundTripResponse(t *testing.T) {
	c := mustCodec(t)

	payload := buildServiceResponse(t, c, 7, 200, []byte("hello"), true)
	wire, err := c.encodeTransportFrame(1, 0, 1, payload)
	if err != nil {
		t.Fatalf("BuildTransportFrame: %v", err)
	}

	r := NewReassembler(c)
	df, err := r.Feed(wire)
	if err != nil {
		t.Fatalf("Feed: %v", err)
	}
	if df == nil {
		t.Fatal("Feed returned nil for complete single-chunk frame")
	}
	if df.StreamID != 7 {
		t.Fatalf("StreamID = %d, want 7", df.StreamID)
	}
	if df.Kind != "response" {
		t.Fatalf("Kind = %q, want response", df.Kind)
	}
	if df.Status != 200 {
		t.Fatalf("Status = %d, want 200", df.Status)
	}
	if !bytes.Equal(df.Data, []byte("hello")) {
		t.Fatalf("Data = %q, want hello", df.Data)
	}
	if !df.EndBody {
		t.Fatal("EndBody = false, want true")
	}
}

func TestBuildTransportFrame_ProducesValidChunkID(t *testing.T) {
	c := mustCodec(t)

	payload := buildServiceResponse(t, c, 7, 200, []byte("hello"), true)
	wire, err := c.encodeTransportFrame(0, 0, 1, payload)
	if err != nil {
		t.Fatalf("BuildTransportFrame: %v", err)
	}

	r := NewReassembler(c)
	df, err := r.Feed(wire)
	if err != nil {
		t.Fatalf("Feed: %v", err)
	}
	if df == nil || df.StreamID != 7 || df.Status != 200 || string(df.Data) != "hello" || !df.EndBody {
		t.Fatalf("round trip mismatch: %+v", df)
	}
}

func TestReassembler_InterleavedChunks(t *testing.T) {
	c := mustCodec(t)

	payloadA := buildServiceResponse(t, c, 11, 200, bytes.Repeat([]byte("A"), 3000), true)
	payloadB := buildServiceResponse(t, c, 22, 404, bytes.Repeat([]byte("B"), 2500), true)

	framesA := buildTransportFrames(t, c, 101, payloadA, 3)
	framesB := buildTransportFrames(t, c, 202, payloadB, 3)

	r := NewReassembler(c)

	// Interleave: 101[0], 202[0], 101[2], 202[1], 101[1], 202[2]. A
	// completes on 101[1] (its last missing piece) and B on 202[2].
	feedOrder := []struct {
		frames [][]byte
		want   bool
	}{
		{framesA[0:1], false},
		{framesB[0:1], false},
		{framesA[2:3], false},
		{framesB[1:2], false},
		{framesA[1:2], true},
		{framesB[2:3], true},
	}

	var results []*DecodedFrame
	for _, step := range feedOrder {
		for _, f := range step.frames {
			df, err := r.Feed(f)
			if err != nil {
				t.Fatalf("Feed: %v", err)
			}
			if step.want && df == nil {
				t.Fatal("Feed returned nil after final chunk of a chunk_id")
			}
			if !step.want && df != nil {
				t.Fatalf("Feed returned a frame before its chunk_id completed: %+v", df)
			}
			if df != nil {
				results = append(results, df)
			}
		}
	}

	if len(results) != 2 {
		t.Fatalf("got %d decoded frames, want 2", len(results))
	}

	a, b := results[0], results[1]
	if a.StreamID != 11 || a.Status != 200 || !bytes.Equal(a.Data, bytes.Repeat([]byte("A"), 3000)) {
		t.Fatalf("frame A corrupted: stream=%d status=%d len=%d", a.StreamID, a.Status, len(a.Data))
	}
	if b.StreamID != 22 || b.Status != 404 || !bytes.Equal(b.Data, bytes.Repeat([]byte("B"), 2500)) {
		t.Fatalf("frame B corrupted: stream=%d status=%d len=%d", b.StreamID, b.Status, len(b.Data))
	}
}

func TestReassembler_OutOfOrderChunks(t *testing.T) {
	c := mustCodec(t)

	payload := buildServiceResponse(t, c, 5, 200, bytes.Repeat([]byte("x"), 2000), true)
	frames := buildTransportFrames(t, c, 9, payload, 4)

	r := NewReassembler(c)
	for _, i := range []int{2, 3, 0} {
		df, err := r.Feed(frames[i])
		if err != nil {
			t.Fatalf("Feed chunk %d: %v", i, err)
		}
		if df != nil {
			t.Fatalf("Feed chunk %d returned a frame early", i)
		}
	}
	df, err := r.Feed(frames[1])
	if err != nil {
		t.Fatalf("Feed chunk 1: %v", err)
	}
	if df == nil {
		t.Fatal("Feed final chunk returned nil")
	}
	if df.StreamID != 5 || df.Status != 200 || !bytes.Equal(df.Data, bytes.Repeat([]byte("x"), 2000)) {
		t.Fatalf("reassembled frame wrong: stream=%d status=%d len=%d", df.StreamID, df.Status, len(df.Data))
	}
}

func TestReassembler_MalformedPlaintext(t *testing.T) {
	c := mustCodec(t)
	r := NewReassembler(c)

	if _, err := r.Feed([]byte{0xff, 0xff, 0xff}); err == nil {
		t.Fatal("Feed accepted garbage protobuf")
	}
}

func TestReassembler_DuplicateChunkRejected(t *testing.T) {
	c := mustCodec(t)

	payload := buildServiceResponse(t, c, 3, 200, []byte("dup"), true)
	frames := buildTransportFrames(t, c, 42, payload, 3)

	r := NewReassembler(c)
	if _, err := r.Feed(frames[0]); err != nil {
		t.Fatalf("Feed first: %v", err)
	}
	// Same chunk_index again with different bytes conflicts with the
	// stored payload and must fail instead of silently overwriting.
	conflicting, err := c.encodeTransportFrame(42, 0, 3, []byte("different"))
	if err != nil {
		t.Fatalf("BuildTransportFrame: %v", err)
	}
	if _, err := r.Feed(conflicting); err == nil {
		t.Fatal("Feed accepted conflicting duplicate chunk")
	}
}

func TestReassembler_OversizedPayloadRejected(t *testing.T) {
	c := mustCodec(t)
	r := NewReassembler(c)

	// A frame claiming total_chunks far beyond the per-chunk_id byte
	// budget must be rejected up front rather than buffered forever.
	huge := make([]byte, 8)
	binary.LittleEndian.PutUint64(huge, 1<<40)
	wire, err := c.encodeTransportFrame(7, 0, 1<<30, huge)
	if err != nil {
		t.Fatalf("BuildTransportFrame: %v", err)
	}
	if _, err := r.Feed(wire); err == nil {
		t.Fatal("Feed accepted frame with implausible total_chunks")
	}
}

func TestReassembler_TooManyPendingChunksRejected(t *testing.T) {
	c := mustCodec(t)
	r := NewReassembler(c)

	// Distinct chunk_ids each accepted, but past the pending cap new
	// chunk_ids must be refused so a hostile peer cannot grow memory.
	for i := int64(0); i < maxPendingChunkIDs+1; i++ {
		wire, err := c.encodeTransportFrame(i, 0, 2, []byte("part"))
		if err != nil {
			t.Fatalf("BuildTransportFrame: %v", err)
		}
		_, err = r.Feed(wire)
		if i < maxPendingChunkIDs {
			if err != nil {
				t.Fatalf("Feed chunk_id %d: %v", i, err)
			}
		} else if err == nil {
			t.Fatal("Feed accepted chunk_id beyond pending cap")
		}
	}
}
