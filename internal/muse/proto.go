package muse

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
)

// Bounded reassembly limits. A reply larger than one Noise message (65535
// bytes) is split into several NoiseTransportFrames sharing a chunk_id; the
// limits below keep a hostile peer from growing memory without bound.
const (
	// maxPendingChunkIDs caps how many distinct chunk_ids may be
	// mid-reassembly at once.
	maxPendingChunkIDs = 64
	// maxTotalChunks caps total_chunks per chunk_id.
	maxTotalChunks = 1024
	// maxReassembledBytes caps the joined payload size per chunk_id
	// (64 KB Noise budget with generous slack for envelope overhead).
	maxReassembledBytes = 256 << 10
	// maxChunkPayload caps a single transport frame payload.
	maxChunkPayload = 128 << 10
)

// Kind values for DecodedFrame.
const (
	KindResponse  = "response"
	KindBodyChunk = "body_chunk"
	KindReset     = "reset"
)

// DecodedFrame is one fully reassembled ServiceFrame from the muse gateway.
type DecodedFrame struct {
	StreamID    int64
	Kind        string
	Status      int32
	Headers     map[string]string
	Data        []byte
	EndBody     bool
	ResetCode   int32
	ResetReason string
}

// pendingChunks buffers partial multi-chunk payloads keyed by chunk_id, then
// by chunk_index.
type pendingChunks map[int64]map[int32][]byte

// Reassembler joins NoiseTransportFrame plaintexts into decoded
// ServiceFrames. Feed returns nil, nil while a chunk_id is still incomplete.
type Reassembler struct {
	codec   *Codec
	mu      sync.Mutex
	pending pendingChunks
}

// NewReassembler returns a Reassembler using the given codec's descriptors.
func NewReassembler(c *Codec) *Reassembler {
	return &Reassembler{codec: c, pending: pendingChunks{}}
}

// BuildTransportFrame serializes payload into a NoiseTransportFrame with a
// random chunk_id. Callers split large payloads themselves and pass
// chunk_index/totalChunks for the pieces.
func (c *Codec) BuildTransportFrame(chunkIndex, totalChunks int32, payload []byte) ([]byte, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, fmt.Errorf("muse: chunk_id entropy: %w", err)
	}
	chunkID := int64(binary.LittleEndian.Uint64(raw[:]))
	return c.encodeTransportFrame(chunkID, chunkIndex, totalChunks, payload)
}

// encodeTransportFrame serializes one NoiseTransportFrame with explicit id.
func (c *Codec) encodeTransportFrame(chunkID int64, chunkIndex, totalChunks int32, payload []byte) ([]byte, error) {
	frame, err := c.newMessage("ingress_rev_proxy.NoiseTransportFrame")
	if err != nil {
		return nil, err
	}
	if err := frame.SetField("chunk_id", chunkID); err != nil {
		return nil, err
	}
	if err := frame.SetField("chunk_index", uint32(chunkIndex)); err != nil {
		return nil, err
	}
	if err := frame.SetField("total_chunks", uint32(totalChunks)); err != nil {
		return nil, err
	}
	if err := frame.SetField("payload", payload); err != nil {
		return nil, err
	}
	return frame.Marshal()
}

// Feed consumes one decrypted NoiseTransportFrame plaintext. It returns the
// decoded frame when the chunk_id completed, or nil while waiting for the
// remaining chunks. Malformed, conflicting, or oversized input fails
// boundedly.
func (r *Reassembler) Feed(plaintext []byte) (*DecodedFrame, error) {
	ntf, err := r.codec.newMessage("ingress_rev_proxy.NoiseTransportFrame")
	if err != nil {
		return nil, err
	}
	if err := ntf.Unmarshal(plaintext); err != nil {
		return nil, fmt.Errorf("muse: transport frame: %w", err)
	}

	chunkID := ntf.Int64Field("chunk_id")
	chunkIndex := int32(ntf.Uint64Field("chunk_index"))
	total := int32(ntf.Uint64Field("total_chunks"))
	payload := ntf.BytesField("payload")
	if total < 1 {
		total = 1
	}
	if total > maxTotalChunks {
		return nil, fmt.Errorf("muse: chunk_id %d claims %d chunks, cap %d", chunkID, total, maxTotalChunks)
	}
	if int(chunkIndex) >= int(total) {
		return nil, fmt.Errorf("muse: chunk_id %d index %d out of range (total %d)", chunkID, chunkIndex, total)
	}
	if len(payload) > maxChunkPayload {
		return nil, fmt.Errorf("muse: chunk_id %d payload %d bytes exceeds cap", chunkID, len(payload))
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if total == 1 {
		return r.decodeServiceResponse(payload)
	}

	parts, ok := r.pending[chunkID]
	if !ok {
		if len(r.pending) >= maxPendingChunkIDs {
			return nil, fmt.Errorf("muse: too many pending chunk_ids (cap %d)", maxPendingChunkIDs)
		}
		parts = map[int32][]byte{}
		r.pending[chunkID] = parts
	}
	if prev, dup := parts[chunkIndex]; dup {
		if equalBytes(prev, payload) {
			return nil, nil
		}
		delete(r.pending, chunkID)
		return nil, fmt.Errorf("muse: chunk_id %d duplicate chunk %d with conflicting payload", chunkID, chunkIndex)
	}
	parts[chunkIndex] = payload

	if len(parts) != int(total) {
		return nil, nil
	}
	joined := make([]byte, 0, totalChunkBytes(parts))
	for i := int32(0); i < total; i++ {
		joined = append(joined, parts[i]...)
	}
	delete(r.pending, chunkID)
	if len(joined) > maxReassembledBytes {
		return nil, fmt.Errorf("muse: chunk_id %d reassembled %d bytes exceeds cap", chunkID, len(joined))
	}
	return r.decodeServiceResponse(joined)
}

// decodeServiceResponse parses a joined ServiceResponse payload. Callers
// must hold r.mu.
func (r *Reassembler) decodeServiceResponse(payload []byte) (*DecodedFrame, error) {
	resp, err := r.codec.newMessage("hatch.noise.ServiceResponse")
	if err != nil {
		return nil, err
	}
	if err := resp.Unmarshal(payload); err != nil {
		return nil, fmt.Errorf("muse: service response: %w", err)
	}
	frame, err := r.codec.newMessage("hatch.noise.ServiceFrame")
	if err != nil {
		return nil, err
	}
	if err := frame.Unmarshal(resp.BytesField("payload")); err != nil {
		return nil, fmt.Errorf("muse: service frame: %w", err)
	}

	df := &DecodedFrame{StreamID: frame.Int64Field("stream_id")}
	switch frameKind(frame) {
	case "response":
		df.Kind = KindResponse
		m := frame.MessageField("response")
		if m == nil {
			return nil, errors.New("muse: response frame without response payload")
		}
		df.Status = m.Int32Field("status")
		df.Headers = headerMap(m)
		df.Data = m.BytesField("body")
		df.EndBody = m.BoolField("end_body")
	case "body_chunk":
		df.Kind = KindBodyChunk
		m := frame.MessageField("body_chunk")
		if m == nil {
			return nil, errors.New("muse: body_chunk frame without body_chunk payload")
		}
		df.Data = m.BytesField("data")
		df.EndBody = m.BoolField("end_body")
	case "reset":
		df.Kind = KindReset
		m := frame.MessageField("reset")
		if m == nil {
			return nil, errors.New("muse: reset frame without reset payload")
		}
		df.ResetCode = m.Int32Field("code")
		df.ResetReason = m.StringField("reason")
	default:
		return nil, fmt.Errorf("muse: service frame without known kind")
	}
	return df, nil
}

// BuildServiceRequest serializes a ServiceRequest envelope around an
// ApplicationRequest frame for the given route parameters.
func (c *Codec) BuildServiceRequest(serviceID int32, streamID int64, verb, path string, headers [][2]string, body []byte) ([]byte, error) {
	appReq, err := c.newMessage("hatch.noise.ApplicationRequest")
	if err != nil {
		return nil, err
	}
	if err := appReq.SetField("verb", verb); err != nil {
		return nil, err
	}
	if err := appReq.SetField("path", path); err != nil {
		return nil, err
	}
	if err := appReq.SetField("body", body); err != nil {
		return nil, err
	}
	if err := appReq.SetField("end_body", true); err != nil {
		return nil, err
	}
	if err := setRepeatedHeaders(appReq, "headers", headers); err != nil {
		return nil, err
	}

	frame, err := c.newMessage("hatch.noise.ServiceFrame")
	if err != nil {
		return nil, err
	}
	if err := frame.SetField("stream_id", streamID); err != nil {
		return nil, err
	}
	if err := frame.SetMessageField("request", appReq); err != nil {
		return nil, err
	}
	frameBytes, err := frame.Marshal()
	if err != nil {
		return nil, err
	}

	req, err := c.newMessage("hatch.noise.ServiceRequest")
	if err != nil {
		return nil, err
	}
	if err := req.SetField("service", serviceID); err != nil {
		return nil, err
	}
	if err := req.SetField("payload", frameBytes); err != nil {
		return nil, err
	}
	return req.Marshal()
}

func frameKind(frame *dynamicMessage) string {
	if frame.MessageField("request") != nil {
		return "request"
	}
	if frame.MessageField("response") != nil {
		return "response"
	}
	if frame.MessageField("body_chunk") != nil {
		return "body_chunk"
	}
	if frame.MessageField("reset") != nil {
		return "reset"
	}
	return ""
}

func headerMap(m *dynamicMessage) map[string]string {
	pairs := m.StringFieldPairs("headers", "key", "value")
	if len(pairs) == 0 {
		return nil
	}
	out := make(map[string]string, len(pairs))
	for _, kv := range pairs {
		out[kv[0]] = kv[1]
	}
	return out
}

func totalChunkBytes(parts map[int32][]byte) int {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	return n
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
