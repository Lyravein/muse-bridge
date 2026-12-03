package muse

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"muse-bridge/internal/config"
	"muse-bridge/internal/store"
)

func testTLSConfig(t *testing.T, srv *httptest.Server) *tls.Config {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return &tls.Config{RootCAs: pool}
}

func newTestDirectClient(t *testing.T) (*DirectClient, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir(), 50)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cfg := &config.Config{
		PollInterval:      5 * time.Millisecond,
		ChatTimeout:       2 * time.Second,
		ImageTimeout:      2 * time.Second,
		KeepaliveInterval: time.Hour,
	}
	d, err := newDirectClient(cfg, st, false)
	if err != nil {
		t.Fatalf("newDirectClient: %v", err)
	}
	return d, st
}

func TestParseCookiesInput_AllFormats(t *testing.T) {
	t.Run("raw header string", func(t *testing.T) {
		cookies, _, err := ParseCookiesInput(json.RawMessage(`"Cookie: hatch_sess=abc; __Host-x=1"`))
		if err != nil {
			t.Fatalf("ParseCookiesInput: %v", err)
		}
		if cookies["hatch_sess"] != "abc" || cookies["__Host-x"] != "1" {
			t.Fatalf("cookies = %v", cookies)
		}
	})

	t.Run("dict wrapper", func(t *testing.T) {
		cookies, _, err := ParseCookiesInput(json.RawMessage(`{"cookies":{"hatch_sess":"abc"}}`))
		if err != nil {
			t.Fatalf("ParseCookiesInput: %v", err)
		}
		if cookies["hatch_sess"] != "abc" {
			t.Fatalf("cookies = %v", cookies)
		}
	})

	t.Run("flat dict ignores empty values", func(t *testing.T) {
		cookies, _, err := ParseCookiesInput(json.RawMessage(`{"hatch_sess":"abc","blank":""}`))
		if err != nil {
			t.Fatalf("ParseCookiesInput: %v", err)
		}
		if cookies["hatch_sess"] != "abc" {
			t.Fatalf("cookies = %v", cookies)
		}
		if _, ok := cookies["blank"]; ok {
			t.Fatalf("empty cookie value kept: %v", cookies)
		}
	})

	t.Run("editthiscookie array", func(t *testing.T) {
		cookies, expires, err := ParseCookiesInput(json.RawMessage(
			`[{"name":"hatch_sess","value":"abc","expirationDate":1893456000}]`))
		if err != nil {
			t.Fatalf("ParseCookiesInput: %v", err)
		}
		if cookies["hatch_sess"] != "abc" {
			t.Fatalf("cookies = %v", cookies)
		}
		if expires["hatch_sess"] != 1893456000 {
			t.Fatalf("expires = %v", expires)
		}
	})

	t.Run("missing hatch_sess", func(t *testing.T) {
		_, _, err := ParseCookiesInput(json.RawMessage(`{"cookies":{"other":"1"}}`))
		if !errors.Is(err, ErrAuthRejected) {
			t.Fatalf("err = %v, want ErrAuthRejected", err)
		}
	})

	t.Run("empty hatch_sess", func(t *testing.T) {
		_, _, err := ParseCookiesInput(json.RawMessage(`{"cookies":{"hatch_sess":""}}`))
		if !errors.Is(err, ErrAuthRejected) {
			t.Fatalf("err = %v, want ErrAuthRejected", err)
		}
	})

	t.Run("extension envelope with cookie array", func(t *testing.T) {
		cookies, expires, err := ParseCookiesInput(json.RawMessage(
			`{"source":"extension","cookies":[{"name":"hatch_sess","value":"ext-tok","expirationDate":1893456000}]}`))
		if err != nil {
			t.Fatalf("ParseCookiesInput: %v", err)
		}
		if cookies["hatch_sess"] != "ext-tok" || expires["hatch_sess"] != 1893456000 {
			t.Fatalf("cookies=%v expires=%v", cookies, expires)
		}
	})

	t.Run("dashboard wrapper with cookie header string", func(t *testing.T) {
		cookies, _, err := ParseCookiesInput(json.RawMessage(`{"cookies":"Cookie: hatch_sess=dash-tok; __Host-x=1"}`))
		if err != nil {
			t.Fatalf("ParseCookiesInput: %v", err)
		}
		if cookies["hatch_sess"] != "dash-tok" || cookies["__Host-x"] != "1" {
			t.Fatalf("cookies = %v", cookies)
		}
	})
}

func TestAuthClient_RenewSessionAndWakeVM(t *testing.T) {
	var (
		mu        sync.Mutex
		woken     bool
		postCalls []string
		wakeHdr   http.Header
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/session":
			if r.Method != http.MethodGet {
				t.Errorf("/api/session method = %s, want GET", r.Method)
			}
			if got := r.Header.Get("Cookie"); got == "" {
				t.Errorf("/api/session missing Cookie header")
			}
			http.SetCookie(w, &http.Cookie{Name: "hatch_sess", Value: "rotated", Path: "/"})
			state := "SLEEPING"
			if woken {
				state = "RUNNING"
			}
			writeJSON(w, map[string]any{"vm_id": "vm-1", "vm_state": state, "status": "ok"})
		case "/api/auth/check":
			if r.Method != http.MethodPost {
				t.Errorf("/api/auth/check method = %s, want POST", r.Method)
			}
			writeJSON(w, map[string]any{"access_token": "access-1"})
		case "/api/hatch/vm/wake":
			if r.Method != http.MethodPost {
				t.Errorf("/wake method = %s, want POST", r.Method)
			}
			postCalls = append(postCalls, r.URL.Path)
			wakeHdr = r.Header.Clone()
			woken = true
			writeJSON(w, map[string]any{"ok": true})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	d, st := newTestDirectClient(t)
	if err := st.SaveAccount(store.AccountState{Cookies: map[string]string{"hatch_sess": "expired"}}); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}
	d.auth.baseURL = srv.URL
	d.auth.tlsConfig = testTLSConfig(t, srv)

	snap, err := d.RenewAndWake(context.Background())
	if err != nil {
		t.Fatalf("RenewAndWake: %v", err)
	}
	if !snap.HasCookies {
		t.Fatalf("snapshot = %+v", snap)
	}
	if snap.Connected {
		t.Fatalf("snapshot claims a tunnel before any was dialed: %+v", snap)
	}
	if snap.VMState != "RUNNING" || snap.VMID != "vm-1" {
		t.Fatalf("snapshot vm = %q %q", snap.VMID, snap.VMState)
	}

	acct := st.Account()
	if acct.Cookies["hatch_sess"] != "rotated" {
		t.Fatalf("rotated cookie not persisted: %v", acct.Cookies)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(postCalls) == 0 {
		t.Fatalf("vm wake was never called")
	}
	for _, h := range []string{"Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest"} {
		if wakeHdr.Get(h) == "" {
			t.Fatalf("wake POST missing %s header: %v", h, wakeHdr)
		}
	}
	if wakeHdr.Get("Sec-Fetch-Site") != "same-origin" || wakeHdr.Get("Origin") != "https://muse.ai" {
		t.Fatalf("wake POST browser headers = %v", wakeHdr)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestAuthClient_ForcesHTTP11AgainstHTTP2Server(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"vm_id": "vm-h2", "vm_state": "RUNNING", "status": "ok"})
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	d, st := newTestDirectClient(t)
	if err := st.SaveAccount(store.AccountState{Cookies: map[string]string{"hatch_sess": "tok"}}); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}
	d.auth.baseURL = srv.URL
	d.auth.tlsConfig = testTLSConfig(t, srv)

	info, _, err := d.auth.session(context.Background(), map[string]string{"hatch_sess": "tok"})
	if err != nil {
		t.Fatalf("auth.session against HTTP/2-capable TLS server failed: %v", err)
	}
	if info["vm_id"] != "vm-h2" {
		t.Fatalf("unexpected vm_id: %v", info["vm_id"])
	}
}
