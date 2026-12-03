package muse

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/flynn/noise"
	"github.com/gorilla/websocket"
	utls "github.com/refraction-networking/utls"
)

// noiseProtocol is the exact Noise suite the muse gateway speaks.
const noiseProtocol = "Noise_XX_25519_AESGCM_SHA256"

// Noise socket limits.
const (
	// noiseMaxPlaintext leaves room for the 16-byte AES-GCM tag inside the
	// 65535-byte Noise message budget.
	noiseMaxPlaintext = 65519
	// noiseSendChunk splits envelopes so each transport frame fits one
	// Noise message.
	noiseSendChunk = 60000
	// defaultCallTimeout bounds one unary upstream call.
	defaultCallTimeout = 30 * time.Second
)

// ErrTunnelTimeout reports an upstream call that produced no complete frame.
var ErrTunnelTimeout = errors.New("muse: gateway response timed out")

// Tunnel is the serialized Noise RPC surface operations depend on. All frame
// reads and writes hold the tunnel's crypto state, so callers must not read
// the socket directly.
type Tunnel interface {
	CallJSON(ctx context.Context, req CallRequest) (map[string]any, error)
	Send(ctx context.Context, req CallRequest) (int64, error)
	Do(ctx context.Context, req CallRequest) ([]byte, ResponseMeta, error)
	Download(ctx context.Context, req CallRequest, maxBytes int64) ([]byte, map[string]string, error)
	PeerIdentity() []byte
	Close() error
}

// CallRequest describes one upstream application request.
type CallRequest struct {
	// Method is the routes.json key, for example "chat.history".
	Method string
	// PathParams fills `{name}` placeholders in the route path.
	PathParams map[string]string
	// PathOverride replaces the route path entirely (already escaped).
	PathOverride string
	// Query appends repeated query parameters.
	Query url.Values
	// Body is JSON-marshaled unless it is nil or already a []byte.
	Body any
	// Timeout bounds the whole exchange; zero uses defaultCallTimeout.
	Timeout time.Duration
}

// ResponseMeta carries the status and lowercased headers of a unary reply.
type ResponseMeta struct {
	Status  int
	Headers map[string]string
}

// DialOptions configures DialNoise.
type DialOptions struct {
	// TLSConfig overrides the default TLS config (tests inject a root pool).
	TLSConfig *tls.Config
	// Hello overrides the uTLS fingerprint; zero value uses Chrome.
	Hello utls.ClientHelloID
	// RetryDelays are the waits between retryable upgrade attempts.
	RetryDelays []time.Duration
	// HandshakeTimeout bounds the TCP/TLS/Noise handshake.
	HandshakeTimeout time.Duration
}

// noiseConn is one authenticated Noise XX tunnel over a WebSocket.
type noiseConn struct {
	ws    *websocket.Conn
	codec *Codec
	enc   *noise.CipherState
	dec   *noise.CipherState
	reasm *Reassembler

	// callMu serializes whole unary exchanges so a reply can never be routed
	// to the wrong caller.
	callMu sync.Mutex
	// writeMu guards the encryption nonce and the socket write.
	writeMu sync.Mutex
	// readMu guards the decryption nonce and the socket read.
	readMu sync.Mutex

	stream    int64
	peerKey   []byte
	closeOnce sync.Once
}

// DialNoise opens a WebSocket to rawURL and completes the Noise XX handshake.
// Retryable edge statuses (502/503/504) are retried with the configured
// delays. rawURL may be ws:// (plain, for tests) or wss:// (Chrome TLS).
func DialNoise(ctx context.Context, rawURL string, codec *Codec, opts DialOptions) (Tunnel, error) {
	if codec == nil {
		var err error
		if codec, err = LoadCodec(); err != nil {
			return nil, err
		}
	}
	if opts.HandshakeTimeout <= 0 {
		opts.HandshakeTimeout = 20 * time.Second
	}
	delays := opts.RetryDelays
	if delays == nil {
		delays = []time.Duration{time.Second, 2 * time.Second}
	}

	var lastErr error
	for attempt := 0; ; attempt++ {
		ws, retryable, err := dialWebSocketOnce(ctx, rawURL, opts)
		if err == nil {
			return finishHandshake(ctx, ws, codec, opts)
		}
		lastErr = err
		if !retryable || attempt >= len(delays) {
			return nil, lastErr
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delays[attempt]):
		}
	}
}

func dialWebSocketOnce(ctx context.Context, rawURL string, opts DialOptions) (*websocket.Conn, bool, error) {
	dialer := &websocket.Dialer{
		HandshakeTimeout: opts.HandshakeTimeout,
		NetDialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			cfg := utlsConfigFor(opts.TLSConfig, addr)
			hello := opts.Hello
			if hello.Client == "" {
				hello = utls.HelloChrome_Auto
			}
			d := &net.Dialer{Timeout: opts.HandshakeTimeout}
			raw, err := d.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			uconn := utls.UClient(raw, cfg, hello)
			if err := uconn.HandshakeContext(ctx); err != nil {
				_ = raw.Close()
				return nil, fmt.Errorf("muse: chrome tls handshake: %w", err)
			}
			return uconn, nil
		},
	}
	ws, resp, err := dialer.DialContext(ctx, rawURL, nil)
	if err == nil {
		return ws, false, nil
	}
	if resp != nil {
		status := resp.StatusCode
		switch status {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return nil, true, errf(ErrVMUnavailable, "gateway upgrade returned HTTP %d", status)
		default:
			if status >= 300 {
				return nil, false, errf(ErrVMUnavailable, "gateway refused the websocket upgrade (HTTP %d)", status)
			}
		}
	}
	return nil, false, fmt.Errorf("muse: websocket dial: %w", err)
}

// finishHandshake runs the three-message XX handshake with empty payloads,
// matching the web client.
func finishHandshake(ctx context.Context, ws *websocket.Conn, codec *Codec, opts DialOptions) (Tunnel, error) {
	_ = ws.SetReadDeadline(time.Now().Add(opts.HandshakeTimeout))
	cs := noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256)
	static, err := cs.GenerateKeypair(rand.Reader)
	if err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("muse: noise static key: %w", err)
	}
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite:   cs,
		Random:        rand.Reader,
		Pattern:       noise.HandshakeXX,
		Initiator:     true,
		StaticKeypair: static,
	})
	if err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("muse: noise handshake state: %w", err)
	}

	msg, err := func() ([]byte, error) {
		out, _, _, err := hs.WriteMessage(nil, nil)
		if err != nil {
			return nil, err
		}
		return out, ws.WriteMessage(websocket.BinaryMessage, out)
	}()
	_ = msg
	if err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("muse: noise message 1: %w", err)
	}

	_, payload, err := ws.ReadMessage()
	if err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("muse: noise message 2: %w", err)
	}
	if _, _, _, err := hs.ReadMessage(nil, payload); err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("muse: noise message 2 decrypt: %w", err)
	}

	m3, sendCS, recvCS, err := hs.WriteMessage(nil, nil)
	if err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("muse: noise message 3: %w", err)
	}
	if err := ws.WriteMessage(websocket.BinaryMessage, m3); err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("muse: noise message 3 write: %w", err)
	}
	if sendCS == nil || recvCS == nil {
		_ = ws.Close()
		return nil, errors.New("muse: noise handshake did not split cipher state")
	}

	_ = ws.SetReadDeadline(time.Time{})
	conn := &noiseConn{ws: ws, codec: codec, enc: sendCS, dec: recvCS, reasm: NewReassembler(codec), stream: 1}
	conn.peerKey = append([]byte(nil), hs.PeerStatic()...)
	return conn, nil
}
