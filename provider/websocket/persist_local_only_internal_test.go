package websocket

import (
	"context"
	"math/rand"
	"sync/atomic"
	"testing"
	"time"

	"github.com/reearth/ygo/cluster"
	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/persistence"
)

// idSet builds a set from (client, clock, len) triples, in the order given, so
// a test can exercise the unsorted and adjacent-run cases Add leaves behind.
func idSet(runs ...[3]uint64) *crdt.IDSet {
	s := crdt.NewIDSet()
	for _, r := range runs {
		s.Add(crdt.ClientID(r[0]), r[1], r[2])
	}
	return s
}

func TestIDSetWithin(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b *crdt.IDSet
		want bool
	}{
		{"nil a", nil, idSet([3]uint64{1, 0, 5}), true},
		{"empty a", crdt.NewIDSet(), idSet([3]uint64{1, 0, 5}), true},
		{"nil b", idSet([3]uint64{1, 0, 1}), nil, false},
		{"empty b", idSet([3]uint64{1, 0, 1}), crdt.NewIDSet(), false},
		{"exact run", idSet([3]uint64{1, 0, 5}), idSet([3]uint64{1, 0, 5}), true},
		{"strictly inside", idSet([3]uint64{1, 1, 2}), idSet([3]uint64{1, 0, 5}), true},
		{"one past the end", idSet([3]uint64{1, 0, 6}), idSet([3]uint64{1, 0, 5}), false},
		{"one before the start", idSet([3]uint64{1, 0, 2}), idSet([3]uint64{1, 1, 5}), false},
		// Adjacent runs merge, so a want may span what was added separately.
		{"spans two adjacent runs", idSet([3]uint64{1, 3, 4}), idSet([3]uint64{1, 0, 5}, [3]uint64{1, 5, 5}), true},
		{"straddles a gap", idSet([3]uint64{1, 3, 4}), idSet([3]uint64{1, 0, 5}, [3]uint64{1, 6, 5}), false},
		{"client absent from b", idSet([3]uint64{2, 0, 1}), idSet([3]uint64{1, 0, 5}), false},
		{
			"every client covered",
			idSet([3]uint64{1, 0, 2}, [3]uint64{2, 7, 1}),
			idSet([3]uint64{1, 0, 5}, [3]uint64{2, 5, 5}),
			true,
		},
		{
			"one client of two uncovered",
			idSet([3]uint64{1, 0, 2}, [3]uint64{2, 7, 1}),
			idSet([3]uint64{1, 0, 5}, [3]uint64{2, 5, 2}),
			false,
		},
		// The scan walks b once across ascending wants; it must not stop early.
		{
			"several wants per client",
			idSet([3]uint64{1, 0, 2}, [3]uint64{1, 4, 2}, [3]uint64{1, 8, 2}),
			idSet([3]uint64{1, 0, 10}),
			true,
		},
		{
			"last want of several uncovered",
			idSet([3]uint64{1, 0, 2}, [3]uint64{1, 4, 2}, [3]uint64{1, 8, 2}),
			idSet([3]uint64{1, 0, 9}),
			false,
		},
		{
			"wants added out of order",
			idSet([3]uint64{1, 8, 2}, [3]uint64{1, 0, 2}),
			idSet([3]uint64{1, 0, 10}),
			true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := idSetWithin(tc.a, tc.b); got != tc.want {
				t.Fatalf("idSetWithin = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestIDSetWithinMatchesMembership cross-checks the range walk against asking
// b about every clock in a, which is the property the walk stands in for.
func TestIDSetWithinMatchesMembership(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 500; i++ {
		a, b := crdt.NewIDSet(), crdt.NewIDSet()
		var runs [][3]uint64
		for n := rng.Intn(5); n >= 0; n-- {
			client, clock, length := uint64(rng.Intn(3)), uint64(rng.Intn(20)), uint64(1+rng.Intn(5))
			a.Add(crdt.ClientID(client), clock, length)
			runs = append(runs, [3]uint64{client, clock, length})
		}
		for n := rng.Intn(6); n >= 0; n-- {
			b.Add(crdt.ClientID(rng.Intn(3)), uint64(rng.Intn(20)), uint64(1+rng.Intn(6)))
		}

		want := true
		for _, r := range runs {
			for clock := r[1]; clock < r[1]+r[2]; clock++ {
				if !b.Has(crdt.ClientID(r[0]), clock) {
					want = false
				}
			}
		}
		if got := idSetWithin(a, b); got != want {
			t.Fatalf("seed %d: idSetWithin = %v, want %v (a=%v b=%v)", i, got, want, runs, b)
		}
	}
}

// A commit is skipped only against the record the apply in progress published,
// under that apply's own origin. Everything else is stored.
func TestOnlyRelayedStoresWhatItCannotVouchFor(t *testing.T) {
	origin := &relayOriginSentinel{}
	update := textUpdate(t, "hello")
	ids, err := crdt.ContentIDsFromUpdateV1(update)
	if err != nil {
		t.Fatalf("ContentIDsFromUpdateV1: %v", err)
	}

	r := &room{}
	if r.onlyRelayed(update, origin) {
		t.Fatal("no apply in progress: the commit must be stored")
	}

	r.relayed.Store(&relayedApply{origin: origin, inserts: ids.Inserts, deletes: ids.Deletes})
	if !r.onlyRelayed(update, origin) {
		t.Fatal("the apply delivered exactly this commit: it must be skipped")
	}
	if r.onlyRelayed(update, &relayOriginSentinel{}) {
		t.Fatal("another attach's sentinel is not this apply's origin")
	}
	if r.onlyRelayed(update, nil) {
		t.Fatal("a local commit must be stored")
	}
	// A commit that does not decode cannot be vouched for either.
	if r.onlyRelayed([]byte{0xff, 0xff, 0xff, 0xff}, origin) {
		t.Fatal("an undecodable commit must be stored")
	}
}

// applyRelayed publishes no record for an update it cannot decode, so the
// commits of that apply are stored.
func TestApplyRelayedPublishesNoRecordForUndecodableUpdate(t *testing.T) {
	r := &room{doc: crdt.New(), persistLocalOnly: true, relayState: &relayState{sentinel: &relayOriginSentinel{}}}
	if _, _, err := r.applyRelayed([]byte{0xff, 0xff, 0xff, 0xff}); err == nil {
		t.Fatal("want an apply error for an undecodable update")
	}
	if r.relayed.Load() != nil {
		t.Fatal("the record must be cleared when the apply returns")
	}
}

// textUpdate is a V1 update that inserts s into text "t" of a fresh doc.
func textUpdate(t *testing.T, s string) []byte {
	t.Helper()
	doc := crdt.New()
	txt := doc.GetText("t")
	doc.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, s, nil) })
	return crdt.EncodeStateAsUpdateV1(doc, nil)
}

// A relayed apply runs the room's observers, and an observer can reach Inject
// for its own room. Nothing may be held across the apply, or that re-entry
// wedges the room: the nested apply waits for what the outer one holds, and
// the outer cannot finish until its observer returns.
func TestPersistLocalOnlyReentrantInjectDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()
	s := NewServerWithPersistence(persistence.NewLegacyAdapter(persistence.NewMemoryPersistence()))
	s.PersistLocalOnly = true
	relay := cluster.NewMemRelay()
	// Cleanups run last-registered first: the server stops, then the relay.
	// Bounded, so a deadlocked run still fails rather than hanging the binary.
	t.Cleanup(func() { _ = relay.Close() })
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(stopCtx)
	})
	if err := s.AttachRelay(relay); err != nil {
		t.Fatalf("AttachRelay: %v", err)
	}
	// Loads the room; a no-op transaction reports "no changes produced".
	_ = s.Apply(ctx, "room", func(*crdt.Doc, func(func(*crdt.Transaction))) {})
	if s.GetDoc("room") == nil {
		t.Fatal("the room must be loaded")
	}

	nested := textUpdate(t, "nested")
	// A CAS, not sync.Once: a Once re-entered on the same goroutine deadlocks
	// on itself, which would look like the failure this test is watching for.
	var fired atomic.Bool
	s.GetDoc("room").OnUpdate(func([]byte, any) {
		if fired.CompareAndSwap(false, true) {
			_ = s.Inject(ctx, cluster.Inbound{Room: "room", Kind: cluster.KindSync, Data: nested})
		}
	})

	runWithDeadlockGuard(t, func() {
		if err := s.Inject(ctx, cluster.Inbound{
			Room: "room", Kind: cluster.KindSync, Data: textUpdate(t, "outer"),
		}); err != nil {
			t.Errorf("Inject: %v", err)
		}
	})
}
