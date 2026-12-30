package websocket

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/cluster"
	"github.com/reearth/ygo/crdt"
)

func seedRoom(t *testing.T, s *Server, room, text string) {
	t.Helper()
	require.NoError(t, s.Apply(context.Background(), room, func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		txt := doc.GetText("t")
		transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, text, nil) })
	}))
}

// In eager-evict mode a room an Apply seeded stays resident without peers, so
// a request that fails its upgrade must not evict it with its content.
func TestEagerEvict_FailedUpgradeKeepsApplySeededRoom(t *testing.T) {
	s := NewServer()
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	seedRoom(t, s, "r", "seeded")

	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	resp, err := http.Get(ts.URL + "/r") // no Upgrade headers
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)

	doc := s.GetDoc("r")
	require.NotNil(t, doc, "a failed upgrade evicted the Apply-seeded room")
	assert.Equal(t, "seeded", doc.GetText("t").ToString())
}

// A last peer that leaves while an Apply is inside the room keeps the room for
// the Apply, and the Apply evicts it on its way out.
func TestEagerEvict_LastPeerLeavesMidApply_ApplyEvicts(t *testing.T) {
	s := NewServer()
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	left := make(chan struct{}, 1)
	s.OnLastPeer = func(context.Context, string) { left <- struct{}{} }
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)

	conn := dialRoomInternal(t, ts, "r")
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 5*time.Second, 5*time.Millisecond)

	applied := make(chan error, 1)
	inside, finish := make(chan struct{}), make(chan struct{})
	go func() {
		applied <- s.Apply(context.Background(), "r", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
			close(inside)
			<-finish
			txt := doc.GetText("t")
			transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "late", nil) })
		})
	}()
	<-inside
	_ = conn.Close()
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Fatal("the peer never left")
	}
	require.NotNil(t, s.GetDoc("r"), "the room was evicted under the Apply")

	close(finish)
	require.NoError(t, <-applied)
	require.Eventually(t, func() bool { return roomCount(s) == 0 }, 5*time.Second, 5*time.Millisecond,
		"the Apply left an empty eager-mode room resident")
}

// The same hand-off for a join that never registers: the failed join reaps the
// room the last peer left while the join held it.
func TestEagerEvict_LastPeerLeavesMidJoin_FailedJoinEvicts(t *testing.T) {
	s := NewServer()
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	left := make(chan struct{}, 1)
	s.OnLastPeer = func(context.Context, string) { left <- struct{}{} }
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)

	conn := dialRoomInternal(t, ts, "r")
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 5*time.Second, 5*time.Millisecond)
	rm, _, err := s.getOrCreateRoomFor(context.Background(), "r", true)
	require.NoError(t, err)
	_ = conn.Close()
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Fatal("the peer never left")
	}
	require.Eventually(t, func() bool { // OnLastPeer runs before the reap that the join refuses
		rm.mu.Lock()
		defer rm.mu.Unlock()
		return rm.evictPending
	}, 5*time.Second, time.Millisecond)
	require.Equal(t, 1, roomCount(s), "the room was evicted under the join")
	require.True(t, s.releaseJoin(rm), "the last caller out must reap the room")
}

// A join in progress must not refuse a force close, which closes its peer if
// it registers in time.
func TestCloseRoom_Force_JoinInFlightDoesNotRefuse(t *testing.T) {
	s := NewServer()
	rm, _, err := s.getOrCreateRoomFor(context.Background(), "r", true)
	require.NoError(t, err)
	t.Cleanup(func() { s.releaseJoin(rm) })

	require.NoError(t, s.CloseRoom("r", true))
	assert.Equal(t, 0, roomCount(s))
}

func peerCount(s *Server, room string) int {
	s.rmu.RLock()
	rm := s.rooms[room]
	s.rmu.RUnlock()
	if rm == nil {
		return 0
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	return len(rm.peers)
}

// A relay Inject the last peer leaves during evicts the room on its way out,
// on a goroutine Shutdown joins.
func TestEagerEvict_LastPeerLeavesMidInject_ShutdownJoinsReap(t *testing.T) {
	s := NewServer()
	left := make(chan struct{}, 1)
	s.OnLastPeer = func(context.Context, string) { left <- struct{}{} }
	unloading, unload := make(chan struct{}), make(chan struct{})
	s.OnUnloadDocument = func(context.Context, string) {
		close(unloading)
		<-unload
	}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)

	conn := dialRoomInternal(t, ts, "r")
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 5*time.Second, 5*time.Millisecond)
	s.rmu.RLock()
	rm := s.rooms["r"]
	s.rmu.RUnlock()
	inside, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unsub := rm.doc.OnUpdate(func([]byte, any) { once.Do(func() { close(inside); <-release }) })
	defer unsub()

	remote := crdt.New(crdt.WithClientID(7))
	txt := remote.GetText("t")
	remote.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "x", nil) })
	injected := make(chan error, 1)
	go func() {
		injected <- s.Inject(context.Background(), cluster.Inbound{Room: "r", Kind: cluster.KindSync, Data: crdt.EncodeStateAsUpdateV1(remote, nil)})
	}()
	<-inside
	_ = conn.Close()
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Fatal("the peer never left")
	}
	require.Equal(t, 1, roomCount(s), "the room was evicted under the Inject")

	close(release)
	require.NoError(t, <-injected)
	select {
	case <-unloading:
	case <-time.After(5 * time.Second):
		t.Fatal("the Inject left an empty eager-mode room resident")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, s.Shutdown(ctx), context.DeadlineExceeded, "Shutdown returned while the reap's hook ran")
	close(unload)
}

// Once Shutdown has begun, a caller's exit starts no reap.
func TestEagerEvict_NoAsyncReapAfterShutdown(t *testing.T) {
	s := NewServer()
	rm, _, err := s.getOrCreateRoom(context.Background(), "r")
	require.NoError(t, err)
	rm.mu.Lock()
	rm.evictPending = true
	rm.mu.Unlock()
	require.NoError(t, s.Shutdown(context.Background()))

	s.releaseInflightAsync("r", rm)
	assert.Equal(t, int64(0), s.serving.n.Load(), "a reap started after Shutdown")
	assert.Equal(t, 1, roomCount(s))
}

// hookStore calls onStore, when set, at each StoreUpdate.
type hookStore struct {
	mu      sync.Mutex
	onStore func()
}

func (h *hookStore) LoadDoc(string) ([]byte, error) { return nil, nil }

func (h *hookStore) StoreUpdate(string, []byte) error {
	h.mu.Lock()
	f := h.onStore
	h.mu.Unlock()
	if f != nil {
		f()
	}
	return nil
}

func (h *hookStore) set(f func()) {
	h.mu.Lock()
	h.onStore = f
	h.mu.Unlock()
}

// A caller that commits during an eviction's flush and leaves before its
// re-check has its edit stored before the room leaves the server, so a reload
// in between cannot miss it.
func TestEagerEvict_EditDuringEvictFlushIsStoredBeforeEviction(t *testing.T) {
	store := &hookStore{}
	s := NewServerWithPersistence(store)
	s.PersistCoalesceWindow = time.Hour
	s.PersistCoalesceMaxWait = time.Hour
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	write := func(text string) {
		rm, _, err := s.getOrCreateRoom(context.Background(), "r")
		require.NoError(t, err)
		txt := rm.doc.GetText("t")
		rm.doc.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, text, nil) })
		s.releaseInflight(rm)
	}
	write("a")
	s.rmu.RLock()
	rm := s.rooms["r"]
	s.rmu.RUnlock()

	storing, release := make(chan struct{}), make(chan struct{})
	store.set(func() {
		store.set(nil)
		close(storing)
		<-release
	})
	evicted := make(chan bool, 1)
	go func() { evicted <- s.evictIdleRoom("r", rm, time.Time{}) }()
	<-storing // the flush of "a" is in the adapter

	write("b")
	residentAtStore := make(chan int, 1)
	store.set(func() {
		store.set(nil)
		residentAtStore <- roomCount(s)
	})
	close(release)

	select {
	case n := <-residentAtStore:
		assert.Equal(t, 1, n, "the room left the server before the edit made during its flush was stored")
	case <-time.After(5 * time.Second):
		t.Fatal("the edit made during the flush was never stored")
	}
	require.True(t, <-evicted)
}

// An eviction attempt on a room a caller holds returns without flushing it.
func TestEvictIdleRoom_HeldRoomIsNotFlushed(t *testing.T) {
	store := &hookStore{}
	s := NewServerWithPersistence(store)
	s.PersistCoalesceWindow = time.Hour
	s.PersistCoalesceMaxWait = time.Hour
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	rm, _, err := s.getOrCreateRoom(context.Background(), "r")
	require.NoError(t, err)
	txt := rm.doc.GetText("t")
	rm.doc.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "pending", nil) })
	var stored atomic.Bool
	store.set(func() { stored.Store(true) })

	assert.False(t, s.evictIdleRoom("r", rm, time.Time{}))
	assert.False(t, stored.Load(), "an eviction flushed a room a caller holds")
	s.releaseInflight(rm)
}

// CloseRoomWithin with no caller inside reports that before any peer check.
func TestCloseRoomWithin_NotInApplyBeforePeerCheck(t *testing.T) {
	s := NewServer()
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	dialRoomInternal(t, ts, "r")
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 5*time.Second, 5*time.Millisecond)
	s.rmu.RLock()
	doc := s.rooms["r"].doc
	s.rmu.RUnlock()

	assert.ErrorIs(t, s.CloseRoomWithin("r", doc, false), ErrNotInApply)
}

// newHookServer returns a server whose batches wait for a flush, on hookStore.
func newHookServer(t *testing.T) (*Server, *hookStore) {
	t.Helper()
	store := &hookStore{}
	s := NewServerWithPersistence(store)
	s.PersistCoalesceWindow = time.Hour
	s.PersistCoalesceMaxWait = time.Hour
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	return s, store
}

// writeAndLeave commits text to room as a caller that then leaves, as Apply.
func writeAndLeave(t *testing.T, s *Server, room, text string) {
	t.Helper()
	rm, _, err := s.getOrCreateRoom(context.Background(), room)
	require.NoError(t, err)
	txt := rm.doc.GetText("t")
	rm.doc.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, text, nil) })
	s.releaseInflight(rm)
}

// blockNextStore holds the next StoreUpdate until release, which the test's
// cleanup also calls; storing closes when it starts.
func blockNextStore(t *testing.T, store *hookStore) (storing <-chan struct{}, release func()) {
	t.Helper()
	started, held := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(held) }) }
	t.Cleanup(release)
	store.set(func() {
		store.set(nil)
		close(started)
		<-held
	})
	return started, release
}

// awaitStore fails the test if the store blocked by blockNextStore is not
// reached.
func awaitStore(t *testing.T, storing <-chan struct{}) {
	t.Helper()
	select {
	case <-storing:
	case <-time.After(5 * time.Second):
		t.Fatal("the flush never reached the store")
	}
}

// residentAtNextStore reports the room count when the next StoreUpdate starts.
func residentAtNextStore(s *Server, store *hookStore) chan int {
	ch := make(chan int, 1)
	store.set(func() {
		store.set(nil)
		ch <- roomCount(s)
	})
	return ch
}

func requireResidentAtStore(t *testing.T, ch chan int) {
	t.Helper()
	select {
	case n := <-ch:
		assert.Equal(t, 1, n, "the room left the server before the edit made during its flush was stored")
	case <-time.After(5 * time.Second):
		t.Fatal("the edit made during the flush was never stored")
	}
}

// CloseRoom stores an edit a caller committed during its flush before the
// room leaves the server.
func TestCloseRoom_EditDuringFlushIsStoredBeforeDelete(t *testing.T) {
	s, store := newHookServer(t)
	writeAndLeave(t, s, "r", "a")
	storing, release := blockNextStore(t, store)
	closed := make(chan error, 1)
	go func() { closed <- s.CloseRoom("r", false) }()
	awaitStore(t, storing)

	writeAndLeave(t, s, "r", "b")
	resident := residentAtNextStore(s, store)
	release()
	requireResidentAtStore(t, resident)
	require.NoError(t, <-closed)
}

// The last peer's leave does not delete a room a caller committed to during
// its flush before that edit is stored.
func TestEagerEvict_EditDuringLastPeerFlushIsStoredBeforeEviction(t *testing.T) {
	s, store := newHookServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	conn := dialRoomInternal(t, ts, "r")
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 5*time.Second, 5*time.Millisecond)
	writeAndLeave(t, s, "r", "a")

	storing, release := blockNextStore(t, store)
	_ = conn.Close()
	awaitStore(t, storing) // the last peer's flush of "a"

	writeAndLeave(t, s, "r", "b")
	resident := residentAtNextStore(s, store)
	release()
	requireResidentAtStore(t, resident)
	require.Eventually(t, func() bool { return roomCount(s) == 0 }, 5*time.Second, 5*time.Millisecond,
		"the room was never evicted")
}

// An eager eviction that runs out of flush passes hands the room on, so it is
// still evicted once the writes stop.
func TestEagerEvict_ExhaustedPassesHandTheRoomOn(t *testing.T) {
	s, store := newHookServer(t)
	writeAndLeave(t, s, "r", "a")
	s.rmu.RLock()
	rm := s.rooms["r"]
	s.rmu.RUnlock()

	var writes atomic.Int32
	store.set(func() { // each flush sees a new edit, for the first passes
		if writes.Add(1) <= maxEvictFlushes {
			writeAndLeave(t, s, "r", "x")
			return
		}
		store.set(nil)
	})
	require.False(t, s.evictIdleRoom("r", rm, time.Time{}), "the eviction finished despite an edit in every pass")
	require.Eventually(t, func() bool { return roomCount(s) == 0 }, 5*time.Second, 5*time.Millisecond,
		"the room an exhausted eviction gave up on was never evicted")
}

// A last peer's leave that hands its eviction on still fires OnLastPeer
// before OnUnloadDocument.
func TestEagerEvict_HandedOnEvictionFiresLastPeerFirst(t *testing.T) {
	s, store := newHookServer(t)
	var mu sync.Mutex
	var order []string
	var evictedEarly atomic.Bool
	s.OnLastPeer = func(context.Context, string) {
		s.rmu.RLock()
		rm := s.rooms["r"]
		s.rmu.RUnlock()
		evictedEarly.Store(rm == nil || evictedDuringHook(s, rm))
		mu.Lock()
		order = append(order, "last")
		mu.Unlock()
	}
	s.OnUnloadDocument = func(context.Context, string) {
		mu.Lock()
		order = append(order, "unload")
		mu.Unlock()
	}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	conn := dialRoomInternal(t, ts, "r")
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 5*time.Second, 5*time.Millisecond)
	writeAndLeave(t, s, "r", "a")

	storing, release := blockNextStore(t, store)
	_ = conn.Close()
	awaitStore(t, storing)
	writeAndLeave(t, s, "r", "b") // moves the epoch during the last peer's flush
	release()

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(order) == 2
	}, 5*time.Second, 5*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	assert.False(t, evictedEarly.Load(), "the room was evicted while OnLastPeer was running")
	assert.Equal(t, []string{"last", "unload"}, order)
}

// reapSettledResident waits until no reap owns rm, then reports whether rm is
// still the resident room; settled is false if a reap still owned it at the
// deadline.
func reapSettledResident(s *Server, rm *room) (resident, settled bool) {
	settled = waitFor(func() bool {
		rm.mu.Lock()
		defer rm.mu.Unlock()
		return !rm.reaping
	})
	s.rmu.RLock()
	defer s.rmu.RUnlock()
	return s.rooms["r"] == rm, settled
}

// evictedDuringHook reports whether rm was evicted, or a reap still owned it,
// at this point inside an OnLastPeer.
func evictedDuringHook(s *Server, rm *room) bool {
	resident, settled := reapSettledResident(s, rm)
	return rm == nil || !resident || !settled
}

// Peers that reconnect during each of a force close's flushes do not make it
// refuse: they are closed with the room.
func TestCloseRoom_Force_ReconnectingPeersDoNotRefuse(t *testing.T) {
	s, store := newHookServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	writeAndLeave(t, s, "r", "a")
	s.rmu.RLock()
	rm := s.rooms["r"]
	s.rmu.RUnlock()

	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/r"
	var (
		mu     sync.Mutex
		conns  []*gws.Conn
		errs   []error
		joined int
	)
	fail := func(err error) {
		mu.Lock()
		errs = append(errs, err)
		mu.Unlock()
	}
	store.set(func() { // a client joins and edits during this flush
		mu.Lock()
		n := len(conns)
		mu.Unlock()
		s.rmu.RLock()
		resident := s.rooms["r"] == rm
		s.rmu.RUnlock()
		if n >= maxEvictFlushes || !resident { // not the old worker's exit flush
			return
		}
		c, _, err := gws.DefaultDialer.Dial(url, nil)
		if err != nil {
			fail(err)
			return
		}
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		if !waitFor(func() bool { return peerCount(s, "r") >= 1 }) {
			fail(errors.New("the reconnecting peer never registered"))
			return
		}
		d := crdt.New(crdt.WithClientID(crdt.ClientID(1000 + n)))
		txt := d.GetText("t")
		d.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "p", nil) })
		if err := c.WriteMessage(gws.BinaryMessage, encodeBroadcastWire(crdt.EncodeStateAsUpdateV1(d, nil))); err != nil {
			fail(err)
			return
		}
		if !waitFor(func() bool { return len(rm.doc.GetText("t").ToString()) >= n+2 }) {
			fail(errors.New("the reconnecting peer's edit was never applied"))
			return
		}
		mu.Lock()
		joined++
		mu.Unlock()
	})
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close()
		}
	})
	require.NoError(t, s.CloseRoom("r", true), "a force close was refused by peer joins alone")
	store.set(nil)

	mu.Lock()
	defer mu.Unlock()
	require.Empty(t, errs)
	require.GreaterOrEqual(t, joined, 1, "no peer reconnected during the close")
	s.rmu.RLock()
	assert.NotSame(t, rm, s.rooms["r"], "the force close left the room resident")
	s.rmu.RUnlock()
	for _, c := range conns {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				var ne net.Error
				assert.False(t, errors.As(err, &ne) && ne.Timeout(), "a reconnected peer was not disconnected")
				break
			}
		}
	}
}

// waitFor polls cond for up to five seconds.
func waitFor(cond func() bool) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if cond() {
			return true
		}
	}
	return false
}

// A caller that leaves while the last peer's OnLastPeer runs does not evict
// the room until OnLastPeer has returned.
func TestEagerEvict_CallerLeavingDuringOnLastPeerWaitsForIt(t *testing.T) {
	testEvictionWaitsForOnLastPeer(t, false)
}

// Nor does an eviction a failed join starts during OnLastPeer, with no caller
// left inside.
func TestEagerEvict_FailedJoinDuringOnLastPeerWaitsForIt(t *testing.T) {
	testEvictionWaitsForOnLastPeer(t, true)
}

func testEvictionWaitsForOnLastPeer(t *testing.T, failedJoin bool) {
	s, _ := newHookServer(t)
	unloaded := make(chan struct{})
	s.OnUnloadDocument = func(context.Context, string) { close(unloaded) }
	var held atomic.Pointer[room]
	early := make(chan bool, 1)
	s.OnLastPeer = func(context.Context, string) {
		rm := held.Load()
		s.releaseInflightAsync("r", rm)
		if failedJoin {
			s.evictIdleRoom("r", rm, time.Time{}) // as a failed creator join cleans up
		}
		early <- evictedDuringHook(s, rm)
	}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	conn := dialRoomInternal(t, ts, "r")
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 5*time.Second, 5*time.Millisecond)
	rm, _, err := s.getOrCreateRoom(context.Background(), "r") // an Apply, held inside
	require.NoError(t, err)
	held.Store(rm)
	_ = conn.Close()
	select {
	case e := <-early:
		assert.False(t, e, "the room was evicted while OnLastPeer was running")
	case <-time.After(5 * time.Second):
		t.Fatal("OnLastPeer never ran")
	}
	select {
	case <-unloaded:
	case <-time.After(5 * time.Second):
		t.Fatal("the room was never evicted")
	}
}

// Callers that leave while a reap is flushing do not start more reaps.
func TestEagerEvict_OneReapPerRoom(t *testing.T) {
	s, store := newHookServer(t)
	writeAndLeave(t, s, "r", "a")
	s.rmu.RLock()
	rm := s.rooms["r"]
	s.rmu.RUnlock()

	storing, release := blockNextStore(t, store)
	s.deferEagerReap("r", rm)
	awaitStore(t, storing)
	base := s.serving.n.Load()
	for range 20 {
		_, _, err := s.getOrCreateRoom(context.Background(), "r")
		require.NoError(t, err)
		rm.mu.Lock()
		rm.evictPending = true
		rm.mu.Unlock()
		s.releaseInflightAsync("r", rm)
	}
	assert.Equal(t, base, s.serving.n.Load(), "callers leaving during a reap started more reaps")
	release()
	require.Eventually(t, func() bool { return roomCount(s) == 0 }, 5*time.Second, 5*time.Millisecond,
		"the room was never evicted")
}

// A peer that joins during CloseRoom's flush, edits and leaves before the
// re-check has its edit stored before the room leaves the server.
func TestCloseRoom_PeerThatEditsAndLeavesDuringFlushIsStored(t *testing.T) {
	s, store := newHookServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	writeAndLeave(t, s, "r", "a")
	s.rmu.RLock()
	rm := s.rooms["r"]
	s.rmu.RUnlock()

	storing, release := blockNextStore(t, store)
	closed := make(chan error, 1)
	go func() { closed <- s.CloseRoom("r", false) }()
	awaitStore(t, storing)

	conn := dialRoomInternal(t, ts, "r")
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 5*time.Second, 5*time.Millisecond)
	d := crdt.New(crdt.WithClientID(4242))
	txt := d.GetText("t")
	d.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "p", nil) })
	require.NoError(t, conn.WriteMessage(gws.BinaryMessage, encodeBroadcastWire(crdt.EncodeStateAsUpdateV1(d, nil))))
	require.Eventually(t, func() bool { return len(rm.doc.GetText("t").ToString()) == 2 }, 5*time.Second, 5*time.Millisecond)
	_ = conn.Close()
	require.Eventually(t, func() bool { return peerCount(s, "r") == 0 }, 5*time.Second, 5*time.Millisecond)

	resident := residentAtNextStore(s, store)
	release()
	requireResidentAtStore(t, resident)
	require.NoError(t, <-closed)
}

// An eager eviction that finds a caller inside an empty room leaves the
// eviction to that caller's exit.
func TestEagerEvict_PassFindingACallerHandsTheRoomToIt(t *testing.T) {
	s, _ := newHookServer(t)
	rm, _, err := s.getOrCreateRoom(context.Background(), "r") // an Apply, held inside
	require.NoError(t, err)
	require.False(t, s.evictIdleRoom("r", rm, time.Time{}), "evicted a room a caller is inside")
	require.Equal(t, 1, roomCount(s))

	s.releaseInflightAsync("r", rm)
	require.Eventually(t, func() bool { return roomCount(s) == 0 }, 5*time.Second, 5*time.Millisecond,
		"the caller's exit did not evict the room")
}

// A last peer's leave does not evict the room while an earlier leave's
// OnLastPeer is still running.
func TestEagerEvict_SecondLastPeerWaitsForEarlierOnLastPeer(t *testing.T) {
	s, _ := newHookServer(t)
	var unloaded atomic.Bool
	s.OnUnloadDocument = func(context.Context, string) { unloaded.Store(true) }
	var calls atomic.Int32
	firstIn, firstOut := make(chan struct{}), make(chan struct{})
	secondEvicted := make(chan bool, 1)
	var held atomic.Pointer[room]
	s.OnLastPeer = func(context.Context, string) {
		if calls.Add(1) == 1 {
			close(firstIn)
			<-firstOut
			return
		}
		secondEvicted <- evictedDuringHook(s, held.Load()) || unloaded.Load()
	}
	t.Cleanup(func() {
		select {
		case <-firstOut:
		default:
			close(firstOut)
		}
	})
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)

	a := dialRoomInternal(t, ts, "r")
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 5*time.Second, 5*time.Millisecond)
	rm, _, err := s.getOrCreateRoom(context.Background(), "r") // keeps the room through A's leave
	require.NoError(t, err)
	held.Store(rm)
	_ = a.Close()
	select {
	case <-firstIn:
	case <-time.After(5 * time.Second):
		t.Fatal("A's OnLastPeer never ran")
	}

	b := dialRoomInternal(t, ts, "r")
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 5*time.Second, 5*time.Millisecond)
	s.releaseInflightAsync("r", rm)
	_ = b.Close()
	select {
	case e := <-secondEvicted:
		assert.False(t, e, "B's leave evicted the room while A's OnLastPeer was running")
	case <-time.After(5 * time.Second):
		t.Fatal("B's OnLastPeer never ran")
	}
	// Only A's connection is left serving once B's teardown, and any reap it
	// started, has finished.
	require.True(t, waitFor(func() bool { return s.serving.n.Load() == 1 }),
		"B's teardown or its reap never finished")
	s.rmu.RLock()
	resident := s.rooms["r"] == rm
	s.rmu.RUnlock()
	assert.True(t, resident, "the room was evicted after B's teardown while A's OnLastPeer was running")
	assert.False(t, unloaded.Load())

	close(firstOut)
	require.Eventually(t, func() bool { return roomCount(s) == 0 && unloaded.Load() }, 5*time.Second, 5*time.Millisecond,
		"the room was never evicted after both hooks returned")
}

// A rejected join leaves cleanup to a reap already flushing the room rather
// than waiting on that flush itself.
func TestEagerEvict_RejectedJoinDoesNotWaitOnAReap(t *testing.T) {
	s, store := newHookServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	writeAndLeave(t, s, "r", "a")
	s.rmu.RLock()
	rm := s.rooms["r"]
	s.rmu.RUnlock()

	storing, release := blockNextStore(t, store)
	s.deferEagerReap("r", rm)
	awaitStore(t, storing)
	rm.mu.Lock()
	rm.evictPending = true // as a request made during the reap leaves it
	rm.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.Get(ts.URL + "/r") // not an upgrade, so the join fails
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a rejected join waited on the reap's flush")
	}
	release()
	require.Eventually(t, func() bool { return roomCount(s) == 0 }, 5*time.Second, 5*time.Millisecond,
		"the room was never evicted")
}
