package websocket

import (
	"context"

	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/encoding"
	ygsync "github.com/reearth/ygo/sync"
)

// PeerSendKind is what a message Server.OnPeerSend is asked about carries.
type PeerSendKind int

const (
	// PeerSendOther is a message of no kind below: a Stateless message, a
	// close request.
	PeerSendOther PeerSendKind = iota
	// PeerSendSyncStep1 is a SyncStep1: the room's state vector, which asks
	// for state and carries no document content.
	PeerSendSyncStep1
	// PeerSendSyncStep2 is a SyncStep2: document content, such as the answer
	// to a peer's SyncStep1.
	PeerSendSyncStep2
	// PeerSendUpdate is an Update: document content.
	PeerSendUpdate
	// PeerSendSyncStatus is a Hocuspocus SyncStatus, the answer to a
	// peer's SyncStep2 or Update.
	PeerSendSyncStatus
	// PeerSendAwareness is an awareness update.
	PeerSendAwareness
	// PeerSendPong is the answer to a peer's Ping.
	PeerSendPong
	// PeerSendAuth is an answer to a peer's Auth message.
	PeerSendAuth
)

// PeerSendInfo is passed to Server.OnPeerSend for each message about to be
// queued for one peer. Fields may be added in future versions; callers must
// not rely on the struct being fixed-size.
type PeerSendInfo struct {
	// Room is the room name the peer is connected to.
	Room string
	// Doc is the room's document. The hook itself must not read or change it,
	// since a caller of BroadcastUpdate may hold its lock; a goroutine the hook
	// starts may.
	Doc *crdt.Doc
	// Origin is the peer, as PeerUpdateInfo.Origin names it: the origin the
	// peer's own updates apply with.
	Origin any
	// Context is the peer's connection context, the one
	// Server.OnTokenAuthContext receives: the request's context, cancelled
	// once the connection closes.
	Context context.Context
	// Kind is what the message carries.
	Kind PeerSendKind
	// Bytes is the length of the message as queued, before any framing the
	// connection adds.
	Bytes int
	// Held is how many messages the peer holds now, not counting this one.
	Held int
}

// PeerSendHook is the signature of Server.OnPeerSend. It is called for each
// message the server is about to queue for one peer: the relay of another
// peer's update or awareness, the answer to the peer's SyncStep1,
// Server.BroadcastUpdate, the fan-out of Server.Apply and of an injected
// update, a SyncStatus, a Pong and every other message, but not the frames
// the server sends a peer on connect, which a peer cannot ask for again.
// Messages to the peer go out in the order they were queued, and the answers
// to a peer's frames in the order of its frames, which is how a client pairs
// each SyncStatus with the frame it answers.
//
// A non-nil wait holds the message: it goes at the end of the peer's own
// ordered list of held messages, before the peer's write queue, and moves
// into that queue, in order, once its wait and the wait of every message held
// before it are closed. A nil wait queues the message now when the peer holds
// nothing, and when it is awareness, a Pong or an Auth answer, which go ahead
// of held messages. Any other message for a peer that holds messages keeps
// its place behind them, as if held on a wait already closed, so a SyncStatus
// never overtakes a held SyncStatus or document message. Held tells the hook
// how many messages the peer holds. The server's one writer for the peer
// still writes every frame.
//
// Held messages count against Server.PeerWriteQueueSize and
// Server.PeerWriteQueueBytes from the moment they are held, so a peer whose
// queued and held messages fill its write queue, or reach its byte budget, is
// closed on the next message offered, as without a hook. A peer that closes,
// or is closed (a close frame queued for it, its connection closed, its
// request context cancelled, a full queue, its disconnect), drops its held
// messages, and every message the hook holds from then on, unsent.
//
// The hook runs with the peer's write lock held, on whichever goroutine
// queues the message: a peer's read loop, the caller of Server.Apply,
// Server.BroadcastUpdate or Server.Inject, a room's persistence worker. It must return at once and must
// not call into the server: a send to the same peer deadlocks. Locks it takes
// must never be held across a call into the server. A hook that panics is
// recovered and logged, and the peer is closed with 4205 "Reset Connection",
// as for a refused peer update: the message and every held one are dropped,
// so a faulty hook never lets a message past it.
//
// To hold document content until it is stored, return a wait and, on another
// goroutine, read info.Doc.CommitSeq, which covers whatever the message
// carries, then close the wait once every commit up to that number is stored.
// The last number OnCommit reported is not enough: a message can carry a commit
// whose observers have not run yet. Bound that wait, since a
// stalled store closes every peer whose queue fills, and set
// PeerWriteQueueBytes, since a held message can be a room's full state. A
// close reason sent as a message (an Auth denial) is dropped if held.
//
// With StoredAck a SyncStatus is offered only once it is due, and counts as
// sent (AckReleased) from then on, so return nil for PeerSendSyncStatus.
type PeerSendHook func(info PeerSendInfo) (wait <-chan struct{})

// heldMessage is one message Server.OnPeerSend held for a peer, queued once
// wait is closed.
type heldMessage struct {
	frame []byte
	wait  <-chan struct{}
}

// peerSendKind is what a frame the server queues carries, read from its outer
// tag and, for a sync message, its sub-type. Both are decoded as varuints: a
// relayed frame is the sender's bytes, which may encode them overlong.
func peerSendKind(frame []byte) PeerSendKind {
	dec := encoding.NewDecoder(frame)
	tag, err := dec.ReadVarUint()
	if err != nil {
		return PeerSendOther
	}
	switch tag {
	case msgSync, msgSyncReply:
		sub, err := dec.ReadVarUint()
		if err != nil {
			return PeerSendOther
		}
		switch sub {
		case ygsync.MsgSyncStep1:
			return PeerSendSyncStep1
		case ygsync.MsgSyncStep2:
			return PeerSendSyncStep2
		case ygsync.MsgUpdate:
			return PeerSendUpdate
		}
	case msgAwareness:
		return PeerSendAwareness
	case msgSyncStatus:
		return PeerSendSyncStatus
	case msgPong:
		return PeerSendPong
	case msgAuth:
		return PeerSendAuth
	}
	return PeerSendOther
}

// passesHeld is whether a message of kind k that the hook lets go goes ahead
// of the messages its peer holds: awareness, a Pong and an Auth answer carry
// no answer to a frame and no document content.
func passesHeld(k PeerSendKind) bool {
	return k == PeerSendAwareness || k == PeerSendPong || k == PeerSendAuth
}

// alreadyClosed is the wait of a message that keeps its place behind held
// ones: it moves into the write queue as soon as they all have.
var alreadyClosed = func() <-chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

// offerLocked asks Server.OnPeerSend, with p's write lock held, about one
// frame about to be queued for p. It reports whether to queue the frame now:
// false when the hook held it, or it keeps its place behind held messages, at
// the end of p.held and charged to p's byte budget, or when it was dropped (p
// is closing, or the hook panicked and p is closing now).
func (p *peer) offerLocked(frame []byte) (now bool) {
	info := PeerSendInfo{
		Room:    p.roomName,
		Doc:     p.room.doc,
		Origin:  p,
		Context: p.ctx,
		Kind:    peerSendKind(frame),
		Bytes:   len(frame),
		Held:    len(p.held),
	}
	hook := p.server.OnPeerSend
	var wait <-chan struct{}
	returned := false
	p.server.safeHook("OnPeerSend", func() {
		wait = hook(info)
		returned = true
	})
	switch {
	case !returned:
		p.closeForSendHookPanicLocked()
		return false
	case wait == nil && (len(p.held) == 0 || passesHeld(info.Kind)):
		return true
	case wait == nil:
		wait = alreadyClosed
	}
	if p.heldClosed {
		return false
	}
	p.held = append(p.held, heldMessage{frame: frame, wait: wait})
	if p.writeBudget > 0 {
		p.queuedBytes += int64(len(frame))
	}
	if len(p.held) == 1 {
		select {
		case p.heldKick <- struct{}{}:
		default:
		}
	}
	return false
}

// releaseReadyLocked queues, with p's write lock held, the messages at the
// head of p.held whose wait has closed, in order, while writeCh has room;
// runWriter looks again once it has taken a frame off writeCh. Their bytes
// were charged when they were held. Once p's close is decided (inputClosed)
// it drops them instead: closeConn sets that flag without the write lock,
// and every step that queues for p, runWriter's included, comes here first.
func (p *peer) releaseReadyLocked() {
	if p.inputClosed.Load() {
		p.closeHeldLocked()
		return
	}
	for len(p.held) > 0 {
		m := p.held[0]
		select {
		case <-m.wait:
		default:
			return
		}
		select {
		case p.writeCh <- m.frame:
		default:
			return
		}
		if p.writeBudget > 0 {
			p.enqueued++
		}
		p.held[0] = heldMessage{}
		p.held = p.held[1:]
	}
	p.held = nil
}

// closeHeldLocked drops p's held messages, uncharging their bytes, and makes
// offerLocked drop every message the hook holds from now on: p is closing,
// and a held message must not reach it once its close is decided. It runs
// with p's write lock held on each path that closes p under that lock, and
// from releaseReadyLocked for the paths that close p without it.
func (p *peer) closeHeldLocked() {
	if p.writeBudget > 0 {
		for _, m := range p.held {
			p.queuedBytes -= int64(len(m.frame))
		}
	}
	p.held = nil
	p.heldClosed = true
}

// closeForSendHookPanicLocked closes p, with its write lock held, after
// Server.OnPeerSend panicked on a message for it: that message and every held
// one are dropped, nothing queued later is sent, and the close frame, 4205
// "Reset Connection" as for a refused peer update, follows the frames writeCh
// already holds. A close already decided goes out as it is.
func (p *peer) closeForSendHookPanicLocked() {
	p.inputClosed.Store(true)
	p.closeHeldLocked()
	p.queueClosed = true
	if p.closeCode != 0 {
		return
	}
	p.closeCode, p.closeReason = wsCodeResetConnection, wsReasonResetConnection
	select {
	case p.writeCh <- nil:
	default:
		p.closeConn()
	}
}

// nextFrame takes the next frame off writeCh for runWriter. With
// Server.OnPeerSend set it first queues the held messages whose wait has
// closed, and waits for a frame on writeCh, for the wait of the message at
// the head of p.held, or for p.held to gain a first message.
func (p *peer) nextFrame() ([]byte, bool) {
	if p.heldKick == nil {
		data, ok := <-p.writeCh
		return data, ok
	}
	for {
		p.wmu.Lock()
		p.releaseReadyLocked()
		var wait <-chan struct{}
		if len(p.held) > 0 {
			// Even when releaseReadyLocked just saw it open: it may close before
			// the select below.
			wait = p.held[0].wait
		}
		p.wmu.Unlock()
		select {
		case data, ok := <-p.writeCh:
			return data, ok
		case <-wait:
		case <-p.heldKick:
		}
	}
}
