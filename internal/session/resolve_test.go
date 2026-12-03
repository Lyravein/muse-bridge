package session

import (
	"testing"
	"time"

	"muse-bridge/internal/store"
)

func TestResolve_PrefixRequiresExactRoleAndText(t *testing.T) {
	st := newFakeStore()
	m := mustManager(t, st, &fakeClient{}, 30, time.Hour)

	r1 := mustResolve(t, m, "conv:strict", "chat", "h1", "", Turn{Role: "user", Text: "u1"})
	mustCommit(t, m, r1, "chat", "h1", "", Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"})

	wrongRole := mustResolve(t, m, "conv:strict", "chat", "h1", "",
		Turn{Role: "system", Text: "u1"}, Turn{Role: "assistant", Text: "a1"}, Turn{Role: "user", Text: "u2"})
	if !wrongRole.IsNew {
		t.Fatal("role mismatch matched a prefix, want IsNew=true")
	}

	wrongText := mustResolve(t, m, "conv:strict", "chat", "h1", "",
		Turn{Role: "user", Text: "u1 "}, Turn{Role: "assistant", Text: "a1!"}, Turn{Role: "user", Text: "u2"})
	if !wrongText.IsNew {
		t.Fatal("text mismatch matched a prefix, want IsNew=true")
	}

	padded := mustResolve(t, m, "conv:strict", "chat", "h1", "",
		Turn{Role: "user", Text: "  u1  "}, Turn{Role: "assistant", Text: " a1 "}, Turn{Role: "user", Text: "u2"})
	if padded.IsNew {
		t.Fatal("whitespace-only differences should normalize to a prefix match")
	}
}

func TestResolve_LongestUnambiguousPrefixAndAmbiguityStartsNewChat(t *testing.T) {
	now := time.Now()
	short := seededRecord("s-short", "conv:long", "muse-short", "chat", "h1", "",
		now.Add(-time.Minute),
		store.TurnRecord{Role: "user", Text: "u1"},
		store.TurnRecord{Role: "assistant", Text: "a1"},
	)
	long := seededRecord("s-long", "conv:long", "muse-long", "chat", "h1", "",
		now,
		store.TurnRecord{Role: "user", Text: "u1"},
		store.TurnRecord{Role: "assistant", Text: "a1"},
		store.TurnRecord{Role: "user", Text: "u2"},
		store.TurnRecord{Role: "assistant", Text: "a2"},
	)
	m := mustManager(t, newFakeStore(short, long), &fakeClient{}, 30, time.Hour)

	got := mustResolve(t, m, "conv:long", "chat", "h1", "",
		Turn{Role: "user", Text: "u1"},
		Turn{Role: "assistant", Text: "a1"},
		Turn{Role: "user", Text: "u2"},
		Turn{Role: "assistant", Text: "a2"},
		Turn{Role: "user", Text: "u3"},
	)
	if got.IsNew || got.MuseSessionID != "muse-long" {
		t.Fatalf("longest prefix not selected: muse=%q IsNew=%v, want muse-long", got.MuseSessionID, got.IsNew)
	}
	if len(got.DeltaTurns) != 1 || got.DeltaTurns[0].Text != "u3" {
		t.Fatalf("delta turns = %+v, want single u3", got.DeltaTurns)
	}

	dupA := seededRecord("s-dup-a", "conv:dup", "muse-dup-a", "chat", "h1", "",
		now, store.TurnRecord{Role: "user", Text: "u1"}, store.TurnRecord{Role: "assistant", Text: "a1"})
	dupB := seededRecord("s-dup-b", "conv:dup", "muse-dup-b", "chat", "h1", "",
		now, store.TurnRecord{Role: "user", Text: "u1"}, store.TurnRecord{Role: "assistant", Text: "a1"})
	m2 := mustManager(t, newFakeStore(dupA, dupB), &fakeClient{}, 30, time.Hour)

	amb := mustResolve(t, m2, "conv:dup", "chat", "h1", "",
		Turn{Role: "user", Text: "u1"},
		Turn{Role: "assistant", Text: "a1"},
		Turn{Role: "user", Text: "u2"},
	)
	if !amb.IsNew {
		t.Fatalf("ambiguous prefix reused muse %q, want a fresh side chat", amb.MuseSessionID)
	}
}

func TestResolve_ReinjectsSchemaWhenToolsChangeAndBranchesAtMaxTurns(t *testing.T) {
	m := mustManager(t, newFakeStore(), &fakeClient{}, 4, time.Hour)

	r1 := mustResolve(t, m, "conv:max", "chat", "h1", "schema-1", Turn{Role: "user", Text: "u1"})
	mustCommit(t, m, r1, "chat", "h1", "schema-1",
		Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"})

	sameSchema := mustResolve(t, m, "conv:max", "chat", "h1", "schema-1",
		Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"}, Turn{Role: "user", Text: "u2"})
	if sameSchema.IsNew || sameSchema.NeedsSchema {
		t.Fatalf("same schema continuation: IsNew=%v NeedsSchema=%v, want false/false", sameSchema.IsNew, sameSchema.NeedsSchema)
	}

	changedSchema := mustResolve(t, m, "conv:max", "chat", "h1", "schema-2",
		Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"}, Turn{Role: "user", Text: "u2"})
	if changedSchema.IsNew || !changedSchema.NeedsSchema {
		t.Fatalf("schema change: IsNew=%v NeedsSchema=%v, want false/true", changedSchema.IsNew, changedSchema.NeedsSchema)
	}

	atBoundary := mustResolve(t, m, "conv:max", "chat", "h1", "schema-1",
		Turn{Role: "user", Text: "u1"},
		Turn{Role: "assistant", Text: "a1"},
		Turn{Role: "user", Text: "u2"},
		Turn{Role: "assistant", Text: "a2"},
	)
	if !atBoundary.IsNew {
		t.Fatalf("len(turns) == maxTurns reused a session, want IsNew=true")
	}

	overBoundary := mustResolve(t, m, "conv:max", "chat", "h1", "schema-1",
		Turn{Role: "user", Text: "u1"},
		Turn{Role: "assistant", Text: "a1"},
		Turn{Role: "user", Text: "u2"},
		Turn{Role: "assistant", Text: "a2"},
		Turn{Role: "user", Text: "u3"},
	)
	if !overBoundary.IsNew {
		t.Fatalf("len(turns) > maxTurns reused a session, want IsNew=true")
	}

	changedMode := mustResolve(t, m, "conv:max", "code", "h1", "schema-1",
		Turn{Role: "user", Text: "u1"}, Turn{Role: "assistant", Text: "a1"}, Turn{Role: "user", Text: "u2"})
	if !changedMode.IsNew {
		t.Fatalf("mode change reused a chat session, want IsNew=true")
	}
}

func TestResolve_ImageModeAlwaysStartsFresh(t *testing.T) {
	st := newFakeStore()
	cl := &fakeClient{}
	m := mustManager(t, st, cl, 30, time.Hour)

	r := mustResolve(t, m, "conv:img", "image", "", "", Turn{Role: "user", Text: "a cat"})
	if !r.IsNew {
		t.Fatal("first image turn IsNew = false, want true")
	}
	mustCommit(t, m, r, "image", "", "", Turn{Role: "user", Text: "a cat"}, Turn{Role: "assistant", Text: "img_1.png"})

	again := mustResolve(t, m, "conv:img", "image", "", "",
		Turn{Role: "user", Text: "a cat"}, Turn{Role: "assistant", Text: "img_1.png"})
	if !again.IsNew {
		t.Fatalf("image turn reused side chat %q, want IsNew=true", again.MuseSessionID)
	}
	if again.MuseSessionID == r.MuseSessionID {
		t.Fatal("image mode must never continue an existing record")
	}

	rec := findRecord(t, st.snapshot(), r.MuseSessionID)
	if rec.InFlight || rec.Tainted {
		t.Fatalf("committed image record InFlight=%v Tainted=%v, want false/false", rec.InFlight, rec.Tainted)
	}
}
