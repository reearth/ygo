package websocket

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// panickingAckClock is a fakeAckClock whose now panics once, the first time it
// is read after arm.
type panickingAckClock struct {
	*fakeAckClock
	armed atomic.Bool
}

func (c *panickingAckClock) arm() { c.armed.Store(true) }

func (c *panickingAckClock) now() time.Time {
	if c.armed.CompareAndSwap(true, false) {
		panic("ack clock exploded")
	}
	return c.fakeAckClock.now()
}

// requirePeerUnlocked fails unless p's answer and write locks are free.
func requirePeerUnlocked(t *testing.T, p *peer) {
	t.Helper()
	require.True(t, p.ackMu.TryLock(), "the peer's answer lock is still held after a panic under it")
	p.ackMu.Unlock()
	require.True(t, p.wmu.TryLock(), "the peer's write lock is still held after a panic under it")
	p.wmu.Unlock()
}

// A panic while the persistence worker releases a peer's answers ends the
// room, and leaves that peer's locks free: the peer receives 4205, leaves, and
// the room leaves the server.
func TestUnit_StoredAck_ReleasePanicEndsRoomAndFreesPeer(t *testing.T) {
	clock := &panickingAckClock{fakeAckClock: newFakeAckClock()}
	s, url := internalAckServer(t, &recordAdapter{}, func(s *Server) {
		s.ackClock = clock
		s.PersistCoalesceWindow, s.PersistCoalesceMaxWait = 10*time.Second, 10*time.Second
	})
	conn := internalDial(t, url)
	internalSendUpdate(t, conn, soleUpdate(1))
	require.Eventually(t, func() bool { return s.PendingAcks() == 1 }, 2*time.Second, 5*time.Millisecond)
	r, p := onlyPeer(t, s)

	clock.arm() // the release after the flush below panics under the peer's answer lock
	ack := make(chan bool, 1)
	r.flushReq <- ack
	select {
	case <-ack:
	case <-time.After(2 * time.Second):
		t.Fatal("the flush waiting on the panicked worker was never answered")
	}

	assert.Equal(t, wsCodeResetConnection, readClose(conn, 2*time.Second), "the room's peer is closed with 4205")
	requirePeerUnlocked(t, p)
	require.Eventually(t, func() bool { return !resident(s, "r", r) }, 2*time.Second, 5*time.Millisecond,
		"the room whose worker panicked should leave the server")
}

// A panic at a peer's answer deadline, on its timer goroutine, closes that
// peer with 4205 and leaves its locks free; the room stays.
func TestUnit_StoredAck_DeadlinePanicClosesOnlyThePeer(t *testing.T) {
	clock := &panickingAckClock{fakeAckClock: newFakeAckClock()}
	s, url := internalAckServer(t, &recordAdapter{}, func(s *Server) {
		s.ackClock = clock
		s.MaxAckDelay = 30 * time.Second
	})
	conn := internalDial(t, url)
	require.Eventually(t, func() bool {
		s.rmu.RLock()
		defer s.rmu.RUnlock()
		r := s.rooms["r"]
		if r == nil {
			return false
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.peers) == 1
	}, 2*time.Second, 5*time.Millisecond)
	r, p := onlyPeer(t, s)
	p.ackMu.Lock()
	now := clock.now()
	p.acks = append(p.acks, ackEntry{flag: true, at: now})
	s.pendingAcks.Add(1)
	p.armAckTimerLocked(now)
	p.ackMu.Unlock()

	clock.arm()
	clock.advance(30 * time.Second) // runs the deadline, which panics
	assert.Equal(t, wsCodeResetConnection, readClose(conn, 2*time.Second))
	requirePeerUnlocked(t, p)
	assert.Equal(t, 0, s.PendingAcks(), "the closed peer's answers are dropped")
	assert.True(t, resident(s, "r", r), "a peer's deadline panic must not end the room")
}
