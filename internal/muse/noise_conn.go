package muse

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// PeerIdentity returns the peer static public key learned in the handshake.
func (n *noiseConn) PeerIdentity() []byte {
	return append([]byte(nil), n.peerKey...)
}

// Close shuts the WebSocket down exactly once.
func (n *noiseConn) Close() error {
	var err error
	n.closeOnce.Do(func() {
		err = n.ws.Close()
	})
	return err
}

const (
	defaultMaxResponseBytes int64 = 32 << 20
	maxErrorBodyBytes       int64 = 1 << 20
)

// CallJSON performs a unary request and decodes a JSON object reply.
func (n *noiseConn) CallJSON(ctx context.Context, req CallRequest) (map[string]any, error) {
	raw, _, err := n.exchange(ctx, req, defaultMaxResponseBytes)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return out, nil
	}
	if err := jsonUnmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("muse: %s non-JSON reply: %s", req.Method, truncate(string(raw), 200))
	}
	if ok, isBool := out["ok"].(bool); isBool && !ok {
		return nil, errf(errors.New("muse: upstream error"), "%s: %v", req.Method, out["error"])
	}
	if result, ok := out["result"]; ok {
		if m, isMap := result.(map[string]any); isMap {
			return m, nil
		}
	}
	return out, nil
}

// Send writes a request without waiting for its reply, returning the stream
// id so later frames can be recognized and discarded.
func (n *noiseConn) Send(ctx context.Context, req CallRequest) (int64, error) {
	n.callMu.Lock()
	defer n.callMu.Unlock()
	return n.writeRequest(ctx, req)
}

// Do performs a unary request and returns the raw body with metadata. A
// non-2xx application status is reported as an *upstreamError.
func (n *noiseConn) Do(ctx context.Context, req CallRequest) ([]byte, ResponseMeta, error) {
	return n.exchange(ctx, req, defaultMaxResponseBytes)
}

// Download performs a unary binary request bounded by maxBytes.
func (n *noiseConn) Download(ctx context.Context, req CallRequest, maxBytes int64) ([]byte, map[string]string, error) {
	limit := maxBytes
	if limit <= 0 {
		limit = defaultMaxResponseBytes
	}
	raw, meta, err := n.exchange(ctx, req, limit)
	if err != nil {
		return nil, nil, err
	}
	return raw, meta.Headers, nil
}

// exchange sends one request and collects its reply body up to maxBytes.
func (n *noiseConn) exchange(ctx context.Context, req CallRequest, maxBytes int64) ([]byte, ResponseMeta, error) {
	n.callMu.Lock()
	defer n.callMu.Unlock()

	sid, err := n.writeRequest(ctx, req)
	if err != nil {
		return nil, ResponseMeta{}, err
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultCallTimeout
	}
	deadline := time.Now().Add(timeout)

	var (
		status  int
		headers map[string]string
		body    []byte
		errBody []byte
		done    bool
	)
	for !done {
		df, err := n.readFrame(ctx, deadline)
		if err != nil {
			return nil, ResponseMeta{}, err
		}
		if df.StreamID != sid {
			continue
		}
		switch df.Kind {
		case KindResponse:
			status = int(df.Status)
			headers = df.Headers
			if status >= 200 && status < 300 {
				if maxBytes > 0 && int64(len(body))+int64(len(df.Data)) > maxBytes {
					_ = n.Close()
					return nil, ResponseMeta{}, fmt.Errorf("muse: %s reply exceeds cap %d bytes", req.Method, maxBytes)
				}
				body = append(body, df.Data...)
			} else if int64(len(errBody)) < maxErrorBodyBytes {
				remaining := int(maxErrorBodyBytes - int64(len(errBody)))
				chunk := df.Data
				if len(chunk) > remaining {
					chunk = chunk[:remaining]
				}
				errBody = append(errBody, chunk...)
			}
			done = df.EndBody
		case KindBodyChunk:
			if status >= 200 && status < 300 {
				if maxBytes > 0 && int64(len(body))+int64(len(df.Data)) > maxBytes {
					_ = n.Close()
					return nil, ResponseMeta{}, fmt.Errorf("muse: %s reply exceeds cap %d bytes", req.Method, maxBytes)
				}
				body = append(body, df.Data...)
			} else if int64(len(errBody)) < maxErrorBodyBytes {
				remaining := int(maxErrorBodyBytes - int64(len(errBody)))
				chunk := df.Data
				if len(chunk) > remaining {
					chunk = chunk[:remaining]
				}
				errBody = append(errBody, chunk...)
			}
			done = df.EndBody
		case KindReset:
			return nil, ResponseMeta{}, fmt.Errorf("muse: %s stream reset %d: %s", req.Method, df.ResetCode, df.ResetReason)
		}
	}
	if status == 0 {
		return nil, ResponseMeta{}, ErrTunnelTimeout
	}
	meta := ResponseMeta{Status: status, Headers: headers}
	if status < 200 || status >= 300 {
		return nil, meta, &upstreamError{Method: req.Method, Status: status, Body: string(errBody)}
	}
	return body, meta, nil
}

// writeRequest serializes and encrypts one request envelope. Callers must
// hold callMu (or accept that a Send may interleave with an exchange).
func (n *noiseConn) writeRequest(ctx context.Context, req CallRequest) (int64, error) {
	route, path, bodyInput, err := n.routeFor(req)
	if err != nil {
		return 0, err
	}
	if route.HTTP == http.MethodGet || route.RequestBody == "empty" {
		bodyInput = nil
	}
	body, err := marshalBody(bodyInput)
	if err != nil {
		return 0, err
	}
	headers := [][2]string{{"x-request-id", newRequestID()}}
	if len(body) > 0 {
		headers = append(headers, [2]string{"content-type", "application/json"})
	}
	sid := n.stream
	n.stream++
	envelope, err := n.codec.BuildServiceRequest(n.codec.RouteServiceID(route), sid, route.HTTP, path, headers, body)
	if err != nil {
		return 0, err
	}
	if err := n.sendEnvelope(ctx, envelope); err != nil {
		return 0, err
	}
	return sid, nil
}

func (n *noiseConn) routeFor(req CallRequest) (Route, string, any, error) {
	route, ok := n.codec.LookupRoute(req.Method)
	path := req.PathOverride
	if !ok {
		// Raw media reads are not in routes.json: the web client requests
		// GET /media/raw/<path> directly over the tunnel.
		if path == "" {
			return Route{}, "", nil, fmt.Errorf("muse: unknown route %q", req.Method)
		}
		route = Route{Method: req.Method, HTTP: "GET", Path: path}
	}
	query := req.Query
	body := req.Body
	if route.HTTP == http.MethodGet && len(query) == 0 && body != nil {
		if promoted := bodyToQuery(body); len(promoted) > 0 {
			query = promoted
			body = nil
		}
	}
	if path == "" {
		path = route.Path
		for k, v := range req.PathParams {
			path = strings.ReplaceAll(path, "{"+k+"}", url.PathEscape(v))
		}
	}
	if len(query) > 0 {
		qs := query.Encode()
		if qs != "" {
			sep := "?"
			if strings.Contains(path, "?") {
				sep = "&"
			}
			path += sep + qs
		}
	}
	return route, path, body, nil
}

func bodyToQuery(body any) url.Values {
	q := url.Values{}
	switch m := body.(type) {
	case map[string]any:
		for k, v := range m {
			if v == nil {
				continue
			}
			q.Set(k, fmt.Sprint(v))
		}
	case map[string]string:
		for k, v := range m {
			if v == "" {
				continue
			}
			q.Set(k, v)
		}
	}
	return q
}

// sendEnvelope encrypts and writes one ServiceRequest, chunking it when the
// envelope exceeds one Noise message.
func (n *noiseConn) sendEnvelope(ctx context.Context, envelope []byte) error {
	var chunkIDRaw [8]byte
	if _, err := rand.Read(chunkIDRaw[:]); err != nil {
		return fmt.Errorf("muse: chunk id: %w", err)
	}
	chunkID := int64(binary.LittleEndian.Uint64(chunkIDRaw[:]))
	chunks := splitPayload(envelope, noiseSendChunk)

	n.writeMu.Lock()
	defer n.writeMu.Unlock()
	for i, part := range chunks {
		frame, err := n.codec.encodeTransportFrame(chunkID, int32(i), int32(len(chunks)), part)
		if err != nil {
			return err
		}
		if len(frame) > noiseMaxPlaintext {
			return fmt.Errorf("muse: transport frame %d bytes exceeds one %s message", len(frame), noiseProtocol)
		}
		ct, err := n.enc.Encrypt(nil, nil, frame)
		if err != nil {
			return fmt.Errorf("muse: noise encrypt: %w", err)
		}
		_ = n.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if err := n.ws.WriteMessage(websocket.BinaryMessage, ct); err != nil {
			return fmt.Errorf("muse: websocket write: %w", err)
		}
	}
	return nil
}

// readFrame reads and decrypts until one complete frame is decoded.
func (n *noiseConn) readFrame(ctx context.Context, deadline time.Time) (*DecodedFrame, error) {
	n.readMu.Lock()
	defer n.readMu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			return nil, ErrTunnelTimeout
		}
		if !deadline.IsZero() {
			_ = n.ws.SetReadDeadline(deadline)
		}
		_, ct, err := n.ws.ReadMessage()
		if err != nil {
			if isTimeout(err) {
				return nil, ErrTunnelTimeout
			}
			return nil, fmt.Errorf("muse: websocket read: %w", err)
		}
		plain, err := n.dec.Decrypt(nil, nil, ct)
		if err != nil {
			return nil, fmt.Errorf("muse: noise decrypt: %w", err)
		}
		df, err := n.reasm.Feed(plain)
		if err != nil {
			return nil, err
		}
		if df != nil {
			return df, nil
		}
	}
}

func splitPayload(payload []byte, size int) [][]byte {
	if len(payload) <= size {
		return [][]byte{payload}
	}
	var out [][]byte
	for len(payload) > 0 {
		n := size
		if len(payload) < n {
			n = len(payload)
		}
		out = append(out, payload[:n])
		payload = payload[n:]
	}
	return out
}

func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func isTimeout(err error) bool {
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return true
	}
	return strings.Contains(err.Error(), "i/o timeout")
}
