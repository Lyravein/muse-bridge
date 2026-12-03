package session

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBuildScopePrecedence(t *testing.T) {
	cases := []struct {
		conv, resp, user, want string
	}{
		{"tab1", "user:x", "discord-42", "conv:tab1"},
		{"", "user:x", "discord-42", "user:x"},
		{"", "", "discord-42", "user:discord-42"},
		{"", "", "", "anon"},
	}
	for _, c := range cases {
		if got := BuildScope(c.conv, c.resp, c.user); got != c.want {
			t.Fatalf("BuildScope(%q,%q,%q) = %q, want %q", c.conv, c.resp, c.user, got, c.want)
		}
	}
}

func TestHashTextStableAndDistinct(t *testing.T) {
	a := HashText("be terse")
	if a == "" {
		t.Fatal("HashText returned empty string")
	}
	if HashText("be terse") != a {
		t.Fatal("HashText is not deterministic")
	}
	if HashText("be verbose") == a {
		t.Fatal("HashText collided on distinct inputs")
	}
	if HashText("") == "" {
		t.Fatal("HashText empty input returned empty hash")
	}
}

func TestResolve_SameUserDifferentConversationsStayIsolated(t *testing.T) {
	st := newFakeStore()
	cl := &fakeClient{}
	m := mustManager(t, st, cl, 30, time.Hour)

	r1 := mustResolve(t, m, "user:discord-42", "chat", "h1", "", Turn{Role: "user", Text: "hi"})
	if !r1.IsNew {
		t.Fatalf("first conversation IsNew = false, want true")
	}
	mustCommit(t, m, r1, "chat", "h1", "",
		Turn{Role: "user", Text: "hi"},
		Turn{Role: "assistant", Text: "a1"},
	)

	r2 := mustResolve(t, m, "user:discord-42", "chat", "h1", "", Turn{Role: "user", Text: "write a poem"})
	if !r2.IsNew {
		t.Fatalf("unrelated conversation reused an existing side chat, want IsNew=true")
	}
	if r2.MuseSessionID == r1.MuseSessionID {
		t.Fatalf("both conversations share side chat %q", r2.MuseSessionID)
	}
	mustCommit(t, m, r2, "chat", "h1", "",
		Turn{Role: "user", Text: "write a poem"},
		Turn{Role: "assistant", Text: "a2"},
	)

	f1 := mustResolve(t, m, "user:discord-42", "chat", "h1", "",
		Turn{Role: "user", Text: "hi"},
		Turn{Role: "assistant", Text: "a1"},
		Turn{Role: "user", Text: "next"},
	)
	if f1.IsNew || f1.MuseSessionID != r1.MuseSessionID {
		t.Fatalf("follow-up matched muse %q (IsNew=%v), want %q", f1.MuseSessionID, f1.IsNew, r1.MuseSessionID)
	}
	if len(f1.DeltaTurns) != 1 || f1.DeltaTurns[0].Text != "next" {
		t.Fatalf("delta turns = %+v, want single %q", f1.DeltaTurns, "next")
	}

	f2 := mustResolve(t, m, "user:discord-42", "chat", "h1", "",
		Turn{Role: "user", Text: "write a poem"},
		Turn{Role: "assistant", Text: "a2"},
		Turn{Role: "user", Text: "more"},
	)
	if f2.IsNew || f2.MuseSessionID != r2.MuseSessionID {
		t.Fatalf("second follow-up matched muse %q (IsNew=%v), want %q", f2.MuseSessionID, f2.IsNew, r2.MuseSessionID)
	}
	if len(f2.DeltaTurns) != 1 || f2.DeltaTurns[0].Text != "more" {
		t.Fatalf("delta turns = %+v, want single %q", f2.DeltaTurns, "more")
	}

	if got := len(st.snapshot()); got != 2 {
		t.Fatalf("persisted records = %d, want 2 isolated conversations", got)
	}
	if cl.startCount() != 2 {
		t.Fatalf("StartSideChat calls = %d, want 2", cl.startCount())
	}
}

func TestResolve_ExplicitConvScopeRequiresPrefixAndInstructionsMatch(t *testing.T) {
	st := newFakeStore()
	cl := &fakeClient{}
	m := mustManager(t, st, cl, 30, time.Hour)

	r1 := mustResolve(t, m, "conv:tab1", "chat", "h1", "", Turn{Role: "user", Text: "u1"})
	mustCommit(t, m, r1, "chat", "h1", "", Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"})
	starts := cl.startCount()

	diverged := mustResolve(t, m, "conv:tab1", "chat", "h1", "", Turn{Role: "user", Text: "u_different"})
	if !diverged.IsNew {
		t.Fatal("diverged history reused the side chat, want fresh StartSideChat")
	}
	if cl.startCount() != starts+1 {
		t.Fatalf("StartSideChat calls = %d, want %d", cl.startCount(), starts+1)
	}

	changed := mustResolve(t, m, "conv:tab1", "chat", "h2", "",
		Turn{Role: "user", Text: "u1"},
		Turn{Role: "assistant", Text: "a1"},
		Turn{Role: "user", Text: "u2"},
	)
	if !changed.IsNew {
		t.Fatal("changed top-level instructions reused the side chat, want IsNew=true")
	}
	if cl.startCount() != starts+2 {
		t.Fatalf("StartSideChat calls = %d, want %d", cl.startCount(), starts+2)
	}

	omitted := mustResolve(t, m, "conv:tab1", "chat", "", "",
		Turn{Role: "user", Text: "u1"},
		Turn{Role: "assistant", Text: "a1"},
		Turn{Role: "user", Text: "u2"},
	)
	if !omitted.IsNew {
		t.Fatal("omitted instructions reused an instructions-baked side chat, want IsNew=true")
	}

	same := mustResolve(t, m, "conv:tab1", "chat", "h1", "",
		Turn{Role: "user", Text: "u1"},
		Turn{Role: "assistant", Text: "a1"},
		Turn{Role: "user", Text: "u2"},
	)
	if same.IsNew || same.MuseSessionID != r1.MuseSessionID {
		t.Fatalf("valid prefix continuation got muse %q (IsNew=%v), want %q", same.MuseSessionID, same.IsNew, r1.MuseSessionID)
	}
	if len(same.DeltaTurns) != 1 || same.DeltaTurns[0].Text != "u2" {
		t.Fatalf("delta turns = %+v, want single u2", same.DeltaTurns)
	}
}

func TestManager_BeginDispatchAndRestartTaintsInFlight(t *testing.T) {
	st := newFakeStore()
	cl := &fakeClient{}
	m := mustManager(t, st, cl, 30, time.Hour)

	r1 := mustResolve(t, m, "conv:crash", "chat", "h1", "", Turn{Role: "user", Text: "u1"})
	mustCommit(t, m, r1, "chat", "h1", "", Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"})

	res := mustResolve(t, m, "conv:crash", "chat", "h1", "",
		Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"}, Turn{Role: "user", Text: "u2"})
	if res.IsNew {
		t.Fatal("second turn should continue the committed side chat")
	}
	if err := m.BeginDispatch(res, "chat", "h1", ""); err != nil {
		t.Fatalf("BeginDispatch: %v", err)
	}
	rec := findRecord(t, st.snapshot(), r1.MuseSessionID)
	if !rec.InFlight {
		t.Fatal("BeginDispatch did not persist InFlight=true on disk")
	}

	m2 := mustManager(t, st, cl, 30, time.Hour)
	after := findRecord(t, st.snapshot(), r1.MuseSessionID)
	if after.InFlight || !after.Tainted {
		t.Fatalf("restart recovery left InFlight=%v Tainted=%v, want false/true", after.InFlight, after.Tainted)
	}

	alt := mustResolve(t, m2, "conv:crash", "chat", "h1", "",
		Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"}, Turn{Role: "user", Text: "u2_alt"})
	if !alt.IsNew || alt.MuseSessionID == r1.MuseSessionID {
		t.Fatalf("tainted record was reused: IsNew=%v muse=%q", alt.IsNew, alt.MuseSessionID)
	}
}

func TestManager_BeginDispatchPersistFailureAbortsBeforeSend(t *testing.T) {
	st := newFakeStore()
	m := mustManager(t, st, &fakeClient{}, 30, time.Hour)

	r1 := mustResolve(t, m, "conv:bdfail", "chat", "h1", "", Turn{Role: "user", Text: "u1"})
	mustCommit(t, m, r1, "chat", "h1", "", Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"})
	res := mustResolve(t, m, "conv:bdfail", "chat", "h1", "",
		Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"}, Turn{Role: "user", Text: "u2"})

	st.setFail(true)
	if err := m.BeginDispatch(res, "chat", "h1", ""); !errors.Is(err, errInjectedSave) {
		t.Fatalf("BeginDispatch error = %v, want injected save failure", err)
	}
	if rec := findRecord(t, m.List(), r1.MuseSessionID); rec.InFlight {
		t.Fatal("BeginDispatch marked the session in flight after a persistence failure")
	}
	if rec := findRecord(t, m.List(), r1.MuseSessionID); rec.Tainted {
		t.Fatal("pre-send BeginDispatch failure must leave the session valid, got tainted")
	}
}

func TestManager_InvalidateRetiresInMemoryOnWriteFailureAndReturnsError(t *testing.T) {
	st := newFakeStore()
	m := mustManager(t, st, &fakeClient{}, 30, time.Hour)

	r1 := mustResolve(t, m, "conv:inv", "chat", "h1", "", Turn{Role: "user", Text: "u1"})
	mustCommit(t, m, r1, "chat", "h1", "", Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"})
	res := mustResolve(t, m, "conv:inv", "chat", "h1", "",
		Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"}, Turn{Role: "user", Text: "u2"})
	if err := m.BeginDispatch(res, "chat", "h1", ""); err != nil {
		t.Fatalf("BeginDispatch: %v", err)
	}

	st.setFail(true)
	if err := m.Invalidate(res); !errors.Is(err, errInjectedSave) {
		t.Fatalf("Invalidate error = %v, want injected save failure", err)
	}
	rec := findRecord(t, m.List(), r1.MuseSessionID)
	if !rec.Tainted || rec.InFlight {
		t.Fatalf("in-memory record after failed Invalidate: Tainted=%v InFlight=%v, want true/false", rec.Tainted, rec.InFlight)
	}

	st.setFail(false)
	alt := mustResolve(t, m, "conv:inv", "chat", "h1", "",
		Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"}, Turn{Role: "user", Text: "u2_alt"})
	if !alt.IsNew || alt.MuseSessionID == r1.MuseSessionID {
		t.Fatalf("retired session reused: IsNew=%v muse=%q", alt.IsNew, alt.MuseSessionID)
	}
}

func TestManager_CommitReturnsErrorAndRetiresOnWriteFailure(t *testing.T) {
	st := newFakeStore()
	m := mustManager(t, st, &fakeClient{}, 30, time.Hour)

	r1 := mustResolve(t, m, "conv:commitfail", "chat", "h1", "", Turn{Role: "user", Text: "u1"})
	mustCommit(t, m, r1, "chat", "h1", "", Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"})
	res := mustResolve(t, m, "conv:commitfail", "chat", "h1", "",
		Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"}, Turn{Role: "user", Text: "u2"})
	if err := m.BeginDispatch(res, "chat", "h1", ""); err != nil {
		t.Fatalf("BeginDispatch: %v", err)
	}

	st.setFail(true)
	err := m.Commit(res, "chat", "h1", "", []Turn{
		{Role: "user", Text: "u1"},
		{Role: "assistant", Text: "a1"},
		{Role: "user", Text: "u2"},
		{Role: "assistant", Text: "a2"},
	})
	if !errors.Is(err, errInjectedSave) {
		t.Fatalf("Commit error = %v, want injected save failure", err)
	}
	rec := findRecord(t, m.List(), r1.MuseSessionID)
	if !rec.Tainted || rec.InFlight {
		t.Fatalf("in-memory record after failed Commit: Tainted=%v InFlight=%v, want true/false", rec.Tainted, rec.InFlight)
	}

	st.setFail(false)
	alt := mustResolve(t, m, "conv:commitfail", "chat", "h1", "",
		Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"}, Turn{Role: "user", Text: "u3"})
	if !alt.IsNew {
		t.Fatal("session desynced by failed Commit was reused, want IsNew=true")
	}
}

func TestManager_WithTurnLockSerializesAndRespectsCancel(t *testing.T) {
	m := mustManager(t, newFakeStore(), &fakeClient{}, 30, time.Hour)

	var active, maxActive int32
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := m.WithTurnLock(context.Background(), func(context.Context) error {
				n := atomic.AddInt32(&active, 1)
				for {
					cur := atomic.LoadInt32(&maxActive)
					if n <= cur || atomic.CompareAndSwapInt32(&maxActive, cur, n) {
						break
					}
				}
				time.Sleep(5 * time.Millisecond)
				atomic.AddInt32(&active, -1)
				return nil
			})
			if err != nil {
				t.Errorf("WithTurnLock: %v", err)
			}
		}()
	}
	wg.Wait()
	if maxActive != 1 {
		t.Fatalf("max concurrent lock holders = %d, want 1", maxActive)
	}

	held := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = m.WithTurnLock(context.Background(), func(context.Context) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	defer close(release)

	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	err := m.WithTurnLock(ctx, func(context.Context) error {
		t.Error("cancelled waiter entered the critical section")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("WithTurnLock error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cancelled waiter took %v to abort", elapsed)
	}
}
