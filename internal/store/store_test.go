package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStore_AccountPermissionsAndAtomicSave(t *testing.T) {
	dataDir := t.TempDir()
	s, err := Open(dataDir, 500)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	st := AccountState{
		Cookies:       map[string]string{"hatch_sess": "abc123"},
		SessionStatus: "active",
	}
	if err := s.SaveAccount(st); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}

	path := filepath.Join(dataDir, "account.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat account.json: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("account.json perms = %v, want 0600", got)
	}

	s2, err := Open(dataDir, 500)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got := s2.Account()
	if got.Cookies["hatch_sess"] != "abc123" {
		t.Fatalf("reloaded cookie = %q, want abc123", got.Cookies["hatch_sess"])
	}
	if got.SessionStatus != "active" {
		t.Fatalf("reloaded status = %q, want active", got.SessionStatus)
	}
}

func TestStore_NodeIDStableAcrossReopen(t *testing.T) {
	dataDir := t.TempDir()
	s1, err := Open(dataDir, 500)
	if err != nil {
		t.Fatalf("open 1: %v", err)
	}
	if s1.Account().NodeID == "" {
		t.Fatal("NodeID empty after first open, want auto-generated UUID")
	}
	s2, err := Open(dataDir, 500)
	if err != nil {
		t.Fatalf("open 2: %v", err)
	}
	if s1.Account().NodeID != s2.Account().NodeID {
		t.Fatalf("NodeID changed across reopen: %q vs %q", s1.Account().NodeID, s2.Account().NodeID)
	}
}

func TestStore_SessionsSnapshotIsDeepCopy(t *testing.T) {
	dataDir := t.TempDir()
	s, err := Open(dataDir, 500)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	list := []SessionRecord{{
		ID:            "sess-1",
		Scope:         "conv-a",
		MuseSessionID: "muse-1",
		Mode:          "code",
		Turns:         []TurnRecord{{Role: "user", Text: "hello"}},
		UpdatedAt:     time.Now(),
	}}
	if err := s.SaveSessions(list); err != nil {
		t.Fatalf("SaveSessions: %v", err)
	}

	got := s.Sessions()
	got[0].MuseSessionID = "mutated"
	got[0].Turns[0].Text = "mutated"

	fresh := s.Sessions()
	if len(fresh) != 1 || fresh[0].MuseSessionID != "muse-1" || fresh[0].Turns[0].Text != "hello" {
		t.Fatalf("Sessions() snapshot not deep-copied under lock: %+v", fresh)
	}
}

func TestStore_RingLogCapsAtMaxEntries(t *testing.T) {
	dataDir := t.TempDir()
	s, err := Open(dataDir, 5)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	base := time.Now().Add(-time.Hour)
	for i := 0; i < 8; i++ {
		if err := s.AppendLog(RequestLog{
			ID:        "req-" + string(rune('a'+i)),
			Timestamp: base.Add(time.Duration(i) * time.Second),
			Path:      "/v1/chat/completions",
			Status:    200,
		}); err != nil {
			t.Fatalf("AppendLog %d: %v", i, err)
		}
	}

	logs, err := s.ListLogs(10)
	if err != nil {
		t.Fatalf("ListLogs: %v", err)
	}
	if len(logs) != 5 {
		t.Fatalf("len(logs) = %d, want 5", len(logs))
	}
	wantOrder := []string{"req-h", "req-g", "req-f", "req-e", "req-d"}
	for i, want := range wantOrder {
		if logs[i].ID != want {
			t.Fatalf("logs[%d].ID = %q, want %q", i, logs[i].ID, want)
		}
	}
}

func TestStore_RingLogTruncatesFileAndSurvivesReopen(t *testing.T) {
	dataDir := t.TempDir()
	s, err := Open(dataDir, 5)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 12; i++ {
		if err := s.AppendLog(RequestLog{
			ID:        "req-" + string(rune('a'+i)),
			Timestamp: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("AppendLog %d: %v", i, err)
		}
	}

	// After exceeding maxLogs*2 lines, the file must be rewritten to a
	// bounded tail rather than growing without limit.
	raw, err := os.ReadFile(filepath.Join(dataDir, "requests.jsonl"))
	if err != nil {
		t.Fatalf("read requests.jsonl: %v", err)
	}
	lines := 0
	for _, line := range splitLines(string(raw)) {
		if line != "" {
			lines++
		}
	}
	if lines > 10 {
		t.Fatalf("requests.jsonl holds %d lines after truncation, want <= maxLogs*2 = 10", lines)
	}

	s2, err := Open(dataDir, 5)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	logs, err := s2.ListLogs(100)
	if err != nil {
		t.Fatalf("ListLogs after reopen: %v", err)
	}
	if len(logs) != 5 {
		t.Fatalf("len(logs) after reopen = %d, want 5", len(logs))
	}
	if logs[0].ID != "req-l" {
		t.Fatalf("newest after reopen = %q, want req-l", logs[0].ID)
	}
}

func TestStore_ResponsesLineageBoundedAndLookup(t *testing.T) {
	dataDir := t.TempDir()
	s, err := Open(dataDir, 5)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	base := time.Now().Add(-time.Hour)
	for i := 0; i < 8; i++ {
		rec := ResponseRecord{
			ID:            "resp-" + string(rune('a'+i)),
			SessionScope:  "conv-a",
			MuseSessionID: "muse-" + string(rune('a'+i)),
			Mode:          "chat",
			Turns:         []TurnRecord{{Role: "user", Text: "turn"}},
			CreatedAt:     base.Add(time.Duration(i) * time.Second),
		}
		if err := s.SaveResponse(rec); err != nil {
			t.Fatalf("SaveResponse %d: %v", i, err)
		}
	}

	if _, err := os.Stat(filepath.Join(dataDir, "responses.json")); err != nil {
		t.Fatalf("responses.json must exist on disk: %v", err)
	}

	if _, ok := s.GetResponse("resp-h"); !ok {
		t.Fatal("GetResponse(resp-h) not found, want newest record present")
	}
	if _, ok := s.GetResponse("resp-c"); ok {
		t.Fatal("GetResponse(resp-c) found, want evicted record absent")
	}
	if _, ok := s.GetResponse("missing"); ok {
		t.Fatal("GetResponse(missing) found, want false")
	}

	s2, err := Open(dataDir, 5)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, ok := s2.GetResponse("resp-h"); !ok {
		t.Fatal("GetResponse(resp-h) after reopen not found, want persisted lineage")
	}
	if _, ok := s2.GetResponse("resp-a"); ok {
		t.Fatal("GetResponse(resp-a) after reopen found, want evicted record dropped")
	}
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}
