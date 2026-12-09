package muse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flynn/noise"
)

func TestNoiseConn_HandshakeAndRPC(t *testing.T) {
	codec, err := LoadCodec()
	if err != nil {
		t.Fatalf("LoadCodec: %v", err)
	}
	up := newNoiseUpstream(t, codec)
	up.handle = func(r recordedRequest) (int, []byte, [][2]string) {
		return 200, []byte(fmt.Sprintf(`{"ok":true,"result":{"path":%q,"body":%q}}`, r.Path, string(r.Body))), nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tun, err := DialNoise(ctx, up.url(), codec, DialOptions{HandshakeTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("DialNoise: %v", err)
	}
	defer tun.Close()

	got, err := tun.CallJSON(ctx, CallRequest{
		Method: "chat.history",
		Query:  map[string][]string{"limit": {"1"}},
	})
	if err != nil {
		t.Fatalf("CallJSON: %v", err)
	}
	if got["path"] != "/chat/history?limit=1" {
		t.Fatalf("path = %v", got["path"])
	}

	reqs := up.requestsSnapshot()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
	if reqs[0].Verb != "GET" || reqs[0].Service != ServiceType["daemon"] {
		t.Fatalf("request = %+v", reqs[0])
	}
	if reqs[0].Headers[0][0] != "x-request-id" || reqs[0].Headers[0][1] == "" {
		t.Fatalf("missing x-request-id: %+v", reqs[0].Headers)
	}

	// Concurrent callers must each receive their own reply: the connection
	// serializes whole exchanges so replies cannot be misrouted.
	var wg sync.WaitGroup
	var failures int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Sprintf(`{"n":%d}`, i)
			reply, err := tun.CallJSON(ctx, CallRequest{Method: "session.start", Body: []byte(body)})
			if err != nil {
				t.Errorf("concurrent CallJSON %d: %v", i, err)
				atomic.AddInt32(&failures, 1)
				return
			}
			if want := "/session/start"; reply["path"] != want {
				t.Errorf("concurrent reply path = %v, want %s", reply["path"], want)
			}
		}(i)
	}
	wg.Wait()
	if failures != 0 {
		t.Fatalf("%d concurrent calls failed", failures)
	}
	if n := len(up.requestsSnapshot()); n != 9 {
		t.Fatalf("upstream saw %d requests, want 9", n)
	}
}

func TestNoiseConn_DialRetries502And503(t *testing.T) {
	codec, err := LoadCodec()
	if err != nil {
		t.Fatalf("LoadCodec: %v", err)
	}
	up := newNoiseUpstream(t, codec)
	atomic.StoreInt32(&up.failFirstUpgrades, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	tun, err := DialNoise(ctx, up.url(), codec, DialOptions{
		HandshakeTimeout: 5 * time.Second,
		RetryDelays:      []time.Duration{10 * time.Millisecond, 10 * time.Millisecond},
	})
	if err != nil {
		t.Fatalf("DialNoise after retryable upgrades: %v", err)
	}
	defer tun.Close()

	if _, err := tun.CallJSON(ctx, CallRequest{Method: "chat.history"}); err != nil {
		t.Fatalf("CallJSON: %v", err)
	}
	if got := atomic.LoadInt32(&up.upgrades); got < 3 {
		t.Fatalf("upgrade attempts = %d, want at least 3", got)
	}
}

func TestNoiseConn_RefusesNonRetryableUpgrade(t *testing.T) {
	codec, err := LoadCodec()
	if err != nil {
		t.Fatalf("LoadCodec: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/noise"
	_, err = DialNoise(ctx, url, codec, DialOptions{HandshakeTimeout: 2 * time.Second})
	if !errors.Is(err, ErrVMUnavailable) {
		t.Fatalf("err = %v, want ErrVMUnavailable", err)
	}
}

func TestSplitPayload_KeepsFramesInsideOneNoiseMessage(t *testing.T) {
	payload := make([]byte, 150000)
	chunks := splitPayload(payload, noiseSendChunk)
	if len(chunks) < 3 {
		t.Fatalf("chunks = %d, want at least 3", len(chunks))
	}
	total := 0
	for i, c := range chunks {
		if len(c) > noiseSendChunk {
			t.Fatalf("chunk %d is %d bytes, over the %d cap", i, len(c), noiseSendChunk)
		}
		if len(c)+64 > noiseMaxPlaintext {
			t.Fatalf("chunk %d plus envelope overhead exceeds %d", i, noiseMaxPlaintext)
		}
		total += len(c)
	}
	if total != len(payload) {
		t.Fatalf("rejoined %d bytes, want %d", total, len(payload))
	}
}

func TestNoiseSuiteNameMatchesProtocol(t *testing.T) {
	cs := noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256)
	// flynn/noise renders "<dh>_<cipher>_<hash>" without the Noise_XX prefix,
	// so the configured protocol string must end with exactly that suite.
	if !strings.HasSuffix(noiseProtocol, string(cs.Name())) {
		t.Fatalf("protocol %q does not select suite %q", noiseProtocol, cs.Name())
	}
	if !strings.HasPrefix(noiseProtocol, "Noise_XX_") {
		t.Fatalf("protocol %q is not an XX handshake", noiseProtocol)
	}
}

func TestServiceIDsDeriveFromEmbeddedRoutes(t *testing.T) {
	codec, err := LoadCodec()
	if err != nil {
		t.Fatalf("LoadCodec: %v", err)
	}
	cases := []struct {
		method string
		want   int32
	}{
		{"chat.stream", ServiceType["daemon"]},
		{"chat.history", ServiceType["daemon"]},
		{"egress.approval.decide", ServiceType["sentinel"]},
	}
	for _, c := range cases {
		route, ok := codec.LookupRoute(c.method)
		if !ok {
			t.Fatalf("%s missing from routes.json", c.method)
		}
		if got := codec.RouteServiceID(route); got != c.want {
			t.Fatalf("%s service id = %d, want %d", c.method, got, c.want)
		}
	}
	if ServiceType["sentinel"] != 1 || ServiceType["daemon"] != 0 {
		t.Fatalf("service enum drifted: %v", ServiceType)
	}
}

func TestNoiseSocketURL_UsesRealGatewayAndEscapesToken(t *testing.T) {
	got := NoiseSocketURL("vm-1", "tok+en/with=chars")
	if !strings.HasPrefix(got, "wss://hatch.metaaivm.com/v1/noise?") {
		t.Fatalf("url = %q", got)
	}
	if !strings.Contains(got, "vm_id=vm-1") {
		t.Fatalf("url missing vm_id: %q", got)
	}
	if strings.Contains(got, "tok+en/with=chars") {
		t.Fatalf("token was not escaped: %q", got)
	}
	if !strings.Contains(got, "auth_token=tok%2Ben%2Fwith%3Dchars") {
		t.Fatalf("url = %q", got)
	}
}

func TestNoiseConn_ConcurrentSendAndCallKeepsStreamsApart(t *testing.T) {
	codec, err := LoadCodec()
	if err != nil {
		t.Fatalf("LoadCodec: %v", err)
	}
	up := newNoiseUpstream(t, codec)
	up.handle = func(r recordedRequest) (int, []byte, [][2]string) {
		body, _ := json.Marshal(map[string]any{"ok": true, "result": map[string]any{"path": r.Path}})
		return 200, body, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tun, err := DialNoise(ctx, up.url(), codec, DialOptions{HandshakeTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("DialNoise: %v", err)
	}
	defer tun.Close()

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := tun.Send(ctx, CallRequest{Method: "chat.stream", Body: map[string]any{"n": 1}}); err != nil {
				t.Errorf("Send: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			got, err := tun.CallJSON(ctx, CallRequest{Method: "chat.history"})
			if err != nil {
				t.Errorf("CallJSON: %v", err)
				return
			}
			if got["path"] != "/chat/history" {
				t.Errorf("misrouted reply: %v", got)
			}
		}()
	}
	wg.Wait()
}

func TestNoiseConn_DownloadRejectsOversizedReply(t *testing.T) {
	codec, err := LoadCodec()
	if err != nil {
		t.Fatalf("LoadCodec: %v", err)
	}
	up := newNoiseUpstream(t, codec)
	up.handle = func(r recordedRequest) (int, []byte, [][2]string) {
		return 200, make([]byte, 4096), [][2]string{{"content-type", "image/png"}}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tun, err := DialNoise(ctx, up.url(), codec, DialOptions{HandshakeTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("DialNoise: %v", err)
	}
	defer tun.Close()

	_, _, err = tun.Download(ctx, CallRequest{Method: "media.raw", PathOverride: "/media/raw/big.png"}, 1024)
	if err == nil || !strings.Contains(err.Error(), "exceeds cap") {
		t.Fatalf("Download oversized err = %v, want exceeds cap error", err)
	}
}
