package muse

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"muse-bridge/internal/config"
	"muse-bridge/internal/store"
)

// Sentinel errors surfaced to callers of Client.
var (
	// ErrAuthRejected means muse.ai rejected the stored cookies.
	ErrAuthRejected = errors.New("muse: auth rejected")
	// ErrVMUnavailable means the personal VM is not resolvable or reachable.
	ErrVMUnavailable = errors.New("muse: vm unavailable")
	// ErrUploadUnsupported means the direct protocol refused a workspace
	// upload, so callers must fail explicitly instead of dropping data.
	ErrUploadUnsupported = errors.New("muse: workspace upload unsupported")
	// ErrPossiblyDispatched means a prompt write was attempted, so the
	// side chat may be desynchronized and must never be replayed.
	ErrPossiblyDispatched = errors.New("muse: prompt possibly dispatched")
)

// StatusSnapshot is the account and transport state reported to /admin.
type StatusSnapshot struct {
	Connected      bool      `json:"connected"`
	HasCookies     bool      `json:"has_cookies"`
	CookieExpireAt int64     `json:"cookie_expire_at,omitempty"`
	VMID           string    `json:"vm_id,omitempty"`
	VMState        string    `json:"vm_state,omitempty"`
	SessionStatus  string    `json:"session_status,omitempty"`
	LastRenewedAt  time.Time `json:"last_renewed_at,omitempty"`
	LastExtSyncAt  time.Time `json:"last_ext_sync_at,omitempty"`
	QueueDepth     int       `json:"queue_depth"`
	LastError      string    `json:"last_error,omitempty"`
}

// ChatResult is the finalized assistant reply for one chat turn.
type ChatResult struct {
	MessageID string
	Seq       int64
	Text      string
}

// ImageResult is one downloaded image presentation.
type ImageResult struct {
	Data    []byte
	MIME    string
	Width   int
	Height  int
	Caption string
}

// Client is the upstream muse.ai surface the gateway depends on. It exists so
// HTTP handlers and session coordination can be tested offline.
type Client interface {
	Status() StatusSnapshot
	UpdateCookies(ctx context.Context, cookies map[string]string, expires map[string]int64, fromExtension bool) (StatusSnapshot, error)
	RenewAndWake(ctx context.Context) (StatusSnapshot, error)
	TestConnection(ctx context.Context) (StatusSnapshot, error)
	StartSideChat(ctx context.Context, title string) (string, error)
	DeleteSideChat(ctx context.Context, sessionID string) error
	SendChat(ctx context.Context, sessionID string, prompt string, onBeforeSend func() error, onDelta func(text string, final bool)) (ChatResult, error)
	GenerateImage(ctx context.Context, sessionID string, prompt string, onBeforeSend func() error) (ImageResult, error)
	UploadWorkspaceFile(ctx context.Context, path string, data []byte) error
	Close() error
}

// DirectClient implements Client against the real muse.ai direct protocol.
var _ Client = (*DirectClient)(nil)

// DirectClient is the single-account direct-protocol implementation of Client.
// Every upstream operation runs through one FIFO worker so a single VM and a
// single Noise cipher state are never used concurrently.
type DirectClient struct {
	cfg   *config.Config
	st    *store.Store
	codec *Codec
	auth  *authClient
	w     *worker

	mu          sync.Mutex
	tunnel      Tunnel
	cookieGen   uint64
	tunnelGen   uint64
	vmID        string
	vmState     string
	sessionStat string
	lastRenewed time.Time
	lastExtSync time.Time
	lastErr     string
	closed      bool

	// imageGrace overrides the post-text presentation grace window in tests.
	imageGrace time.Duration
	// dialOverride replaces the bootstrap dial in tests when non-nil.
	dialOverride func(ctx context.Context) (Tunnel, error)
	// noiseURLFn overrides NoiseSocketURL in tests when non-nil.
	noiseURLFn func(vmID, hatchToken string) string
}

// NewDirectClient wires the direct protocol client for the given config and
// store. The tunnel dials lazily on the first operation.
func NewDirectClient(cfg *config.Config, st *store.Store) (*DirectClient, error) {
	return newDirectClient(cfg, st, true)
}

// newDirectClient allows tests to suppress the background keepalive loop.
func newDirectClient(cfg *config.Config, st *store.Store, keepalive bool) (*DirectClient, error) {
	codec, err := LoadCodec()
	if err != nil {
		return nil, err
	}
	d := &DirectClient{
		cfg:   cfg,
		st:    st,
		codec: codec,
		auth:  newAuthClient(st),
	}
	if acct := st.Account(); acct.VMID != "" || !acct.LastExtSyncAt.IsZero() || !acct.LastRenewedAt.IsZero() {
		d.vmID = acct.VMID
		d.vmState = acct.VMState
		d.sessionStat = acct.SessionStatus
		d.lastRenewed = acct.LastRenewedAt
		d.lastExtSync = acct.LastExtSyncAt
		d.lastErr = acct.LastError
	}
	d.w = newWorker(d)
	if keepalive {
		d.w.startKeepalive(cfg.KeepaliveInterval)
	}
	return d, nil
}

// Status returns the last observed account and transport state.
func (d *DirectClient) Status() StatusSnapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	acct := d.st.Account()
	snap := StatusSnapshot{
		Connected:     d.tunnel != nil && !d.closed,
		HasCookies:    len(acct.Cookies) > 0,
		VMID:          d.vmID,
		VMState:       d.vmState,
		SessionStatus: d.sessionStat,
		LastRenewedAt: d.lastRenewed,
		LastExtSyncAt: d.lastExtSync,
		QueueDepth:    d.w.depth(),
		LastError:     d.lastErr,
	}
	for _, exp := range acct.CookieExpires {
		if exp > snap.CookieExpireAt {
			snap.CookieExpireAt = exp
		}
	}
	return snap
}

// Close stops the keepalive loop and closes any open tunnel.
func (d *DirectClient) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	tun := d.tunnel
	d.tunnel = nil
	d.mu.Unlock()

	d.w.stop()
	if tun != nil {
		return tun.Close()
	}
	return nil
}

// UpdateCookies replaces the stored cookies (typically from the extension),
// persists them, and drops the cached tunnel because the hatch token was
// derived from the previous cookie set.
func (d *DirectClient) UpdateCookies(ctx context.Context, cookies map[string]string, expires map[string]int64, fromExtension bool) (StatusSnapshot, error) {
	for k, v := range cookies {
		if v == "" {
			delete(cookies, k)
		}
	}
	acct := d.st.Account()
	acct.Cookies = cookies
	acct.CookieExpires = expires
	acct.LastError = ""
	d.mu.Lock()
	d.cookieGen++
	if fromExtension {
		d.lastExtSync = time.Now()
		acct.LastExtSyncAt = d.lastExtSync
	}
	d.mu.Unlock()
	if err := d.st.SaveAccount(acct); err != nil {
		d.setLastError(err.Error())
		return d.Status(), err
	}
	return d.Status(), nil
}

// RenewAndWake refreshes /api/session, persists rotated cookies, and wakes the
// VM when it reports a sleeping state.
func (d *DirectClient) RenewAndWake(ctx context.Context) (StatusSnapshot, error) {
	acct := d.st.Account()
	if len(acct.Cookies) == 0 {
		return d.Status(), ErrAuthRejected
	}
	info, rotated, err := d.auth.session(ctx, acct.Cookies)
	if err != nil {
		d.setLastError(err.Error())
		return d.Status(), err
	}
	if acct.Cookies == nil {
		acct.Cookies = map[string]string{}
	}
	for k, v := range rotated {
		acct.Cookies[k] = v
	}
	d.mergeVM(&acct, info)
	if err := d.persistAccount(acct); err != nil {
		return d.Status(), err
	}
	if state := vmStateOf(info); state == "SLEEPING" || state == "STOPPED" {
		if err := d.auth.wake(ctx, acct.Cookies, acct.VMID); err != nil {
			d.setLastError(err.Error())
			return d.Status(), err
		}
		info, rotated, err = d.auth.session(ctx, acct.Cookies)
		if err != nil {
			d.setLastError(err.Error())
			return d.Status(), err
		}
		for k, v := range rotated {
			acct.Cookies[k] = v
		}
		d.mergeVM(&acct, info)
		if err := d.persistAccount(acct); err != nil {
			return d.Status(), err
		}
	}
	d.mu.Lock()
	d.lastRenewed = time.Now()
	d.lastErr = ""
	d.mu.Unlock()
	return d.Status(), nil
}

// TestConnection verifies auth, the Noise tunnel, and one cheap history read
// without spending chat quota.
func (d *DirectClient) TestConnection(ctx context.Context) (StatusSnapshot, error) {
	snap, err := d.RenewAndWake(ctx)
	if err != nil {
		return snap, err
	}
	if err := d.run(ctx, func(ctx context.Context, tun Tunnel) error {
		_, err := tun.CallJSON(ctx, CallRequest{Method: "chat.history", Query: url.Values{"limit": {"1"}}})
		return err
	}); err != nil {
		return d.Status(), err
	}
	return d.Status(), nil
}

func (d *DirectClient) mergeVM(acct *store.AccountState, info map[string]any) {
	vmID := stringField(info, "vm_id")
	state := vmStateOf(info)
	d.mu.Lock()
	if vmID != "" {
		d.vmID = vmID
	}
	if state != "" {
		d.vmState = state
	}
	d.sessionStat = stringField(info, "status")
	d.mu.Unlock()
	if vmID != "" {
		acct.VMID = vmID
	}
	if state != "" {
		acct.VMState = state
	}
	if st := stringField(info, "status"); st != "" {
		acct.SessionStatus = st
	}
}

func (d *DirectClient) persistAccount(acct store.AccountState) error {
	acct.LastRenewedAt = time.Now()
	d.mu.Lock()
	d.lastRenewed = acct.LastRenewedAt
	d.mu.Unlock()
	if err := d.st.SaveAccount(acct); err != nil {
		d.setLastError(err.Error())
		return err
	}
	return nil
}

func (d *DirectClient) setLastError(msg string) {
	d.mu.Lock()
	d.lastErr = msg
	d.mu.Unlock()
	acct := d.st.Account()
	acct.LastError = msg
	_ = d.st.SaveAccount(acct)
}

// run queues one operation on the FIFO worker.
func (d *DirectClient) run(ctx context.Context, fn opFunc) error {
	return d.w.submit(ctx, fn)
}

// currentTunnel returns the live tunnel, dialing lazily or refreshing between
// jobs when UpdateCookies rotated credentials while an earlier tunnel existed.
func (d *DirectClient) currentTunnel(ctx context.Context) (Tunnel, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, errors.New("muse: client closed")
	}
	var stale Tunnel
	if d.tunnel != nil {
		if d.tunnelGen == d.cookieGen {
			tun := d.tunnel
			d.mu.Unlock()
			return tun, nil
		}
		stale = d.tunnel
		d.tunnel = nil
	}
	dialGen := d.cookieGen
	d.mu.Unlock()

	if stale != nil {
		_ = stale.Close()
	}

	tun, err := d.dial(ctx)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	if d.tunnel != nil {
		d.mu.Unlock()
		_ = tun.Close()
		return d.tunnel, nil
	}
	d.tunnel = tun
	d.tunnelGen = dialGen
	d.mu.Unlock()
	return tun, nil
}

func (d *DirectClient) dropTunnel() {
	d.mu.Lock()
	tun := d.tunnel
	d.tunnel = nil
	d.mu.Unlock()
	if tun != nil {
		_ = tun.Close()
	}
}

func stringField(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func vmStateOf(info map[string]any) string {
	if v := stringField(info, "vm_state"); v != "" {
		return v
	}
	return stringField(info, "state")
}

func errf(sentinel error, format string, args ...any) error {
	return fmt.Errorf("%w: %s", sentinel, fmt.Sprintf(format, args...))
}

// dial performs the HTTPS bootstrap and opens the Noise tunnel. When a stale
// or sleeping VM reports ErrVMUnavailable (HTTP 502/503), it refreshes /api/session,
// wakes the VM, and retries once.
func (d *DirectClient) dial(ctx context.Context) (Tunnel, error) {
	if d.dialOverride != nil {
		return d.dialOverride(ctx)
	}
	tun, err := d.dialOnce(ctx, false)
	if err == nil || !errors.Is(err, ErrVMUnavailable) {
		return tun, err
	}
	if err := d.recoverVMForDial(ctx); err != nil {
		return nil, err
	}
	return d.dialOnce(ctx, false)
}

func (d *DirectClient) recoverVMForDial(ctx context.Context) error {
	acct := d.st.Account()
	if acct.Cookies[sessionCookieName] == "" {
		return ErrAuthRejected
	}
	info, rotated, err := d.auth.session(ctx, acct.Cookies)
	if err != nil {
		return err
	}
	for k, v := range rotated {
		acct.Cookies[k] = v
	}
	d.mergeVM(&acct, info)
	if err := d.persistAccount(acct); err != nil {
		return err
	}
	if acct.VMID == "" {
		return errf(ErrVMUnavailable, "session reports no vm_id")
	}
	if err := d.auth.wake(ctx, acct.Cookies, acct.VMID); err != nil {
		if errors.Is(err, ErrAuthRejected) {
			return err
		}
	}
	// Refresh /api/session once more in case wake rotated cookies or reassigned VM.
	if info2, rotated2, err2 := d.auth.session(ctx, acct.Cookies); err2 == nil {
		for k, v := range rotated2 {
			acct.Cookies[k] = v
		}
		d.mergeVM(&acct, info2)
		if persistErr := d.persistAccount(acct); persistErr != nil {
			return persistErr
		}
	} else if errors.Is(err2, ErrAuthRejected) {
		return err2
	}
	return nil
}

func (d *DirectClient) dialOnce(ctx context.Context, forceSession bool) (Tunnel, error) {
	acct := d.st.Account()
	if acct.Cookies[sessionCookieName] == "" {
		return nil, errf(ErrAuthRejected, "no stored cookies; supply them from the dashboard or extension")
	}
	vmID := acct.VMID
	if vmID == "" || forceSession {
		info, rotated, err := d.auth.session(ctx, acct.Cookies)
		if err != nil {
			return nil, err
		}
		for k, v := range rotated {
			acct.Cookies[k] = v
		}
		vmID = stringField(info, "vm_id")
		if vmID == "" {
			return nil, errf(ErrVMUnavailable, "session reports no vm_id")
		}
		d.mergeVM(&acct, info)
		if err := d.persistAccount(acct); err != nil {
			return nil, err
		}
	}
	tok, err := d.auth.accessToken(ctx, acct.Cookies)
	if err != nil {
		return nil, err
	}
	hatch, err := d.auth.hatchToken(ctx, acct.Cookies, tok, vmID)
	if err != nil {
		return nil, err
	}
	socketURL := NoiseSocketURL(vmID, hatch)
	if d.noiseURLFn != nil {
		socketURL = d.noiseURLFn(vmID, hatch)
	}
	tun, err := DialNoise(ctx, socketURL, d.codec, DialOptions{TLSConfig: d.auth.tlsConfig})
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.vmID = vmID
	d.lastErr = ""
	d.mu.Unlock()
	return tun, nil
}

// isTransportFailure reports errors that a pre-send reconnect can fix: a
// dead socket, an undecryptable frame, or a timed-out read.
func isTransportFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrTunnelTimeout) {
		return true
	}
	msg := err.Error()
	for _, needle := range []string{
		"websocket read", "websocket write", "noise decrypt",
		"connection reset", "broken pipe", "unexpected EOF", "use of closed network connection",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// isPossiblyDispatched reports whether a prompt write was attempted, so the
// worker must never replay it.
func isPossiblyDispatched(err error) bool {
	return errors.Is(err, ErrPossiblyDispatched)
}
