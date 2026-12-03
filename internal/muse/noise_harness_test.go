package muse

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/flynn/noise"
	"github.com/gorilla/websocket"
)

// noiseUpstream is an in-process responder speaking the muse Noise XX
// protocol over a WebSocket, so transport tests never touch the network.
type noiseUpstream struct {
	t      *testing.T
	codec  *Codec
	server *httptest.Server

	mu       sync.Mutex
	requests []recordedRequest
	handle   func(recordedRequest) (int, []byte, [][2]string)

	failFirstUpgrades int32
	dropsAfterWrite   int32
	upgrades          int32
	// dropHook closes the socket without replying when it returns true.
	dropHook func(recordedRequest) bool
}

type recordedRequest struct {
	Service int32
	Stream  int64
	Verb    string
	Path    string
	Body    []byte
	Headers [][2]string
}

func newNoiseUpstream(t *testing.T, codec *Codec) *noiseUpstream {
	t.Helper()
	u := &noiseUpstream{t: t, codec: codec}
	u.handle = func(recordedRequest) (int, []byte, [][2]string) {
		return 200, []byte(`{"ok":true}`), nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/noise", u.serveWS)
	u.server = httptest.NewServer(mux)
	t.Cleanup(u.server.Close)
	return u
}

func (u *noiseUpstream) url() string {
	return "ws" + strings.TrimPrefix(u.server.URL, "http") + "/v1/noise"
}

func (u *noiseUpstream) requestsSnapshot() []recordedRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]recordedRequest(nil), u.requests...)
}

func (u *noiseUpstream) serveWS(w http.ResponseWriter, r *http.Request) {
	atomic.AddInt32(&u.upgrades, 1)
	if n := atomic.LoadInt32(&u.failFirstUpgrades); n > 0 {
		atomic.AddInt32(&u.failFirstUpgrades, -1)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ws, err := up.Upgrade(w, r, nil)
	if err != nil {
		u.t.Logf("upgrade: %v", err)
		return
	}
	defer ws.Close()

	send, recv, err := u.serverHandshake(ws)
	if err != nil {
		u.t.Logf("handshake: %v", err)
		return
	}
	for {
		_, ct, err := ws.ReadMessage()
		if err != nil {
			return
		}
		plain, err := recv.Decrypt(nil, nil, ct)
		if err != nil {
			u.t.Logf("decrypt: %v", err)
			return
		}
		req, err := u.decodeRequest(plain)
		if err != nil {
			u.t.Logf("decode request: %v", err)
			return
		}
		u.mu.Lock()
		u.requests = append(u.requests, req)
		drop := u.dropHook != nil && u.dropHook(req)
		u.mu.Unlock()
		if drop {
			return
		}

		status, body, headers := u.handle(req)
		payload := buildServiceResponseBytes(u.t, u.codec, req.Stream, int32(status), body, true, headers)
		frame := u.frameBytes(payload, 0, 1)
		out, err := send.Encrypt(nil, nil, frame)
		if err != nil {
			u.t.Logf("encrypt: %v", err)
			return
		}
		if err := ws.WriteMessage(websocket.BinaryMessage, out); err != nil {
			return
		}
		if atomic.LoadInt32(&u.dropsAfterWrite) > 0 {
			return
		}
	}
}

func (u *noiseUpstream) serverHandshake(ws *websocket.Conn) (*noise.CipherState, *noise.CipherState, error) {
	cs := noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256)
	static, err := cs.GenerateKeypair(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite:   cs,
		Random:        rand.Reader,
		Pattern:       noise.HandshakeXX,
		StaticKeypair: static,
	})
	if err != nil {
		return nil, nil, err
	}
	_, m1, err := ws.ReadMessage()
	if err != nil {
		return nil, nil, err
	}
	if _, _, _, err := hs.ReadMessage(nil, m1); err != nil {
		return nil, nil, err
	}
	m2, _, _, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil, nil, err
	}
	if err := ws.WriteMessage(websocket.BinaryMessage, m2); err != nil {
		return nil, nil, err
	}
	_, m3, err := ws.ReadMessage()
	if err != nil {
		return nil, nil, err
	}
	_, recv, send, err := hs.ReadMessage(nil, m3)
	if err != nil {
		return nil, nil, err
	}
	if recv == nil || send == nil {
		return nil, nil, errors.New("handshake did not split")
	}
	return send, recv, nil
}

func (u *noiseUpstream) decodeRequest(plain []byte) (recordedRequest, error) {
	ntf, err := u.codec.newMessage("ingress_rev_proxy.NoiseTransportFrame")
	if err != nil {
		return recordedRequest{}, err
	}
	if err := ntf.Unmarshal(plain); err != nil {
		return recordedRequest{}, err
	}
	req := recordedRequest{Body: ntf.BytesField("payload")}
	sr, err := u.codec.newMessage("hatch.noise.ServiceRequest")
	if err != nil {
		return recordedRequest{}, err
	}
	if err := sr.Unmarshal(req.Body); err != nil {
		return recordedRequest{}, err
	}
	req.Service = sr.Int32Field("service")
	sf, err := u.codec.newMessage("hatch.noise.ServiceFrame")
	if err != nil {
		return recordedRequest{}, err
	}
	if err := sf.Unmarshal(sr.BytesField("payload")); err != nil {
		return recordedRequest{}, err
	}
	req.Stream = sf.Int64Field("stream_id")
	app := sf.MessageField("request")
	if app == nil {
		return recordedRequest{}, errors.New("no application request")
	}
	req.Verb = app.StringField("verb")
	req.Path = app.StringField("path")
	req.Body = app.BytesField("body")
	for _, kv := range app.StringFieldPairs("headers", "key", "value") {
		req.Headers = append(req.Headers, kv)
	}
	return req, nil
}

func (u *noiseUpstream) frameBytes(payload []byte, index, total int32) []byte {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	chunkID := int64(binary.LittleEndian.Uint64(raw[:]))
	frame, err := u.codec.encodeTransportFrame(chunkID, index, total, payload)
	if err != nil {
		u.t.Fatalf("encodeTransportFrame: %v", err)
	}
	return frame
}

// buildServiceResponseBytes serializes a ServiceResponse without needing a
// *testing.T from a helper goroutine.
func buildServiceResponseBytes(t *testing.T, c *Codec, streamID int64, status int32, body []byte, endBody bool, headers [][2]string) []byte {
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
	if err := setRepeatedHeaders(appResp, "headers", headers); err != nil {
		t.Fatalf("set headers: %v", err)
	}
	if err := frame.SetField("stream_id", streamID); err != nil {
		t.Fatalf("set stream_id: %v", err)
	}
	if err := frame.SetMessageField("response", appResp); err != nil {
		t.Fatalf("set response: %v", err)
	}
	frameBytes, err := frame.Marshal()
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	if err := resp.SetField("payload", frameBytes); err != nil {
		t.Fatalf("set payload: %v", err)
	}
	out, err := resp.Marshal()
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	return out
}
