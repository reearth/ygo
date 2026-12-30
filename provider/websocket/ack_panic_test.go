package websocket

import (
	"context"
	"io"
	"log"
	"log/slog"
	"sync"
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

// requirePeerUnlocked fails unless p's answer and write locks come free; it
// waits, since the peer's teardown takes both.
func requirePeerUnlocked(t *testing.T, p *peer) {
	t.Helper()
	free := func(mu *sync.Mutex) func() bool {
		return func() bool {
			if !mu.TryLock() {
				return false
			}
			mu.Unlock()
			return true
		}
	}
	require.Eventually(t, free(&p.ackMu), 2*time.Second, time.Millisecond, "the peer's answer lock is still held after a panic under it")
	require.Eventually(t, free(&p.wmu), 2*time.Second, time.Millisecond, "the peer's write lock is still held after a panic under it")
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
	p.ackMu.Lock()   // the reader counts the answer before its own drain reads the clock
	p.ackMu.Unlock() //nolint:staticcheck // the empty section waits for that drain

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
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 2*time.Second, 5*time.Millisecond)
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

// A panic while the writer goroutine resumes a blocked queue of answers closes
// that peer with 4205; the room stays.
func TestUnit_StoredAck_ResumePanicClosesOnlyThePeer(t *testing.T) {
	clock := &panickingAckClock{fakeAckClock: newFakeAckClock()}
	s, url := internalAckServer(t, &recordAdapter{}, func(s *Server) {
		s.ackClock = clock
	})
	conn := internalDial(t, url)
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 2*time.Second, 5*time.Millisecond)
	r, p := onlyPeer(t, s)
	p.ackMu.Lock()
	p.acks = append(p.acks, ackEntry{flag: true, at: clock.now()})
	s.pendingAcks.Add(1)
	clock.arm()
	p.ackMu.Unlock()
	p.wmu.Lock()
	p.acksBlocked = true
	p.wmu.Unlock()

	p.sendSyncStatus(true) // the writer resumes the answers after this frame
	assert.Equal(t, wsCodeResetConnection, readClose(conn, 2*time.Second))
	requirePeerUnlocked(t, p)
	assert.Equal(t, 0, s.PendingAcks(), "the closed peer's answers are dropped")
	assert.True(t, resident(s, "r", r), "one peer's panic must not end the room")
}

// panickingLog panics on every record, as OnAckEvent does in the test below.
type panickingLog struct{ slog.Handler }

func (panickingLog) Handle(context.Context, slog.Record) error { panic("logger exploded") }

// An answer already sent when OnAckEvent and the logger both panic is not
// counted out of PendingAcks a second time.
func TestUnit_StoredAck_HookAndLoggerPanicCountsAnAnswerOnce(t *testing.T) {
	clock := newFakeAckClock()
	s, url := internalAckServer(t, &recordAdapter{}, func(s *Server) {
		s.ackClock = clock
		s.MaxAckDelay = 30 * time.Second
		s.Logger = slog.New(panickingLog{slog.NewTextHandler(io.Discard, nil)})
		s.OnAckEvent = func(AckEvent) { panic("hook exploded") }
	})
	conn := internalDial(t, url)
	require.Eventually(t, func() bool { return peerCount(s, "r") == 1 }, 2*time.Second, 5*time.Millisecond)
	_, p := onlyPeer(t, s)
	p.ackMu.Lock()
	now := clock.now()
	p.acks = append(p.acks, ackEntry{flag: true, at: now}) // seq 0: due at the next drain
	s.pendingAcks.Add(1)
	p.armAckTimerLocked(now)
	p.ackMu.Unlock()

	clock.advance(30 * time.Second)
	assert.Equal(t, wsCodeResetConnection, readClose(conn, 2*time.Second))
	requirePeerUnlocked(t, p)
	assert.Equal(t, 0, s.PendingAcks())
}

type panickingWriter struct{}

func (panickingWriter) Write([]byte) (int, error) { panic("log writer exploded") }

// A panic in the log handler must not undo the recovery it reports.
func TestUnit_LogPanic_AHandlerPanicDoesNotEscape(t *testing.T) {
	prev := log.Writer()
	log.SetOutput(panickingWriter{})
	t.Cleanup(func() { log.SetOutput(prev) })
	assert.NotPanics(t, func() { logPanic("Test", "r", "boom") })
	assert.NotPanics(t, func() { recoverLogged("Test", "r", func() { panic("boom") }) })
}
