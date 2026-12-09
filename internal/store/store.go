// Package store provides crash-safe persistence for account state, session
// records, bounded response lineage, and a bounded JSONL request ring log.
//
// JSON documents are written to a temp file and renamed into place, so a
// crash mid-write never corrupts existing data. The request ring log is an
// append-only JSONL file that is rewritten to its bounded tail once the line
// count exceeds twice the configured cap.
package store

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// AccountState is the single upstream account's cookie and VM status.
type AccountState struct {
	Cookies       map[string]string `json:"cookies"`
	CookieExpires map[string]int64  `json:"cookie_expires,omitempty"`
	NodeID        string            `json:"node_id"`
	VMID          string            `json:"vm_id,omitempty"`
	VMState       string            `json:"vm_state,omitempty"`
	SessionStatus string            `json:"session_status,omitempty"`
	LastRenewedAt time.Time         `json:"last_renewed_at,omitempty"`
	LastExtSyncAt time.Time         `json:"last_ext_sync_at,omitempty"`
	LastError     string            `json:"last_error,omitempty"`
}

// TurnRecord is one message in a session or response transcript.
type TurnRecord struct {
	Role         string `json:"role"`
	Text         string `json:"text,omitempty"`
	ToolCallID   string `json:"tool_call_id,omitempty"`
	ToolCallsRaw string `json:"tool_calls_raw,omitempty"`
}

// SessionRecord is a side-chat registry entry.
type SessionRecord struct {
	ID                  string       `json:"id"`
	Scope               string       `json:"scope"`
	MuseSessionID       string       `json:"muse_session_id"`
	Title               string       `json:"title,omitempty"`
	Mode                string       `json:"mode"`
	TopInstructionsHash string       `json:"top_instructions_hash,omitempty"`
	SchemaHash          string       `json:"schema_hash,omitempty"`
	InFlight            bool         `json:"in_flight"`
	Tainted             bool         `json:"tainted"`
	Turns               []TurnRecord `json:"turns"`
	UpdatedAt           time.Time    `json:"updated_at"`
}

// ResponseRecord is one entry of the bounded response lineage used to
// resolve previous_response_id on /v1/responses.
type ResponseRecord struct {
	ID                  string       `json:"id"`
	SessionScope        string       `json:"session_scope"`
	MuseSessionID       string       `json:"muse_session_id"`
	Mode                string       `json:"mode"`
	TopInstructionsHash string       `json:"top_instructions_hash,omitempty"`
	Turns               []TurnRecord `json:"turns"`
	CreatedAt           time.Time    `json:"created_at"`
}

// RequestLog is one admin-visible request entry in the JSONL ring log.
type RequestLog struct {
	ID         string         `json:"id"`
	Timestamp  time.Time      `json:"timestamp"`
	Path       string         `json:"path"`
	Model      string         `json:"model,omitempty"`
	Mode       string         `json:"mode,omitempty"`
	SessionKey string         `json:"session_key,omitempty"`
	Status     int            `json:"status,omitempty"`
	LatencyMs  int64          `json:"latency_ms,omitempty"`
	ToolCalls  int            `json:"tool_calls,omitempty"`
	Repaired   bool           `json:"repaired,omitempty"`
	Retried    bool           `json:"retried,omitempty"`
	Error      string         `json:"error,omitempty"`
	Detail     *RequestDetail `json:"detail,omitempty"`
}

// RequestDetail carries optional debugging payload excerpts for a log entry.
type RequestDetail struct {
	PromptPreview string   `json:"prompt_preview,omitempty"`
	RawReply      string   `json:"raw_reply,omitempty"`
	ParsedTools   []string `json:"parsed_tools,omitempty"`
}

// SessionStore is the read/write surface sessions use, allowing write-failure
// fault injection in tests.
type SessionStore interface {
	Sessions() []SessionRecord
	SaveSessions(list []SessionRecord) error
}

// Store owns the data directory files: account.json, sessions.json,
// responses.json, and requests.jsonl.
type Store struct {
	mu        sync.RWMutex
	dataDir   string
	maxLogs   int
	account   AccountState
	sessions  []SessionRecord
	responses []ResponseRecord
	logs      []RequestLog
}

const (
	fileAccount   = "account.json"
	fileSessions  = "sessions.json"
	fileResponses = "responses.json"
	fileRequests  = "requests.jsonl"
)

// Open loads the store rooted at dataDir. maxLogs bounds both the response
// lineage and the request ring log; values below 1 default to 500. A stable
// NodeID UUID is generated and persisted on first open.
func Open(dataDir string, maxLogs int) (*Store, error) {
	if dataDir == "" {
		dataDir = "data"
	}
	if maxLogs < 1 {
		maxLogs = 500
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("store: create data dir: %w", err)
	}
	s := &Store{dataDir: dataDir, maxLogs: maxLogs}

	if err := readJSON(filepath.Join(dataDir, fileAccount), &s.account); err != nil {
		return nil, err
	}
	if err := readJSON(filepath.Join(dataDir, fileSessions), &s.sessions); err != nil {
		return nil, err
	}
	if err := readJSON(filepath.Join(dataDir, fileResponses), &s.responses); err != nil {
		return nil, err
	}

	if s.account.NodeID == "" {
		id, err := newUUID()
		if err != nil {
			return nil, fmt.Errorf("store: generate node id: %w", err)
		}
		s.account.NodeID = id
		if err := writeJSONAtomic(filepath.Join(dataDir, fileAccount), s.account); err != nil {
			return nil, fmt.Errorf("store: persist node id: %w", err)
		}
	}

	if err := s.loadLogs(); err != nil {
		return nil, err
	}
	// Keep only the newest maxLogs entries in memory.
	if n := len(s.logs) - maxLogs; n > 0 {
		s.logs = s.logs[n:]
	}
	return s, nil
}

func newUUID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	h := hex.EncodeToString(buf)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], nil
}

// Account returns a copy of the persisted account state.
func (s *Store) Account() AccountState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return copyAccount(s.account)
}

// SaveAccount atomically persists the account state with mode 0600.
func (s *Store) SaveAccount(st AccountState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.Cookies == nil {
		st.Cookies = map[string]string{}
	}
	if err := writeJSONAtomic(filepath.Join(s.dataDir, fileAccount), st); err != nil {
		return err
	}
	s.account = copyAccount(st)
	return nil
}

// Sessions returns a deep copy of the session records under lock.
func (s *Store) Sessions() []SessionRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return copySessions(s.sessions)
}

// SaveSessions atomically persists the full session list.
func (s *Store) SaveSessions(list []SessionRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := writeJSONAtomic(filepath.Join(s.dataDir, fileSessions), list); err != nil {
		return err
	}
	s.sessions = copySessions(list)
	return nil
}

// SaveResponse records a lineage entry, evicting the oldest beyond maxLogs.
func (s *Store) SaveResponse(rec ResponseRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.responses = append(s.responses, rec)
	if n := len(s.responses) - s.maxLogs; n > 0 {
		s.responses = append([]ResponseRecord(nil), s.responses[n:]...)
	}
	return writeJSONAtomic(filepath.Join(s.dataDir, fileResponses), s.responses)
}

// GetResponse looks up a lineage record by ID.
func (s *Store) GetResponse(id string) (ResponseRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := len(s.responses) - 1; i >= 0; i-- {
		if s.responses[i].ID == id {
			return s.responses[i], true
		}
	}
	return ResponseRecord{}, false
}

// AppendLog appends one request entry to requests.jsonl, rewriting the file
// to its bounded tail once the line count exceeds maxLogs*2.
func (s *Store) AppendLog(entry RequestLog) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, entry)
	if n := len(s.logs) - s.maxLogs; n > 0 {
		s.logs = append([]RequestLog(nil), s.logs[n:]...)
	}
	path := filepath.Join(s.dataDir, fileRequests)
	lines, err := countLines(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if lines+1 > s.maxLogs*2 {
		return rewriteLogFile(path, s.logs)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("store: open %s: %w", path, err)
	}
	defer f.Close()
	b, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("store: marshal log: %w", err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("store: append log: %w", err)
	}
	return nil
}

// ListLogs returns at most limit newest entries, newest first.
func (s *Store) ListLogs(limit int) ([]RequestLog, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	all := append([]RequestLog(nil), s.logs...)
	if limit < 0 {
		limit = 0
	}
	if limit > len(all) {
		limit = len(all)
	}
	out := make([]RequestLog, limit)
	copy(out, all[len(all)-limit:])
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

func (s *Store) readLogLines() ([]RequestLog, error) {
	path := filepath.Join(s.dataDir, fileRequests)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: read %s: %w", path, err)
	}
	var out []RequestLog
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var e RequestLog
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return nil, fmt.Errorf("store: parse %s: %w", path, err)
		}
		out = append(out, e)
	}
	return out, nil
}

func (s *Store) loadLogs() error {
	logs, err := s.readLogLines()
	if err != nil {
		return err
	}
	// Bound any pre-existing oversized log at open time.
	if len(logs) > s.maxLogs*2 {
		logs = logs[len(logs)-s.maxLogs*2:]
		if err := rewriteLogFile(filepath.Join(s.dataDir, fileRequests), logs); err != nil {
			return err
		}
	}
	s.logs = logs
	return nil
}

func rewriteLogFile(path string, entries []RequestLog) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			return fmt.Errorf("store: marshal log: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("store: mkdir: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".requests-*")
	if err != nil {
		return fmt.Errorf("store: temp file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		tmp.Close()
		return fmt.Errorf("store: write temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("store: close temp: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("store: rename %s: %w", path, err)
	}
	return nil
}

func countLines(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) != "" {
			n++
		}
	}
	return n, sc.Err()
}

func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: read %s: %w", path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("store: parse %s: %w", path, err)
	}
	return nil
}

func writeJSONAtomic(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("store: marshal %s: %w", path, err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("store: mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("store: temp file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("store: chmod temp: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("store: write temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("store: close temp: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("store: rename %s: %w", path, err)
	}
	return nil
}

func copyAccount(in AccountState) AccountState {
	out := in
	out.Cookies = make(map[string]string, len(in.Cookies))
	for k, v := range in.Cookies {
		out.Cookies[k] = v
	}
	out.CookieExpires = make(map[string]int64, len(in.CookieExpires))
	for k, v := range in.CookieExpires {
		out.CookieExpires[k] = v
	}
	return out
}

func copySessions(in []SessionRecord) []SessionRecord {
	out := make([]SessionRecord, len(in))
	for i, rec := range in {
		out[i] = rec
		out[i].Turns = append([]TurnRecord(nil), rec.Turns...)
	}
	return out
}
