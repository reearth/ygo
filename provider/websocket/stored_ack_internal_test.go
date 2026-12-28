package websocket

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/encoding"
	ygsync "github.com/reearth/ygo/sync"
)

// fakeAckClock drives the answer queues' MaxAckDelay deterministically: its
// timers fire only from advance.
type fakeAckClock struct {
	mu     sync.Mutex
	t      time.Time
	timers []*fakeAckTimer
}

type fakeAckTimer struct {
	at      time.Time
	f       func()
	stopped bool
}

func newFakeAckClock() *fakeAckClock {
	return &fakeAckClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeAckClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeAckClock) afterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	tm := &fakeAckTimer{at: c.t.Add(d), f: f}
	c.timers = append(c.timers, tm)
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		was := !tm.stopped
		tm.stopped = true
		return was
	}
}

// advance moves the clock and runs, outside its lock, every timer now due.
func (c *fakeAckClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	var due []func()
	kept := c.timers[:0]
	for _, tm := range c.timers {
		switch {
		case tm.stopped:
		case !tm.at.After(c.t):
			tm.stopped = true
			due = append(due, tm.f)
		default:
			kept = append(kept, tm)
		}
	}
	c.timers = kept
	c.mu.Unlock()
	for _, f := range due {
		f()
	}
}

// blockingStore blocks every store until release is closed.
type blockingStore struct{ release chan struct{} }

func (s *blockingStore) LoadDoc(string) ([]byte, error) { return nil, nil }
func (s *blockingStore) StoreUpdate(string, []byte) error {
	<-s.release
	return nil
}

func internalAckServer(t *testing.T, a PersistenceAdapter, configure func(*Server)) (*Server, string) {
	t.Helper()
	s := NewServerWithPersistence(a)
	s.HocuspocusFraming = true
	s.StoredAck = true
	s.PersistCoalesceWindow = 10 * time.Millisecond
	s.PersistCoalesceMaxWait = 20 * time.Millisecond
	s.RoomIdleTimeout = time.Minute
	s.AckLimitClose = PeerClose{Code: 4503, Reason: "full"}
	s.AllowedOrigins = []string{"*"}
	if configure != nil {
		configure(s)
	}
	ts := httptest.NewServer(s)
	t.Cleanup(func() {
		// Stops the sweeper and any retry; a store the test left failing or
		// blocked ends it at the deadline.
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_ = s.Shutdown(ctx)
		ts.Close()
	})
	return s, "ws" + strings.TrimPrefix(ts.URL, "http") + "/r"
}

// internalConn is a client connection whose SyncStatus answers and close code
// (1006 without a close frame) a background reader reports.
type internalConn struct {
	*gws.Conn
	statuses chan uint64
	closed   chan int
}

func internalDial(t *testing.T, url string) *internalConn {
	t.Helper()
	conn, resp, err := gws.DefaultDialer.Dial(url, nil)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	c := &internalConn{Conn: conn, statuses: make(chan uint64, 256), closed: make(chan int, 1)}
	go func() {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				code := gws.CloseAbnormalClosure
				var ce *gws.CloseError
				if errors.As(err, &ce) {
					code = ce.Code
				}
				c.closed <- code
				return
			}
			dec := encoding.NewDecoder(data)
			_, _ = dec.ReadVarString()
			if tag, _ := dec.ReadVarUint(); tag == msgSyncStatus {
				f, _ := dec.ReadVarUint()
				c.statuses <- f
			}
		}
	}()
	t.Cleanup(func() { _ = conn.Close() })
	return c
}

func internalSendUpdate(t *testing.T, conn *internalConn, u []byte) {
	t.Helper()
	msg := encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarString("r")
		enc.WriteVarUint(msgSync)
		enc.WriteRaw(ygsync.EncodeUpdate(u))
	})
	require.NoError(t, conn.WriteMessage(gws.BinaryMessage, msg))
}

// readStatus returns the next SyncStatus answer within d; ok is false when
// none came.
func readStatus(conn *internalConn, d time.Duration) (status uint64, ok bool) {
	select {
	case status = <-conn.statuses:
		return status, true
	case <-time.After(d):
		return 0, false
	}
}

// onlyPeer returns the one peer of room "r".
func onlyPeer(t *testing.T, s *Server) (*room, *peer) {
	t.Helper()
	s.rmu.RLock()
	r := s.rooms["r"]
	s.rmu.RUnlock()
	require.NotNil(t, r)
	r.mu.Lock()
	defer r.mu.Unlock()
	require.Len(t, r.peers, 1)
	for p := range r.peers {
		return r, p
	}
	return r, nil
}

// twoUpdates returns two updates of one client; second depends on first.
func twoUpdates(client uint64) (first, second []byte) {
	d := crdt.New(crdt.WithClientID(crdt.ClientID(client)))
	txt := d.GetText("t")
	d.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "a", nil) })
	first = crdt.EncodeStateAsUpdateV1(d, nil)
	sv := d.StateVector()
	d.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 1, "b", nil) })
	second = crdt.EncodeStateAsUpdateV1(d, sv)
	return first, second
}

// A parked head is re-checked at releases and at its deadline, not for each
// later frame its peer sends: the re-check decodes the whole parked update.
func TestUnit_StoredAck_ParkedHeadNotRecheckedPerFrame(t *testing.T) {
	_, parked := twoUpdates(7)
	s, url := internalAckServer(t, &recordAdapter{}, func(s *Server) {
		// No flush, so no release, while the frames arrive.
		s.PersistCoalesceWindow, s.PersistCoalesceMaxWait = 10*time.Second, 10*time.Second
		s.MaxAckDelay = time.Minute
	})
	conn := internalDial(t, url)
	internalSendUpdate(t, conn, parked)
	const frames = 50
	for i := range frames {
		internalSendUpdate(t, conn, soleUpdate(uint64(100+i)))
	}
	require.Eventually(t, func() bool { return s.PendingAcks() == frames+1 }, 3*time.Second, 5*time.Millisecond)
	assert.Equal(t, uint64(1), s.parkedRechecks.Load(), "a parked head is checked once, as it is queued, not per frame")
}

// A worker that exits while a peer is still connected sends that peer the
// answers its final flush stored.
func TestUnit_StoredAck_ExitFlushReleasesAnswers(t *testing.T) {
	s, url := internalAckServer(t, &recordAdapter{}, func(s *Server) {
		s.PersistCoalesceWindow, s.PersistCoalesceMaxWait = 10*time.Second, 10*time.Second
	})
	conn := internalDial(t, url)
	internalSendUpdate(t, conn, soleUpdate(1))
	require.Eventually(t, func() bool { return s.PendingAcks() == 1 }, 2*time.Second, 5*time.Millisecond)
	_, ok := readStatus(conn, 100*time.Millisecond)
	require.False(t, ok, "answered before any flush")
	r, _ := onlyPeer(t, s)
	r.mu.Lock()
	close(r.persistStop) // the worker exits with the peer still connected
	r.mu.Unlock()
	status, ok := readStatus(conn, 2*time.Second)
	require.True(t, ok, "the final flush's answer was not sent")
	assert.Equal(t, uint64(1), status)
}

// At its deadline a head that has become due is sent, not closed over.
func TestUnit_StoredAck_DeadlineSendsADueHead(t *testing.T) {
	clock := newFakeAckClock()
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
	_, p := onlyPeer(t, s)
	// A head no release has looked at since it became due (seq 0 is stored).
	p.ackMu.Lock()
	now := clock.now()
	p.acks = append(p.acks, ackEntry{flag: true, at: now})
	s.pendingAcks.Add(1)
	p.armAckTimerLocked(now)
	p.ackMu.Unlock()

	clock.advance(30 * time.Second)
	status, ok := readStatus(conn, 2*time.Second)
	require.True(t, ok, "the due head was not sent at its deadline")
	assert.Equal(t, uint64(1), status)
	assert.Equal(t, 0, readClose(conn, 200*time.Millisecond))
}

// readClose returns the connection's close code if it closes within d, else 0.
func readClose(conn *internalConn, d time.Duration) int {
	select {
	case code := <-conn.closed:
		return code
	case <-time.After(d):
		return 0
	}
}

func soleUpdate(client uint64) []byte {
	d := crdt.New(crdt.WithClientID(crdt.ClientID(client)))
	m := d.GetMap("m")
	d.Transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
	return crdt.EncodeStateAsUpdateV1(d, nil)
}

// The time bound closes a peer exactly when its oldest answer has waited
// MaxAckDelay on the answer queues' clock, not before.
func TestUnit_StoredAck_TimeBoundOnTheQueueClock(t *testing.T) {
	store := &blockingStore{release: make(chan struct{})}
	defer close(store.release)
	clock := newFakeAckClock()
	var mu sync.Mutex
	var events []AckEvent
	s, url := internalAckServer(t, store, func(s *Server) {
		s.ackClock = clock
		s.MaxAckDelay = 30 * time.Second
		s.OnAckEvent = func(e AckEvent) { mu.Lock(); events = append(events, e); mu.Unlock() }
	})
	conn := internalDial(t, url)
	internalSendUpdate(t, conn, soleUpdate(1))
	require.Eventually(t, func() bool { return s.PendingAcks() == 1 }, 2*time.Second, 5*time.Millisecond)

	_, p := onlyPeer(t, s)
	p.ackMu.Lock()   // the answer counts as pending before its timer is armed
	p.ackMu.Unlock() //nolint:staticcheck // empty on purpose
	clock.advance(30*time.Second - time.Millisecond)
	assert.Equal(t, 0, readClose(conn, 200*time.Millisecond), "closed before MaxAckDelay")
	clock.advance(time.Millisecond)
	assert.Equal(t, 4503, readClose(conn, 2*time.Second))
	assert.Equal(t, 0, s.PendingAcks())
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, events, 1)
	assert.Equal(t, AckClosedByBound, events[0].Kind)
	assert.Equal(t, 30*time.Second, events[0].Waited)
}

// A permanent failure of one room instance closes that instance only: a later
// instance of the same name keeps its peers.
func TestUnit_StoredAck_PermanentCloseLeavesALaterInstance(t *testing.T) {
	adapter := &recordAdapter{}
	s, url := internalAckServer(t, adapter, nil)
	first := internalDial(t, url)
	internalSendUpdate(t, first, soleUpdate(1))
	require.Eventually(t, func() bool { return adapter.count() == 1 }, 2*time.Second, 5*time.Millisecond)
	s.rmu.RLock()
	old := s.rooms["r"]
	s.rmu.RUnlock()
	require.NotNil(t, old)
	_ = first.Close()
	require.Eventually(t, func() bool {
		err := s.CloseRoom("r", false)
		return (err == nil || errors.Is(err, ErrRoomNotFound)) && s.GetDoc("r") == nil
	}, 5*time.Second, 10*time.Millisecond)

	second := internalDial(t, url)
	internalSendUpdate(t, second, soleUpdate(2))
	require.Eventually(t, func() bool { return adapter.count() == 2 }, 2*time.Second, 5*time.Millisecond)
	s.rmu.RLock()
	current := s.rooms["r"]
	s.rmu.RUnlock()
	require.NotSame(t, old, current)

	s.failPermanently(old, "r", fmt.Errorf("gone: %w", ErrStorePermanent))
	assert.Equal(t, 0, readClose(second, 300*time.Millisecond), "the later instance's peer was closed")
	assert.NotNil(t, s.GetDoc("r"))

	// Negative control: the same call on the current instance closes it.
	s.failPermanently(current, "r", fmt.Errorf("gone: %w: %w", ErrStorePermanent, &PeerClose{Code: 4410, Reason: "gone"}))
	assert.Equal(t, 4410, readClose(second, 2*time.Second))
	require.Eventually(t, func() bool { return s.GetDoc("r") == nil }, 2*time.Second, 10*time.Millisecond)
}

// Server.retainedRetry: the timer is on with StoredAck or RetainedRetryFirst.
func TestUnit_Server_RetainedRetryDefaults(t *testing.T) {
	cases := []struct {
		name        string
		storedAck   bool
		first, max  time.Duration
		on          bool
		wantFirst   time.Duration
		wantMaxWait time.Duration
	}{
		{"off without StoredAck or RetainedRetryFirst", false, 0, 0, false, 0, 0},
		{"StoredAck defaults", true, 0, 0, true, defaultRetainedRetryFirst, defaultRetainedRetryMax},
		{"RetainedRetryFirst alone", false, time.Second, 0, true, time.Second, defaultRetainedRetryMax},
		{"max below first is raised to first", true, 2 * time.Second, time.Second, true, 2 * time.Second, 2 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := NewServerWithPersistence(&recordAdapter{})
			s.StoredAck, s.HocuspocusFraming = c.storedAck, true
			s.RetainedRetryFirst, s.RetainedRetryMax = c.first, c.max
			on, first, maxWait := s.retainedRetry()
			assert.Equal(t, c.on, on)
			assert.Equal(t, c.wantFirst, first)
			assert.Equal(t, c.wantMaxWait, maxWait)
		})
	}
}

func TestUnit_AckKind_String(t *testing.T) {
	for k, want := range map[AckKind]string{
		AckReleased: "released", AckParkedUpdate: "parked_update",
		AckStep2ParkedRemainder: "step2_parked_remainder", AckClosedByBound: "closed_by_bound",
		AckKind(0): "unknown",
	} {
		assert.Equal(t, want, k.String())
	}
}

// Due answers waiting for room in the write queue are not the store's delay:
// MaxAckDelay does not close their peer, and they go out as it drains.
func TestUnit_StoredAck_DelayDoesNotCountQueueRoom(t *testing.T) {
	clock := newFakeAckClock()
	s := NewServerWithPersistence(&recordAdapter{})
	s.StoredAck, s.HocuspocusFraming = true, true
	s.MaxAckDelay, s.ackClock = 30*time.Second, clock
	p := &peer{server: s, room: &room{doc: crdt.New()}, hocuspocusFraming: true, writeCh: make(chan []byte, 2)}
	p.answer(true, 0, nil)
	p.answer(true, 0, nil)
	require.Len(t, p.writeCh, 1, "answers take half the queue")
	require.Equal(t, 1, s.PendingAcks())
	require.Nil(t, p.ackTimerStop, "no deadline runs while blocked")
	clock.advance(time.Minute)
	p.ackDeadline()
	require.False(t, p.ackDone, "closed for its own write queue")
	<-p.writeCh
	p.resumeAcks()
	assert.Len(t, p.writeCh, 1)
	assert.Zero(t, s.PendingAcks())
}

// Once a store has failed permanently no answer is sent, even one whose commit
// was stored before.
func TestUnit_StoredAck_NoAnswerAfterAPermanentFailure(t *testing.T) {
	s := NewServerWithPersistence(&recordAdapter{})
	s.StoredAck, s.HocuspocusFraming = true, true
	p := &peer{server: s, room: &room{doc: crdt.New()}, hocuspocusFraming: true, writeCh: make(chan []byte, 2)}
	p.answer(true, 0, nil)
	p.answer(true, 0, nil)
	require.Len(t, p.writeCh, 1)
	p.room.permanent.Store(true)
	<-p.writeCh
	p.resumeAcks()
	p.answer(true, 0, nil)
	assert.Empty(t, p.writeCh)
	assert.Zero(t, s.PendingAcks())
}
