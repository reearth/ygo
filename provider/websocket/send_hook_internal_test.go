package websocket

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
	ygsync "github.com/reearth/ygo/sync"
)

// heldTestPeer is a peer with no connection, enough for the held list: a
// write queue of queueSize frames and a byte budget, on a server whose
// OnPeerSend answers with *wait.
func heldTestPeer(t *testing.T, queueSize int, wait *<-chan struct{}) *peer {
	t.Helper()
	s := NewServer()
	s.OnPeerSend = func(PeerSendInfo) <-chan struct{} { return *wait }
	return &peer{
		server:      s,
		room:        &room{doc: crdt.New()},
		roomName:    "room",
		writeCh:     make(chan []byte, queueSize),
		heldKick:    make(chan struct{}, 1),
		writeBudget: 1 << 20,
		ctx:         context.Background(),
	}
}

// A held message is charged to the byte budget when it is held, and a close
// drops it and uncharges it; from then on the peer holds nothing more, while
// a message the hook lets go is still queued.
func TestUnit_Peer_ACloseDropsAndUnchargesHeldMessages(t *testing.T) {
	open := make(<-chan struct{})
	wait := open
	p := heldTestPeer(t, 4, &wait)
	frame := syncFrame(make([]byte, 40))

	p.wmu.Lock()
	defer p.wmu.Unlock()
	require.False(t, p.offerLocked(frame), "held, not queued now")
	require.Len(t, p.held, 1)
	assert.Equal(t, int64(len(frame)), p.queuedBytes, "charged when held")
	select {
	case <-p.heldKick:
	default:
		t.Fatal("runWriter is woken for the first held message")
	}

	p.closeHeldLocked()
	assert.Empty(t, p.held, "a close drops the held message")
	assert.Zero(t, p.queuedBytes, "and uncharges it")

	assert.False(t, p.offerLocked(frame), "a closing peer holds nothing more")
	assert.Empty(t, p.held)
	assert.Zero(t, p.queuedBytes)

	wait = nil
	assert.True(t, p.offerLocked(frame), "a message the hook lets go is still queued")
}

// Every way the server closes a peer drops what the peer holds, uncharged,
// and the peer holds nothing more: a close frame queued for it
// (enqueueClose), its connection closed (closeConn: Shutdown, CloseRoom, a
// Close message, a failed write, a cancelled request context), a full queue
// or byte budget (closeQueueLocked), and its disconnect (handleDisconnect).
func TestUnit_Peer_EveryCloseDropsHeldMessages(t *testing.T) {
	closes := []struct {
		name  string
		close func(p *peer)
	}{
		{"enqueueClose", func(p *peer) { p.enqueueClose(4412, "not stored") }},
		// closeConn takes no lock, since Shutdown and CloseRoom call it while
		// a hook may hold the write lock; the next step under that lock, which
		// runWriter and every send take first, drops what the peer holds.
		{"closeConn", func(p *peer) {
			p.closeConn()
			p.wmu.Lock()
			defer p.wmu.Unlock()
			p.releaseReadyLocked()
		}},
		{"closeQueueLocked", func(p *peer) {
			p.wmu.Lock()
			defer p.wmu.Unlock()
			p.closeQueueLocked()
		}},
		{"handleDisconnect", func(p *peer) { p.handleDisconnect(context.Background()) }},
	}
	for _, c := range closes {
		t.Run(c.name, func(t *testing.T) {
			open := make(<-chan struct{})
			wait := open
			p := heldTestPeer(t, 4, &wait)
			p.conn = serverConn(t)
			p.writerDone = make(chan struct{})
			close(p.writerDone)
			p.room.peers = map[*peer]struct{}{p: {}}
			frame := syncFrame(make([]byte, 40))
			p.wmu.Lock()
			require.False(t, p.offerLocked(frame), "held")
			p.wmu.Unlock()

			c.close(p)

			p.wmu.Lock()
			defer p.wmu.Unlock()
			assert.Empty(t, p.held, "the close drops the held message")
			assert.Zero(t, p.queuedBytes, "and uncharges it")
			assert.False(t, p.offerLocked(frame), "the closed peer holds nothing more")
			assert.Empty(t, p.held)
		})
	}
}

// Released messages move into the write queue in order, each once the queue
// has room for it.
func TestUnit_Peer_ReleasedMessagesMoveInOrderOnceTheQueueHasRoom(t *testing.T) {
	released := make(chan struct{})
	close(released)
	var wait <-chan struct{} = released
	p := heldTestPeer(t, 3, &wait)
	first := syncFrame([]byte{byte(ygsync.MsgUpdate), 1})
	second := syncFrame([]byte{byte(ygsync.MsgUpdate), 2})

	p.wmu.Lock()
	defer p.wmu.Unlock()
	p.writeCh <- []byte("a")
	p.writeCh <- []byte("b")
	require.False(t, p.offerLocked(first), "held")
	require.False(t, p.offerLocked(second), "held behind the first")
	p.releaseReadyLocked()
	require.Len(t, p.held, 1, "the first moves into the queue's one free slot, and a full queue takes nothing more")

	<-p.writeCh
	p.releaseReadyLocked()
	assert.Empty(t, p.held, "a free slot takes the second")
	require.Len(t, p.writeCh, 3)
	assert.Equal(t, []byte("b"), <-p.writeCh)
	assert.Equal(t, first, <-p.writeCh, "the first in order")
	assert.Equal(t, second, <-p.writeCh, "then the second")
	assert.Equal(t, uint64(2), p.enqueued, "each moved frame is numbered for the budget's credit")
}

func TestUnit_PeerSendKind(t *testing.T) {
	tests := []struct {
		frame []byte
		want  PeerSendKind
	}{
		{nil, PeerSendOther},
		{[]byte{byte(msgSync)}, PeerSendOther},
		{syncFrame([]byte{byte(ygsync.MsgSyncStep1), 0}), PeerSendSyncStep1},
		{syncFrame([]byte{byte(ygsync.MsgSyncStep2), 0}), PeerSendSyncStep2},
		{syncFrame([]byte{byte(ygsync.MsgUpdate), 0}), PeerSendUpdate},
		{[]byte{byte(msgSyncReply), byte(ygsync.MsgUpdate), 0}, PeerSendUpdate},
		{awarenessFrame([]byte{0}), PeerSendAwareness},
		{[]byte{byte(msgSyncStatus), 1}, PeerSendSyncStatus},
		{[]byte{byte(msgPong)}, PeerSendPong},
		{encodeAuthMessage(authTypeAuthenticated, "read-write"), PeerSendAuth},
		{[]byte{byte(msgStateless), 0}, PeerSendOther},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, peerSendKind(tt.frame), "frame %v", tt.frame)
	}
}

func TestUnit_PassesHeld(t *testing.T) {
	for k := PeerSendOther; k <= PeerSendAuth; k++ {
		want := k == PeerSendAwareness || k == PeerSendPong || k == PeerSendAuth
		assert.Equal(t, want, passesHeld(k), "kind %d", k)
	}
}

// A wait that closes just as the writer looks at it still wakes the writer.
func TestUnit_NextFrame_WaitClosingAsTheWriterLooks(t *testing.T) {
	for i := range 30000 {
		wait := make(chan struct{})
		p := &peer{
			writeCh: make(chan []byte, 4), heldKick: make(chan struct{}, 1),
			held: []heldMessage{{frame: []byte{1}, wait: wait}},
		}
		got, start := make(chan struct{}), make(chan struct{})
		go func() { <-start; p.nextFrame(); close(got) }()
		go func() {
			<-start
			for range i % 60 {
				runtime.KeepAlive(i)
			}
			close(wait)
		}()
		close(start)
		select {
		case <-got:
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: frame never sent", i)
		}
	}
}
