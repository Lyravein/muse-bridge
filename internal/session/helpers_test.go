package session

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"muse-bridge/internal/muse"
	"muse-bridge/internal/store"
)

var errInjectedSave = errors.New("injected session save failure")

// fakeStore is a store.SessionStore with write-fault injection and a snapshot
// reader that bypasses the Manager.
type fakeStore struct {
	mu      sync.Mutex
	records []store.SessionRecord
	fail    bool
	saves   int
}

func newFakeStore(recs ...store.SessionRecord) *fakeStore {
	return &fakeStore{records: copyRecords(recs)}
}

func (f *fakeStore) Sessions() []store.SessionRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return copyRecords(f.records)
}

func (f *fakeStore) SaveSessions(list []store.SessionRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errInjectedSave
	}
	f.saves++
	f.records = copyRecords(list)
	return nil
}

func (f *fakeStore) setFail(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = v
}

func (f *fakeStore) saveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.saves
}

func (f *fakeStore) snapshot() []store.SessionRecord {
	return f.Sessions()
}

func copyRecords(in []store.SessionRecord) []store.SessionRecord {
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

// fakeClient is an offline muse.Client that records side-chat lifecycle calls.
type fakeClient struct {
	mu        sync.Mutex
	started   int
	titles    []string
	deleted   []string
	startErr  error
	deleteErr error
}

var _ muse.Client = (*fakeClient)(nil)

func (f *fakeClient) Status() muse.StatusSnapshot { return muse.StatusSnapshot{} }

func (f *fakeClient) UpdateCookies(context.Context, map[string]string, map[string]int64, bool) (muse.StatusSnapshot, error) {
	return muse.StatusSnapshot{}, nil
}

func (f *fakeClient) RenewAndWake(context.Context) (muse.StatusSnapshot, error) {
	return muse.StatusSnapshot{}, nil
}

func (f *fakeClient) TestConnection(context.Context) (muse.StatusSnapshot, error) {
	return muse.StatusSnapshot{}, nil
}

func (f *fakeClient) StartSideChat(ctx context.Context, title string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return "", f.startErr
	}
	f.started++
	f.titles = append(f.titles, title)
	return fmt.Sprintf("muse-%d", f.started), nil
}

func (f *fakeClient) DeleteSideChat(_ context.Context, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = append(f.deleted, sessionID)
	return nil
}

func (f *fakeClient) SendChat(context.Context, string, string, func() error, func(string, bool)) (muse.ChatResult, error) {
	return muse.ChatResult{}, nil
}

func (f *fakeClient) GenerateImage(context.Context, string, string, func() error) (muse.ImageResult, error) {
	return muse.ImageResult{}, nil
}

func (f *fakeClient) UploadWorkspaceFile(context.Context, string, []byte) error { return nil }

func (f *fakeClient) Close() error { return nil }

func (f *fakeClient) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.started
}

func (f *fakeClient) titlesSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.titles...)
}

func (f *fakeClient) deleteCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

func mustManager(t *testing.T, st store.SessionStore, cl muse.Client, maxTurns int, ttl time.Duration) *Manager {
	t.Helper()
	m, err := NewManager(st, cl, maxTurns, ttl)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return m
}

func mustResolve(t *testing.T, m *Manager, scope, mode, topHash, schemaHash string, turns ...Turn) Resolution {
	t.Helper()
	res, err := m.Resolve(context.Background(), scope, mode, topHash, schemaHash, turns)
	if err != nil {
		t.Fatalf("Resolve(scope=%q mode=%q): %v", scope, mode, err)
	}
	return res
}

func mustCommit(t *testing.T, m *Manager, res Resolution, mode, topHash, schemaHash string, turns ...Turn) {
	t.Helper()
	if err := m.Commit(res, mode, topHash, schemaHash, turns); err != nil {
		t.Fatalf("Commit(%q): %v", res.MuseSessionID, err)
	}
}

func findRecord(t *testing.T, recs []store.SessionRecord, museID string) store.SessionRecord {
	t.Helper()
	for _, r := range recs {
		if r.MuseSessionID == museID {
			return r
		}
	}
	t.Fatalf("record with muse id %q not found among %d records", museID, len(recs))
	return store.SessionRecord{}
}

func hasRecord(recs []store.SessionRecord, id string) bool {
	for _, r := range recs {
		if r.ID == id || r.MuseSessionID == id {
			return true
		}
	}
	return false
}

func seededRecord(id, scope, museID, mode, topHash, schemaHash string, updated time.Time, turns ...store.TurnRecord) store.SessionRecord {
	return store.SessionRecord{
		ID:                  id,
		Scope:               scope,
		MuseSessionID:       museID,
		Mode:                mode,
		TopInstructionsHash: topHash,
		SchemaHash:          schemaHash,
		Turns:               turns,
		UpdatedAt:           updated,
	}
}
