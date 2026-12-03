// Package session owns the single-account turn gate and the scoped side-chat
// registry that keeps 1-to-1 chat isolation on top of one Muse account.
package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"muse-bridge/internal/muse"
	"muse-bridge/internal/store"
)

const (
	// DefaultMaxTurns is the incoming-turn ceiling above which a conversation
	// branches to a fresh side chat.
	DefaultMaxTurns = 30
	// DefaultIdleTTL is how long an untouched side chat is kept before the
	// background sweep deletes it upstream.
	DefaultIdleTTL = 24 * time.Hour

	// ModeImage marks records that every Resolve treats as single-use.
	ModeImage = "image"
	// ModeChat and ModeCode mirror the gateway's two text modes.
	ModeChat = "chat"
	ModeCode = "code"

	scopeAnon = "anon"
)

// ErrSessionNotFound is returned by Delete when no record matches.
var ErrSessionNotFound = errors.New("session: record not found")

// Turn is one normalized conversation turn used for prefix verification.
type Turn struct {
	Role         string
	Text         string
	ToolCallID   string
	ToolCallsRaw string
}

// Resolution is the outcome of matching an incoming request to a side chat.
type Resolution struct {
	SessionID     string
	Scope         string
	MuseSessionID string
	IsNew         bool
	DeltaTurns    []Turn
	NeedsSchema   bool
}

// Manager owns the in-memory session registry plus its persistence.
//
// Two independent locks are used on purpose: mu serializes registry reads and
// writes (so admin List/Delete/Sweep can run while a request executes), and
// turn is the single-account turn gate that serializes Resolve -> dispatch ->
// Commit/Invalidate sequences. No code path takes mu while holding the turn
// gate for a full upstream call, and admin paths never take the turn gate, so
// admin operations cannot deadlock behind a live request.
type Manager struct {
	st     store.SessionStore
	client muse.Client

	maxTurns int
	idleTTL  time.Duration

	mu      sync.Mutex
	records []store.SessionRecord

	turn chan struct{}
	// saveMu serializes snapshot-plus-write so a concurrent admin save can
	// never overwrite a newer turn-state snapshot with an older one.
	saveMu sync.Mutex
}

// NewManager builds the registry and retires any record left InFlight by an
// unclean shutdown or failed disk write.
func NewManager(st store.SessionStore, client muse.Client, maxTurns int, idleTTL time.Duration) (*Manager, error) {
	if st == nil {
		return nil, errors.New("session: nil session store")
	}
	if client == nil {
		return nil, errors.New("session: nil muse client")
	}
	if maxTurns <= 0 {
		maxTurns = DefaultMaxTurns
	}
	if idleTTL <= 0 {
		idleTTL = DefaultIdleTTL
	}

	m := &Manager{
		st:       st,
		client:   client,
		maxTurns: maxTurns,
		idleTTL:  idleTTL,
		records:  cloneRecords(st.Sessions()),
		turn:     make(chan struct{}, 1),
	}

	retired := false
	for i := range m.records {
		if m.records[i].InFlight {
			m.records[i].InFlight = false
			m.records[i].Tainted = true
			retired = true
		}
	}
	if retired {
		if err := m.save(); err != nil {
			return nil, fmt.Errorf("session: retire in-flight records: %w", err)
		}
	}
	return m, nil
}

// save writes the current registry snapshot, serialized against other saves.
func (m *Manager) save() error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	return m.st.SaveSessions(m.snapshot())
}

// MaxTurns reports the effective incoming-turn ceiling.
func (m *Manager) MaxTurns() int { return m.maxTurns }

// IdleTTL reports the effective idle retention window.
func (m *Manager) IdleTTL() time.Duration { return m.idleTTL }

// WithTurnLock runs fn while holding the single-account turn gate. Waiting
// respects ctx cancellation so a queued request aborts promptly.
func (m *Manager) WithTurnLock(ctx context.Context, fn func(context.Context) error) error {
	select {
	case m.turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-m.turn }()

	if err := ctx.Err(); err != nil {
		return err
	}
	return fn(ctx)
}

// List returns a deep copy of the registry for admin inspection.
func (m *Manager) List() []store.SessionRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneRecords(m.records)
}

// BuildScope derives the isolation namespace, most specific first.
func BuildScope(convHeader string, responseScope string, userField string) string {
	if v := strings.TrimSpace(convHeader); v != "" {
		return "conv:" + v
	}
	if v := strings.TrimSpace(responseScope); v != "" {
		return v
	}
	if v := strings.TrimSpace(userField); v != "" {
		return "user:" + v
	}
	return scopeAnon
}

// HashText returns a stable short digest used for instructions and schema
// compatibility checks.
func HashText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// newRecordID generates a stable record id independent of the store's UUIDs.
func newRecordID() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("session: generate record id: %w", err)
	}
	return "s-" + hex.EncodeToString(buf), nil
}

// normalize collapses insignificant whitespace so a re-sent history with
// different padding still matches an exact prefix.
func normalize(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func turnsEqual(a Turn, b store.TurnRecord) bool {
	return a.Role == b.Role &&
		normalize(a.Text) == normalize(b.Text) &&
		a.ToolCallID == b.ToolCallID &&
		normalize(a.ToolCallsRaw) == normalize(b.ToolCallsRaw)
}

func toTurnRecords(turns []Turn) []store.TurnRecord {
	out := make([]store.TurnRecord, len(turns))
	for i, t := range turns {
		out[i] = store.TurnRecord{
			Role:         t.Role,
			Text:         t.Text,
			ToolCallID:   t.ToolCallID,
			ToolCallsRaw: t.ToolCallsRaw,
		}
	}
	return out
}

func cloneRecords(in []store.SessionRecord) []store.SessionRecord {
	if in == nil {
		return nil
	}
	out := make([]store.SessionRecord, len(in))
	for i, r := range in {
		out[i] = r
		out[i].Turns = append([]store.TurnRecord(nil), r.Turns...)
	}
	return out
}
