package websocket

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

// The reap Apply and relay Inject hand to a goroutine evicts the room the last
// peer left while they were inside it, and Shutdown joins it.
func TestEagerEvict_LastPeerLeavesMidInject_AsyncReap(t *testing.T) {
	s := NewServer()
	left := make(chan struct{}, 1)
	s.OnLastPeer = func(context.Context, string) { left <- struct{}{} }
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)

	conn := dialRoomInternal(t, ts, "r")
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 5*time.Second, 5*time.Millisecond)
	rm, _, err := s.getOrCreateRoom(context.Background(), "r") // as Inject holds it
	require.NoError(t, err)
	_ = conn.Close()
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Fatal("the peer never left")
	}
	require.Equal(t, 1, roomCount(s))

	s.releaseInflightAsync("r", rm)
	require.Eventually(t, func() bool { return roomCount(s) == 0 }, 5*time.Second, 5*time.Millisecond,
		"the last caller out left an empty eager-mode room resident")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, s.Shutdown(ctx))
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
