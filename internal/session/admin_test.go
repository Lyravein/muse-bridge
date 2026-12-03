package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"muse-bridge/internal/store"
)

func TestManager_ListReturnsCopy(t *testing.T) {
	st := newFakeStore()
	m := mustManager(t, st, &fakeClient{}, 30, time.Hour)

	r := mustResolve(t, m, "conv:list", "chat", "h1", "", Turn{Role: "user", Text: "u1"})
	mustCommit(t, m, r, "chat", "h1", "", Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"})

	list := m.List()
	if len(list) != 1 {
		t.Fatalf("List len = %d, want 1", len(list))
	}
	list[0].Tainted = true
	list[0].Turns[0].Text = "mutated"
	if got := findRecord(t, m.List(), r.MuseSessionID); got.Tainted || got.Turns[0].Text != "u1" {
		t.Fatalf("List returned shared state: %+v", got)
	}
}

func TestManager_DeleteByRecordIDAndMuseSessionID(t *testing.T) {
	st := newFakeStore()
	cl := &fakeClient{}
	m := mustManager(t, st, cl, 30, time.Hour)

	r1 := mustResolve(t, m, "conv:del", "chat", "h1", "", Turn{Role: "user", Text: "u1"})
	mustCommit(t, m, r1, "chat", "h1", "", Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"})
	r2 := mustResolve(t, m, "conv:del", "chat", "h1", "", Turn{Role: "user", Text: "other"})
	mustCommit(t, m, r2, "chat", "h1", "", Turn{Role: "user", Text: "other"}, Turn{Role: "assistant", Text: "a2"})

	rec1 := findRecord(t, m.List(), r1.MuseSessionID)
	if err := m.Delete(context.Background(), rec1.ID); err != nil {
		t.Fatalf("Delete by record id: %v", err)
	}
	if hasRecord(m.List(), r1.MuseSessionID) {
		t.Fatal("record still listed after Delete by record id")
	}
	if !hasRecord(m.List(), r2.MuseSessionID) {
		t.Fatal("Delete removed an unrelated record")
	}

	if err := m.Delete(context.Background(), r2.MuseSessionID); err != nil {
		t.Fatalf("Delete by muse session id: %v", err)
	}
	if len(m.List()) != 0 {
		t.Fatalf("records left after delete = %d, want 0", len(m.List()))
	}

	deleted := cl.deleteCalls()
	if len(deleted) != 2 {
		t.Fatalf("DeleteSideChat calls = %d, want 2 (%v)", len(deleted), deleted)
	}

	if err := m.Delete(context.Background(), "missing"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("Delete(missing) error = %v, want ErrSessionNotFound", err)
	}
}

func TestManager_DeleteUpstreamFailureKeepsRecordAndReturnsError(t *testing.T) {
	st := newFakeStore()
	cl := &fakeClient{deleteErr: errors.New("upstream delete failed")}
	m := mustManager(t, st, cl, 30, time.Hour)

	r := mustResolve(t, m, "conv:delfail", "chat", "h1", "", Turn{Role: "user", Text: "u1"})
	mustCommit(t, m, r, "chat", "h1", "", Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"})

	if err := m.Delete(context.Background(), r.MuseSessionID); err == nil {
		t.Fatal("Delete returned nil after upstream deletion failed")
	}
	if !hasRecord(m.List(), r.MuseSessionID) {
		t.Fatal("record dropped despite upstream delete failure")
	}
}

func TestManager_SweepIdleRemovesExpiredAndKeepsFresh(t *testing.T) {
	now := time.Now()
	old := seededRecord("s-old", "conv:sweep", "muse-old", "chat", "h1", "",
		now.Add(-48*time.Hour), store.TurnRecord{Role: "user", Text: "old"})
	fresh := seededRecord("s-fresh", "conv:sweep", "muse-fresh", "chat", "h1", "",
		now.Add(-time.Minute), store.TurnRecord{Role: "user", Text: "fresh"})
	st := newFakeStore(old, fresh)
	cl := &fakeClient{}
	m := mustManager(t, st, cl, 30, 24*time.Hour)

	n, err := m.SweepIdle(context.Background())
	if err != nil {
		t.Fatalf("SweepIdle: %v", err)
	}
	if n != 1 {
		t.Fatalf("SweepIdle removed %d records, want 1", n)
	}
	if hasRecord(m.List(), "muse-old") {
		t.Fatal("expired record still listed after sweep")
	}
	if !hasRecord(m.List(), "muse-fresh") {
		t.Fatal("fresh record removed by sweep")
	}
	if got := cl.deleteCalls(); len(got) != 1 || got[0] != "muse-old" {
		t.Fatalf("DeleteSideChat calls = %v, want [muse-old]", got)
	}
	if got := len(st.snapshot()); got != 1 {
		t.Fatalf("persisted records = %d, want 1", got)
	}
}

func TestManager_SweepIdleRetiresOnPersistFailure(t *testing.T) {
	old := seededRecord("s-old", "conv:sweepfail", "muse-old", "chat", "h1", "",
		time.Now().Add(-48*time.Hour), store.TurnRecord{Role: "user", Text: "old"})
	st := newFakeStore(old)
	m := mustManager(t, st, &fakeClient{}, 30, 24*time.Hour)

	st.setFail(true)
	if _, err := m.SweepIdle(context.Background()); !errors.Is(err, errInjectedSave) {
		t.Fatalf("SweepIdle error = %v, want injected save failure", err)
	}
	st.setFail(false)
	if hasRecord(m.List(), "muse-old") {
		t.Fatal("swept record still in memory after persistence failure")
	}
}

func TestManager_AdminOpsConcurrentWithTurns(t *testing.T) {
	st := newFakeStore()
	cl := &fakeClient{}
	m := mustManager(t, st, cl, 30, time.Hour)

	for i := 0; i < 5; i++ {
		scope := "conv:concurrent"
		r := mustResolve(t, m, scope, "chat", "h1", "", Turn{Role: "user", Text: "seed"})
		mustCommit(t, m, r, "chat", "h1", "", Turn{Role: "user", Text: "seed"}, Turn{Role: "assistant", Text: "ack"})
	}

	var bg, wg sync.WaitGroup
	stop := make(chan struct{})

	bg.Add(1)
	go func() {
		defer bg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = m.List()
		}
	}()

	bg.Add(1)
	go func() {
		defer bg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = m.SweepIdle(context.Background())
		}
	}()

	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := m.WithTurnLock(context.Background(), func(context.Context) error {
				res, err := m.Resolve(context.Background(), "conv:concurrent", "chat", "h1", "", []Turn{
					{Role: "user", Text: "seed"}, {Role: "assistant", Text: "ack"},
					{Role: "user", Text: "next"}})
				if err != nil {
					return err
				}
				if err := m.BeginDispatch(res, "chat", "h1", ""); err != nil {
					return err
				}
				return m.Commit(res, "chat", "h1", "", []Turn{
					{Role: "user", Text: "seed"}, {Role: "assistant", Text: "ack"},
					{Role: "user", Text: "next"}, {Role: "assistant", Text: "done"}})
			})
			if err != nil {
				t.Errorf("turn %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	close(stop)
	bg.Wait()
}

func TestManager_DeleteDuringHeldTurnLockDoesNotDeadlock(t *testing.T) {
	st := newFakeStore()
	m := mustManager(t, st, &fakeClient{}, 30, time.Hour)

	r := mustResolve(t, m, "conv:delock", "chat", "h1", "", Turn{Role: "user", Text: "u1"})
	mustCommit(t, m, r, "chat", "h1", "", Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"})

	locked := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = m.WithTurnLock(context.Background(), func(context.Context) error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked

	done := make(chan error, 1)
	go func() { done <- m.Delete(context.Background(), r.MuseSessionID) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Delete under turn lock: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Delete blocked on the turn lock, want independent admin locking")
	}
	close(release)
}

func TestManager_NewManagerRequiresStore(t *testing.T) {
	if _, err := NewManager(nil, &fakeClient{}, 30, time.Hour); err == nil {
		t.Fatal("NewManager accepted a nil store")
	}
}

func TestManager_DefaultsMaxTurnsAndTTL(t *testing.T) {
	m := mustManager(t, newFakeStore(), &fakeClient{}, 0, 0)
	if m.MaxTurns() != DefaultMaxTurns {
		t.Fatalf("MaxTurns = %d, want %d", m.MaxTurns(), DefaultMaxTurns)
	}
	if m.IdleTTL() != DefaultIdleTTL {
		t.Fatalf("IdleTTL = %v, want %v", m.IdleTTL(), DefaultIdleTTL)
	}
}

func TestResolve_StartSideChatFailureSurfaces(t *testing.T) {
	cl := &fakeClient{startErr: errors.New("upstream down")}
	m := mustManager(t, newFakeStore(), cl, 30, time.Hour)
	if _, err := m.Resolve(context.Background(), "conv:fail", "chat", "h1", "", []Turn{{Role: "user", Text: "u1"}}); err == nil {
		t.Fatal("Resolve returned nil after StartSideChat failed")
	}
	if len(m.List()) != 0 {
		t.Fatalf("failed StartSideChat left %d records, want 0", len(m.List()))
	}
}

func TestResolve_ContextCancelledBeforeStart(t *testing.T) {
	cl := &fakeClient{}
	m := mustManager(t, newFakeStore(), cl, 30, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Resolve(ctx, "conv:ctx", "chat", "h1", "", []Turn{{Role: "user", Text: "u1"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Resolve error = %v, want context.Canceled", err)
	}
	if cl.startCount() != 0 {
		t.Fatal("Resolve called StartSideChat with a cancelled context")
	}
}

func TestResolve_ImageAlwaysFreshEvenAfterFailedCommit(t *testing.T) {
	st := newFakeStore()
	cl := &fakeClient{}
	m := mustManager(t, st, cl, 30, time.Hour)

	r := mustResolve(t, m, "conv:imgfail", "image", "", "", Turn{Role: "user", Text: "a cat"})
	mustCommit(t, m, r, "image", "", "", Turn{Role: "user", Text: "a cat"}, Turn{Role: "assistant", Text: "img_1.png"})

	// Even a record whose turns are the exact prefix of the incoming history
	// must not be reused for image requests.
	again := mustResolve(t, m, "conv:imgfail", "image", "", "",
		Turn{Role: "user", Text: "a cat"},
		Turn{Role: "assistant", Text: "img_1.png"},
		Turn{Role: "user", Text: "a cat"},
	)
	if !again.IsNew {
		t.Fatal("image Resolve continued an existing record")
	}
	if len(again.DeltaTurns) != 3 {
		t.Fatalf("fresh image resolution DeltaTurns = %d, want full 3-turn replay", len(again.DeltaTurns))
	}
	if !again.NeedsSchema {
		t.Fatal("fresh resolution should request a schema injection")
	}
}

func TestManager_SweepIdleSkipsInFlight(t *testing.T) {
	st := newFakeStore()
	cl := &fakeClient{}
	m := mustManager(t, st, cl, 30, time.Hour)

	r := mustResolve(t, m, "conv:sweepflight", "chat", "h1", "", Turn{Role: "user", Text: "old"})
	mustCommit(t, m, r, "chat", "h1", "", Turn{Role: "user", Text: "old"}, Turn{Role: "assistant", Text: "ack"})

	// An in-flight turn can legitimately look idle while upstream is slow, so
	// the sweeper must skip it regardless of its timestamp.
	m.mu.Lock()
	m.records[0].InFlight = true
	m.records[0].UpdatedAt = time.Now().Add(-72 * time.Hour)
	m.mu.Unlock()
	if err := m.save(); err != nil {
		t.Fatalf("save in-flight record: %v", err)
	}

	n, err := m.SweepIdle(context.Background())
	if err != nil {
		t.Fatalf("SweepIdle: %v", err)
	}
	if n != 0 {
		t.Fatalf("SweepIdle removed %d in-flight records, want 0", n)
	}
	if len(cl.deleteCalls()) != 0 {
		t.Fatal("SweepIdle deleted an in-flight side chat upstream")
	}
}

func TestNewManager_NoWriteWhenNothingInFlight(t *testing.T) {
	st := newFakeStore(seededRecord("s-ok", "conv:ok", "muse-ok", "chat", "h1", "", time.Now(),
		store.TurnRecord{Role: "user", Text: "u1"}, store.TurnRecord{Role: "assistant", Text: "a1"}))
	if _, err := NewManager(st, &fakeClient{}, 30, time.Hour); err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if st.saveCount() != 0 {
		t.Fatalf("NewManager wrote %d times with no in-flight records, want 0", st.saveCount())
	}
}

func TestNewManager_PropagatesRetireSaveFailure(t *testing.T) {
	inFlight := seededRecord("s-flight", "conv:flight", "muse-flight", "chat", "h1", "", time.Now(),
		store.TurnRecord{Role: "user", Text: "u1"})
	inFlight.InFlight = true
	st := newFakeStore(inFlight)
	st.setFail(true)
	if _, err := NewManager(st, &fakeClient{}, 30, time.Hour); !errors.Is(err, errInjectedSave) {
		t.Fatalf("NewManager error = %v, want injected save failure", err)
	}
}
