package session

import (
	"context"
	"time"

	"muse-bridge/internal/store"
)

// Resolve matches an incoming conversation against the registry and either
// continues the longest unambiguous exact-prefix match or starts a fresh side
// chat. It must run under WithTurnLock for request paths so two concurrent
// turns cannot both claim the same prefix.
func (m *Manager) Resolve(ctx context.Context, scope string, mode string, topInstructionsHash string, schemaHash string, turns []Turn) (Resolution, error) {
	if err := ctx.Err(); err != nil {
		return Resolution{}, err
	}

	res := Resolution{Scope: scope, IsNew: true}
	if mode == ModeImage || len(turns) >= m.maxTurns {
		return m.startFresh(ctx, res, mode, turns)
	}

	m.mu.Lock()
	best := m.matchLocked(scope, mode, topInstructionsHash, turns)
	if best != nil {
		rec := *best
		res.SessionID = rec.ID
		res.MuseSessionID = rec.MuseSessionID
		res.IsNew = false
		res.NeedsSchema = rec.SchemaHash != schemaHash
		for _, t := range turns[len(rec.Turns):] {
			res.DeltaTurns = append(res.DeltaTurns, Turn(t))
		}
	}
	m.mu.Unlock()

	if !res.IsNew {
		return res, nil
	}
	return m.startFresh(ctx, res, mode, turns)
}

// matchLocked returns the longest unambiguous exact-prefix candidate, or nil
// when no record qualifies or two distinct records tie at the longest length.
func (m *Manager) matchLocked(scope string, mode string, topInstructionsHash string, turns []Turn) *store.SessionRecord {
	var best *store.SessionRecord
	tied := false

	for i := range m.records {
		rec := &m.records[i]
		if rec.Tainted || rec.InFlight {
			continue
		}
		if rec.Scope != scope || rec.Mode != mode {
			continue
		}
		if rec.TopInstructionsHash != topInstructionsHash {
			continue
		}
		// An empty record never proves a shared history; without this guard a
		// zero-length prefix would match every conversation in the scope.
		if len(rec.Turns) == 0 || len(turns) <= len(rec.Turns) {
			continue
		}
		if !prefixMatches(turns, rec.Turns) {
			continue
		}
		switch {
		case best == nil || len(rec.Turns) > len(best.Turns):
			best = rec
			tied = false
		case len(rec.Turns) == len(best.Turns):
			// Two records with the same history length cannot tell which one
			// the client meant, so ambiguity branches to a fresh side chat.
			tied = true
		}
	}
	if best == nil || tied {
		return nil
	}
	return best
}

func prefixMatches(turns []Turn, record []store.TurnRecord) bool {
	if len(record) > len(turns) {
		return false
	}
	for i := range record {
		if !turnsEqual(turns[i], record[i]) {
			return false
		}
	}
	return true
}

// StartFresh forces creation of a brand-new side chat for scope and mode
// without reusing any existing prefix. Used when retrying a turn whose prior
// side chat was hijacked by an upstream cloud VM run.
func (m *Manager) StartFresh(ctx context.Context, scope string, mode string, turns []Turn) (Resolution, error) {
	if err := ctx.Err(); err != nil {
		return Resolution{}, err
	}
	return m.startFresh(ctx, Resolution{Scope: scope, IsNew: true}, mode, turns)
}

// startFresh registers a brand-new side chat upstream and persists the record
// so a crash before Commit still taints it on restart.
func (m *Manager) startFresh(ctx context.Context, res Resolution, mode string, turns []Turn) (Resolution, error) {
	museID, err := m.client.StartSideChat(ctx, sideChatTitle(res.Scope, turns))
	if err != nil {
		return Resolution{}, err
	}

	id, err := newRecordID()
	if err != nil {
		return Resolution{}, err
	}

	rec := store.SessionRecord{
		ID:            id,
		Scope:         res.Scope,
		MuseSessionID: museID,
		Title:         sideChatTitle(res.Scope, turns),
		Mode:          mode,
		InFlight:      true,
		Turns:         nil,
		UpdatedAt:     time.Now().UTC(),
	}

	m.mu.Lock()
	m.records = append(m.records, rec)
	snapshot := cloneRecords(m.records)
	m.mu.Unlock()

	// A fresh record is persisted as InFlight so a crash before Commit still
	// taints it on restart; the pending turn is not yet part of its history.
	if err := m.persist(snapshot); err != nil {
		m.mu.Lock()
		m.dropLocked(id)
		m.mu.Unlock()
		return Resolution{}, err
	}

	res.SessionID = id
	res.MuseSessionID = museID
	res.IsNew = true
	res.DeltaTurns = append([]Turn(nil), turns...)
	res.NeedsSchema = true
	return res, nil
}

func sideChatTitle(scope string, turns []Turn) string {
	for _, t := range turns {
		if t.Role == "user" && normalize(t.Text) != "" {
			text := normalize(t.Text)
			if len(text) > 60 {
				text = text[:60]
			}
			return "muse-bridge " + scope + ": " + text
		}
	}
	return "muse-bridge " + scope
}

// BeginDispatch persists InFlight=true before any prompt byte is written. The
// caller aborts the send when this returns an error.
func (m *Manager) BeginDispatch(res Resolution, mode string, topInstructionsHash string, schemaHash string) error {
	m.mu.Lock()
	rec := m.findLocked(res.SessionID)
	if rec == nil {
		m.mu.Unlock()
		return ErrSessionNotFound
	}
	prevInFlight := rec.InFlight
	prevMode := rec.Mode
	prevTop := rec.TopInstructionsHash
	prevSchema := rec.SchemaHash

	rec.InFlight = true
	rec.Mode = mode
	rec.TopInstructionsHash = topInstructionsHash
	rec.SchemaHash = schemaHash
	rec.UpdatedAt = time.Now().UTC()
	snapshot := cloneRecords(m.records)
	m.mu.Unlock()

	// Resolve creates new records already InFlight; re-saving them is a no-op
	// write but keeps the write-attempted boundary explicit for every turn.
	if err := m.persist(snapshot); err != nil {
		m.mu.Lock()
		if cur := m.findLocked(res.SessionID); cur != nil {
			cur.InFlight = prevInFlight
			cur.Mode = prevMode
			cur.TopInstructionsHash = prevTop
			cur.SchemaHash = prevSchema
		}
		m.mu.Unlock()
		return err
	}
	return nil
}

// Commit records the full authoritative history and clears InFlight. A failed
// save retires the record in memory so the running process never reuses a
// desynced side chat.
func (m *Manager) Commit(res Resolution, mode string, topInstructionsHash string, schemaHash string, fullTurns []Turn) error {
	m.mu.Lock()
	rec := m.findLocked(res.SessionID)
	if rec == nil {
		m.mu.Unlock()
		return ErrSessionNotFound
	}
	rec.Mode = mode
	rec.TopInstructionsHash = topInstructionsHash
	rec.SchemaHash = schemaHash
	rec.Turns = toTurnRecords(fullTurns)
	rec.InFlight = false
	rec.UpdatedAt = time.Now().UTC()
	snapshot := cloneRecords(m.records)
	m.mu.Unlock()

	if err := m.persist(snapshot); err != nil {
		m.retire(res.SessionID)
		return err
	}
	return nil
}

// Invalidate retires a side chat after a possibly-dispatched failure. The
// in-memory taint happens before the save so a disk failure cannot leave the
// live process believing the session is still usable.
func (m *Manager) Invalidate(res Resolution) error {
	m.retire(res.SessionID)
	return m.save()
}

func (m *Manager) retire(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec := m.findLocked(id); rec != nil {
		rec.Tainted = true
		rec.InFlight = false
		rec.UpdatedAt = time.Now().UTC()
	}
}

// persist writes a caller-supplied snapshot under the save serialization lock.
func (m *Manager) persist(snapshot []store.SessionRecord) error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	return m.st.SaveSessions(snapshot)
}

func (m *Manager) snapshot() []store.SessionRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneRecords(m.records)
}

func (m *Manager) findLocked(id string) *store.SessionRecord {
	for i := range m.records {
		if m.records[i].ID == id {
			return &m.records[i]
		}
	}
	return nil
}

func (m *Manager) dropLocked(id string) {
	for i := range m.records {
		if m.records[i].ID == id {
			m.records = append(m.records[:i], m.records[i+1:]...)
			return
		}
	}
}

// Delete removes a record by gateway record id or Muse session id and deletes
// the corresponding side chat upstream. Upstream failure keeps the record so
// the operator can retry.
func (m *Manager) Delete(ctx context.Context, idOrMuseSessionID string) error {
	m.mu.Lock()
	var target *store.SessionRecord
	for i := range m.records {
		if m.records[i].ID == idOrMuseSessionID || m.records[i].MuseSessionID == idOrMuseSessionID {
			target = &m.records[i]
			break
		}
	}
	if target == nil {
		m.mu.Unlock()
		return ErrSessionNotFound
	}
	museID := target.MuseSessionID
	m.mu.Unlock()

	// Upstream deletion happens outside mu so admin reads still make progress.
	if err := m.client.DeleteSideChat(ctx, museID); err != nil {
		return err
	}

	m.mu.Lock()
	m.removeByMuseLocked(museID)
	snapshot := cloneRecords(m.records)
	m.mu.Unlock()

	return m.persist(snapshot)
}

// SweepIdle deletes records untouched for longer than the idle TTL. Upstream
// failures keep the record for the next sweep. It never takes the turn gate so
// it cannot block a live request.
func (m *Manager) SweepIdle(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	cutoff := time.Now().UTC().Add(-m.idleTTL)

	m.mu.Lock()
	var expired []string
	for i := range m.records {
		if m.records[i].InFlight {
			continue
		}
		if m.records[i].UpdatedAt.Before(cutoff) {
			expired = append(expired, m.records[i].MuseSessionID)
		}
	}
	m.mu.Unlock()

	if len(expired) == 0 {
		return 0, nil
	}

	removed := 0
	for _, museID := range expired {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		if err := m.client.DeleteSideChat(ctx, museID); err != nil {
			continue
		}
		m.mu.Lock()
		m.removeByMuseLocked(museID)
		m.mu.Unlock()
		removed++
	}
	if removed == 0 {
		return 0, nil
	}

	// The registry is retired in memory before the save so a persistence
	// failure cannot resurrect swept records for the running process.
	if err := m.save(); err != nil {
		return removed, err
	}
	return removed, nil
}

func (m *Manager) removeByMuseLocked(museID string) {
	for i := range m.records {
		if m.records[i].MuseSessionID == museID {
			m.records = append(m.records[:i], m.records[i+1:]...)
			return
		}
	}
}
