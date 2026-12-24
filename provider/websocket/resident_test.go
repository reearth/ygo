package websocket

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
)

// Tests of ResidentAdapter: every load, store and compaction names the
// document of the room instance its data belongs to. Each test compares the
// whole sequence of calls, written "store A" for a store naming the first
// instance loaded, "store B" for the second.

const (
	residentWindow  = 50 * time.Millisecond
	residentMaxWait = 500 * time.Millisecond
	residentRetry   = 70 * time.Millisecond
)

var errResidentStore = errors.New("store unavailable")

type residentCall struct {
	op  string
	doc *crdt.Doc
}

// residentStore implements ResidentAdapter and every extension it replaces; a
// call of a replaced method is recorded as "legacy".
type residentStore struct {
	mu        sync.Mutex
	calls     []residentCall
	instances []*crdt.Doc // in the order OnLoadDocument saw them
	rows      [][]byte
	// on, when set, runs in every resident call after it is recorded; its
	// error is the call's.
	on func(ctx context.Context, op string, doc *crdt.Doc) error
}

var (
	_ ResidentAdapter           = (*residentStore)(nil)
	_ PersistenceAdapterContext = (*residentStore)(nil)
	_ CompactableAdapter        = (*residentStore)(nil)
)

func (a *residentStore) record(ctx context.Context, op string, doc *crdt.Doc) error {
	a.mu.Lock()
	a.calls = append(a.calls, residentCall{op, doc})
	on := a.on
	a.mu.Unlock()
	if on != nil {
		return on(ctx, op, doc)
	}
	return nil
}

func (a *residentStore) setOn(on func(ctx context.Context, op string, doc *crdt.Doc) error) {
	a.mu.Lock()
	a.on = on
	a.mu.Unlock()
}

// failNextStore makes the next store fail.
func (a *residentStore) failNextStore() {
	a.setOn(func(_ context.Context, op string, _ *crdt.Doc) error {
		if op != "store" {
			return nil
		}
		a.setOn(nil)
		return errResidentStore
	})
}

// holdNext holds the next call of op until release, which the test's cleanup
// also calls; entered closes when the call starts.
func (a *residentStore) holdNext(t *testing.T, op string) (entered <-chan struct{}, release func()) {
	t.Helper()
	started, held := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(held) }) }
	t.Cleanup(release)
	a.setOn(func(_ context.Context, got string, _ *crdt.Doc) error {
		if got != op {
			return nil
		}
		a.setOn(nil)
		close(started)
		<-held
		return nil
	})
	return started, release
}

func (a *residentStore) LoadResident(ctx context.Context, _ string, doc *crdt.Doc) ([]byte, error) {
	if err := a.record(ctx, "load", doc); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.rows) == 0 {
		return nil, nil
	}
	return crdt.MergeUpdatesV1(a.rows...)
}

func (a *residentStore) StoreResident(ctx context.Context, _ string, doc *crdt.Doc, update []byte) error {
	if err := a.record(ctx, "store", doc); err != nil {
		return err
	}
	a.mu.Lock()
	a.rows = append(a.rows, append([]byte(nil), update...))
	a.mu.Unlock()
	return nil
}

func (a *residentStore) CompactResident(ctx context.Context, _ string, doc *crdt.Doc) error {
	return a.record(ctx, "compact", doc)
}

func (a *residentStore) legacy() error { return a.record(context.Background(), "legacy", nil) }

func (a *residentStore) LoadDoc(string) ([]byte, error)                           { return nil, a.legacy() }
func (a *residentStore) StoreUpdate(string, []byte) error                         { return a.legacy() }
func (a *residentStore) StoreUpdateContext(context.Context, string, []byte) error { return a.legacy() }
func (a *residentStore) Compact(context.Context, string) error                    { return a.legacy() }

// sequence renders the calls so far, naming each document by the order its
// instance loaded in and "?" when it is no instance's.
func (a *residentStore) sequence() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.calls))
	for _, c := range a.calls {
		name := "?"
		for i, doc := range a.instances {
			if doc == c.doc {
				name = string(rune('A' + i))
			}
		}
		out = append(out, c.op+" "+name)
	}
	return out
}

// awaitCalls waits until op has been called n times.
func (a *residentStore) awaitCalls(t *testing.T, op string, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		got := 0
		for _, c := range a.calls {
			if c.op == op {
				got++
			}
		}
		return got >= n
	}, 5*time.Second, time.Millisecond, "waiting for %d calls of %s", n, op)
}

func newResidentServer(t *testing.T, configure func(*Server)) (*Server, *residentStore, *fakeClock) {
	t.Helper()
	a, fc := &residentStore{}, newFakeClock()
	s := newCoalesceServer(a, fc, residentWindow, residentMaxWait)
	s.RetainedRetryFirst = residentRetry
	s.OnLoadDocument = func(_ context.Context, _ string, doc *crdt.Doc) error {
		a.mu.Lock()
		a.instances = append(a.instances, doc)
		a.mu.Unlock()
		return nil
	}
	s.OnRetainedBatch = func(_ string, doc *crdt.Doc, retained bool) {
		op := "stored"
		if retained {
			op = "retained"
		}
		a.mu.Lock()
		a.calls = append(a.calls, residentCall{op, doc})
		a.mu.Unlock()
	}
	if configure != nil {
		configure(s)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	return s, a, fc
}

// openRoom loads room "r", or finds it, with nobody left inside it.
func openRoom(t *testing.T, s *Server) *room {
	t.Helper()
	r, _, err := s.getOrCreateRoom(context.Background(), "r")
	require.NoError(t, err)
	s.releaseInflight(r)
	return r
}

func evictRoom(t *testing.T, s *Server, r *room) {
	t.Helper()
	require.True(t, s.evictIdleRoom("r", r, time.Time{}), "the room must be evicted")
}

func awaitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// Each path that loads, stores or compacts, run by two successive instances of
// one name, names its own instance and calls none of the replaced methods.
func TestUnit_ResidentAdapter_EveryPathNamesItsInstance(t *testing.T) {
	type env struct {
		s  *Server
		a  *residentStore
		fc *fakeClock
	}
	strict := func(s *Server) { s.PersistCoalesceWindow = -1 }
	cases := []struct {
		name      string
		configure func(*Server)
		// run drives instance number n (from 1) until it is unloaded.
		run  func(t *testing.T, e env, r *room, n int)
		want []string // the calls of one instance
	}{
		{
			name: "debounce window",
			run: func(t *testing.T, e env, r *room, n int) {
				applyEdit(r, "x", 0)
				e.fc.nextTimerOfDur(t, residentWindow).fire()
				e.a.awaitCalls(t, "store", n)
				evictRoom(t, e.s, r)
			},
			want: []string{"load", "store", "compact"},
		},
		{
			name: "max wait",
			run: func(t *testing.T, e env, r *room, n int) {
				applyEdit(r, "x", 0)
				e.fc.nextTimerOfDur(t, residentMaxWait).fire()
				e.a.awaitCalls(t, "store", n)
				evictRoom(t, e.s, r)
			},
			want: []string{"load", "store", "compact"},
		},
		{
			name: "flush before eviction",
			run: func(t *testing.T, e env, r *room, _ int) {
				applyEdit(r, "x", 0)
				evictRoom(t, e.s, r)
			},
			want: []string{"load", "store", "compact"},
		},
		{
			name: "CloseRoom",
			run: func(t *testing.T, e env, r *room, _ int) {
				applyEdit(r, "x", 0)
				require.NoError(t, e.s.CloseRoom("r", true))
			},
			want: []string{"load", "store", "compact"},
		},
		{
			name: "retained batch retry",
			run: func(t *testing.T, e env, r *room, _ int) {
				e.a.failNextStore()
				applyEdit(r, "x", 0)
				e.fc.nextTimerOfDur(t, residentWindow).fire()
				e.fc.nextTimerOfDur(t, residentRetry).fire()
				awaitClosed(t, r.persistDone, "the eviction that follows the retry")
			},
			want: []string{"load", "store", "retained", "store", "stored", "compact"},
		},
		{
			name:      "strict path",
			configure: strict,
			run: func(t *testing.T, e env, r *room, n int) {
				applyEdit(r, "x", 0)
				e.a.awaitCalls(t, "store", n)
				evictRoom(t, e.s, r)
			},
			want: []string{"load", "store", "compact"},
		},
		{
			name:      "strict path retry",
			configure: strict,
			run: func(t *testing.T, e env, r *room, _ int) {
				e.a.failNextStore()
				applyEdit(r, "x", 0)
				e.fc.nextTimerOfDur(t, residentRetry).fire()
				awaitClosed(t, r.persistDone, "the eviction that follows the retry")
			},
			want: []string{"load", "store", "retained", "store", "stored", "compact"},
		},
		{
			name: "updates stored one by one after a failed merge",
			configure: func(s *Server) {
				s.mergeFn = func(...[]byte) ([]byte, error) { return nil, errors.New("merge failed") }
			},
			run: func(t *testing.T, e env, r *room, _ int) {
				applyEdit(r, "x", 0)
				applyEdit(r, "y", 0)
				evictRoom(t, e.s, r)
			},
			want: []string{"load", "store", "store", "compact"},
		},
		{
			name:      "compaction every N flushes",
			configure: func(s *Server) { s.CompactEvery = 1 },
			run: func(t *testing.T, e env, r *room, _ int) {
				applyEdit(r, "x", 0)
				evictRoom(t, e.s, r)
			},
			want: []string{"load", "store", "compact", "compact"},
		},
		{
			name: "commit after the worker retired",
			run: func(t *testing.T, e env, r *room, _ int) {
				evictRoom(t, e.s, r)
				applyEdit(r, "x", 0)
			},
			want: []string{"load", "compact", "store"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, a, fc := newResidentServer(t, tc.configure)
			var want []string
			for n, instance := range []string{"A", "B"} {
				r := openRoom(t, s)
				tc.run(t, env{s, a, fc}, r, n+1)
				for _, op := range tc.want {
					want = append(want, op+" "+instance)
				}
			}
			assert.Equal(t, want, a.sequence())
		})
	}
}

// Shutdown's final flush and its retry name the instance resident then.
func TestUnit_ResidentAdapter_ShutdownFlushNamesItsInstance(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window time.Duration
	}{{"coalesced", residentWindow}, {"strict", -1}} {
		t.Run(tc.name, func(t *testing.T) {
			s, a, fc := newResidentServer(t, func(s *Server) { s.PersistCoalesceWindow = tc.window })
			evictRoom(t, s, openRoom(t, s))
			r := openRoom(t, s)

			// The first store is held until Shutdown cancels its context, so it
			// fails; the first final store fails as well and is retried.
			stores := 0
			ctxErrs := make(chan error, 3)
			a.setOn(func(ctx context.Context, op string, _ *crdt.Doc) error {
				if op != "store" {
					return nil
				}
				stores++
				if stores == 1 {
					select {
					case <-ctx.Done():
					case <-time.After(5 * time.Second):
					}
				}
				ctxErrs <- ctx.Err()
				if stores == 2 {
					return errResidentStore
				}
				return ctx.Err()
			})
			applyEdit(r, "x", 0)
			if tc.window > 0 {
				fc.nextTimerOfDur(t, residentWindow).fire()
			}
			a.awaitCalls(t, "store", 1)

			done := make(chan error, 1)
			go func() { done <- s.Shutdown(context.Background()) }()
			// The first retry timer is the retained batch's, which the exit
			// stops; the second is the final flush's.
			fc.nextTimerOfDur(t, residentRetry)
			a.awaitCalls(t, "store", 2)
			fc.nextTimerOfDur(t, residentRetry).fire()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("Shutdown did not return")
			}

			assert.Equal(t, []string{
				"load A", "compact A",
				"load B", "store B", "retained B", "store B", "store B", "stored B", "compact B",
			}, a.sequence())
			require.ErrorIs(t, <-ctxErrs, context.Canceled, "a normal flush gets the worker's context")
			require.NoError(t, <-ctxErrs, "a final flush gets a live context")
			require.NoError(t, <-ctxErrs, "a retried final flush gets a live context")
		})
	}
}

// An evicted instance whose worker is still in its final store when the next
// instance of the name has loaded names its own document, then and in the
// compaction that follows, while the new instance names its own.
func TestUnit_ResidentAdapter_OldInstanceStillFlushingNamesItsOwnDocument(t *testing.T) {
	s, a, _ := newResidentServer(t, func(s *Server) { s.CompactEvery = 1 })
	old := openRoom(t, s)
	applyEdit(old, "a", 0)

	// The eviction's flush stores "a" and compacts. An edit committed during
	// that compaction has missed the flush, so the worker's exit stores it,
	// after the room has left the map.
	compacting, endCompact := a.holdNext(t, "compact")
	evicted := make(chan bool, 1)
	go func() { evicted <- s.evictIdleRoom("r", old, time.Time{}) }()
	awaitClosed(t, compacting, "the flush's compaction")
	applyEdit(old, "b", 1)
	storing, endStore := a.holdNext(t, "store")
	endCompact()
	awaitClosed(t, storing, "the old worker's final store")

	next := openRoom(t, s)
	require.NotSame(t, old.doc, next.doc)
	assert.Equal(t, "a", next.doc.GetText("t").ToString(), "the new instance loaded before the held store landed")
	applyEdit(next, "c", 0)
	flushRoom(t, next)

	endStore()
	select {
	case ok := <-evicted:
		require.True(t, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("the old room's eviction did not finish")
	}

	assert.Equal(t, []string{
		"load A", "store A", "compact A",
		"store A", // held until the new instance has loaded and stored
		"load B", "store B", "compact B",
		"compact A",
	}, a.sequence())
}

// A commit to a retained document of an evicted instance is stored under that
// document while the next instance of the name is resident.
func TestUnit_ResidentAdapter_LateCommitNamesTheRetiredInstance(t *testing.T) {
	s, a, _ := newResidentServer(t, nil)
	old := openRoom(t, s)
	evictRoom(t, s, old)
	next := openRoom(t, s)

	storing, endStore := a.holdNext(t, "store")
	committed := make(chan struct{})
	go func() {
		defer close(committed)
		applyEdit(old, "late", 0)
	}()
	awaitClosed(t, storing, "the late commit's store")
	applyEdit(next, "new", 0)
	flushRoom(t, next)
	endStore()
	awaitClosed(t, committed, "the late commit")

	assert.Equal(t, []string{
		"load A", "compact A", "load B", "store A", "store B",
	}, a.sequence())
}

// LoadResident's update seeds the document it was given, which is empty until
// then, and its error fails the load.
func TestUnit_ResidentAdapter_Load(t *testing.T) {
	s, a, _ := newResidentServer(t, nil)
	src := crdt.New()
	txt := src.GetText("t")
	src.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "kept", nil) })
	a.rows = [][]byte{crdt.EncodeStateAsUpdateV1(src, nil)}

	a.setOn(func(context.Context, string, *crdt.Doc) error { return errResidentStore })
	_, _, err := s.getOrCreateRoom(context.Background(), "r")
	require.ErrorIs(t, err, errResidentStore)

	var before uint64 = 1
	a.setOn(func(_ context.Context, op string, doc *crdt.Doc) error {
		if op == "load" {
			before = doc.CommitSeq()
		}
		return nil
	})
	r := openRoom(t, s)
	assert.Zero(t, before, "the document is empty when LoadResident gets it")
	assert.Equal(t, "kept", r.doc.GetText("t").ToString())
	assert.Equal(t, []string{"load ?", "load A"}, a.sequence(), "the failed load's document is another")
}

// Nothing stores what LoadResident writes to the document, so under StoredAck,
// where a SyncStatus 1 could rest on it, such a load fails.
func TestUnit_ResidentAdapter_LoadThatWritesFailsUnderStoredAck(t *testing.T) {
	s, a, _ := newResidentServer(t, func(s *Server) {
		s.HocuspocusFraming = true
		s.StoredAck = true
	})
	a.setOn(func(_ context.Context, op string, doc *crdt.Doc) error {
		if op == "load" {
			m := doc.GetMap("m")
			doc.Transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
		}
		return nil
	})
	_, _, err := s.getOrCreateRoom(context.Background(), "r")
	require.ErrorContains(t, err, "LoadResident")
	assert.Nil(t, residentRoom(s, "r"))
}

// An ErrStorePermanent from either resident write closes the instance, which
// makes no further call.
func TestUnit_ResidentAdapter_PermanentErrorClosesTheRoom(t *testing.T) {
	for op, want := range map[string][]string{
		"store":   {"load A", "store A"},
		"compact": {"load A", "store A", "compact A"},
	} {
		t.Run(op, func(t *testing.T) {
			s, a, _ := newResidentServer(t, func(s *Server) { s.CompactEvery = 1 })
			a.setOn(func(_ context.Context, got string, _ *crdt.Doc) error {
				if got == op {
					return fmt.Errorf("document deleted: %w", ErrStorePermanent)
				}
				return nil
			})
			r := openRoom(t, s)
			applyEdit(r, "x", 0)
			flushRoom(t, r)
			awaitClosed(t, r.persistDone, "the room's worker to exit")
			assert.Nil(t, residentRoom(s, "r"))
			assert.Equal(t, want, a.sequence())
		})
	}
}

// LoadResident gets the context OnLoadDocument gets, the loading caller's.
func TestUnit_ResidentAdapter_LoadGetsTheCallersContext(t *testing.T) {
	s, a, _ := newResidentServer(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.setOn(func(ctx context.Context, _ string, _ *crdt.Doc) error { return ctx.Err() })
	_, _, err := s.getOrCreateRoom(ctx, "r")
	require.ErrorIs(t, err, context.Canceled)
}

// A panic in LoadResident fails the load with an error that names it.
func TestUnit_ResidentAdapter_LoadPanicNamesTheMethod(t *testing.T) {
	s, a, _ := newResidentServer(t, nil)
	a.setOn(func(context.Context, string, *crdt.Doc) error { panic("boom") })
	_, _, err := s.getOrCreateRoom(context.Background(), "r")
	require.ErrorContains(t, err, "LoadResident panic")
	a.setOn(nil)
}

// A permanent error storing a late commit ends the retired instance's stores: a
// later commit to its document makes no call. A transient one does not, and the
// next instance of the name is left alone.
func TestUnit_ResidentAdapter_LateCommitPermanentError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want []string
	}{
		{"permanent", fmt.Errorf("document deleted: %w", ErrStorePermanent), []string{"store A"}},
		{"transient", errResidentStore, []string{"store A", "store A"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, a, _ := newResidentServer(t, nil)
			old := openRoom(t, s)
			evictRoom(t, s, old)
			next := openRoom(t, s)
			a.setOn(func(_ context.Context, op string, doc *crdt.Doc) error {
				if op == "store" && doc == old.doc {
					return tc.err
				}
				return nil
			})
			applyEdit(old, "x", 0)
			applyEdit(old, "y", 0)
			applyEdit(next, "z", 0)
			flushRoom(t, next)

			want := append([]string{"load A", "compact A", "load B"}, tc.want...)
			assert.Equal(t, append(want, "store B"), a.sequence())
			assert.Same(t, next, residentRoom(s, "r"))
		})
	}
}
