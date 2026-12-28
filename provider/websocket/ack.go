package websocket

// Stored acknowledgement (Server.StoredAck). Every SyncStatus a peer is owed
// goes through one FIFO queue per peer. An answer 1 waits until the room's
// stored prefix (room.storedSeq) reaches the commit number its update was given
// under the document's lock; the answer to an Update that left something parked
// first waits until the room holds all of that update, re-checked at each
// release and at the peer's deadline, and is numbered then. An answer 0 waits
// only for the answers queued ahead of it.
//
// Lock order: room.mu is never held while a peer's ackMu is taken; ackMu is
// taken before the peer's wmu (sendSyncStatus) and before the document's read
// lock (the parked re-check). Document observers run outside the document's
// lock and never take ackMu.

import (
	"log"
	"runtime/debug"
	"time"

	gws "github.com/gorilla/websocket"

	"github.com/reearth/ygo/crdt"
)

// AckKind is what an AckEvent reports.
type AckKind int

const (
	// AckReleased: an answer 1 that waited under StoredAck was sent; Waited
	// is how long it waited.
	AckReleased AckKind = iota + 1
	// AckParkedUpdate: an Update left part of itself parked on a missing
	// predecessor; its answer waits until the room holds all of it.
	AckParkedUpdate
	// AckStep2ParkedRemainder: a SyncStep2 left part of itself parked and is
	// answered for what the room integrated. A client's SyncStep2 carries the
	// structs it holds parked itself, which nobody may ever complete; every
	// edit the client made integrates. Frequent events mean clients keep
	// sending content no peer completes.
	AckStep2ParkedRemainder
	// AckClosedByBound: MaxPendingAcks, MaxAckDelay or MaxParkedAckBytes
	// closed the peer; Waited is the age of its oldest waiting answer.
	AckClosedByBound
)

// String returns the kind's name.
func (k AckKind) String() string {
	switch k {
	case AckReleased:
		return "released"
	case AckParkedUpdate:
		return "parked_update"
	case AckStep2ParkedRemainder:
		return "step2_parked_remainder"
	case AckClosedByBound:
		return "closed_by_bound"
	default:
		return "unknown"
	}
}

// AckEvent is one event Server.OnAckEvent receives.
type AckEvent struct {
	// Room is the room the peer is in.
	Room string
	// Kind is what happened.
	Kind AckKind
	// Waited is how long the answer concerned waited; zero for
	// AckParkedUpdate and AckStep2ParkedRemainder.
	Waited time.Duration
}

// PendingAcks returns how many answers wait under StoredAck, over every peer:
// queued and neither sent nor dropped with their peer.
func (s *Server) PendingAcks() int { return int(s.pendingAcks.Load()) }

// ackEntry is one answer a peer is owed, in the order of its frames.
type ackEntry struct {
	flag   bool
	seq    uint64 // an answer 1 is due once room.storedSeq >= seq
	parked []byte // a parked Update's bytes, until the room holds all of it
	at     time.Time
}

// ackClock is the time source of the answer queues: the time an answer is
// queued and the MaxAckDelay timer. Server.ackClock is nil in production and
// resolves to realAckClock; tests inject a fake.
type ackClock interface {
	now() time.Time
	afterFunc(d time.Duration, f func()) (stop func() bool)
}

type realAckClock struct{}

func (realAckClock) now() time.Time { return time.Now() }
func (realAckClock) afterFunc(d time.Duration, f func()) func() bool {
	return time.AfterFunc(d, f).Stop
}

func (s *Server) acksClock() ackClock {
	if s.ackClock != nil {
		return s.ackClock
	}
	return realAckClock{}
}

// storedAck reports whether answers, which only Hocuspocus framing has, wait for
// the store.
func (s *Server) storedAck() bool {
	return s.StoredAck && s.HocuspocusFraming && s.persistence != nil
}

// ackEvent reports e to OnAckEvent, if set.
func (s *Server) ackEvent(room string, kind AckKind, waited time.Duration) {
	if hook := s.OnAckEvent; hook != nil {
		s.safeHook("OnAckEvent", func() { hook(AckEvent{Room: room, Kind: kind, Waited: waited}) })
	}
}

// answer answers one SyncStep2 or Update with SyncStatus flag. Under StoredAck a 1
// first waits until the store covers seq or, when parked is set, until the room
// holds all of parked and that is stored.
func (p *peer) answer(flag bool, seq uint64, parked []byte) {
	if !p.hocuspocusFraming {
		return
	}
	s := p.server
	if !s.storedAck() {
		p.sendSyncStatus(flag)
		return
	}
	p.ackMu.Lock()
	defer p.ackMu.Unlock()
	if p.ackDone || p.room.permanent.Load() {
		return
	}
	e := ackEntry{flag: flag, seq: seq, at: s.acksClock().now()}
	if flag && parked != nil {
		n := int64(len(parked))
		if total := p.room.parkedBytes.Add(n); s.MaxParkedAckBytes > 0 && total > int64(s.MaxParkedAckBytes) {
			p.room.parkedBytes.Add(-n)
			p.closeForAcksLocked("parked bytes")
			return
		}
		e.parked = append([]byte(nil), parked...)
		s.ackEvent(p.roomName, AckParkedUpdate, 0)
	}
	p.acks = append(p.acks, e)
	s.pendingAcks.Add(1)
	if s.MaxPendingAcks > 0 && len(p.acks) > s.MaxPendingAcks {
		p.closeForAcksLocked("pending count")
		return
	}
	if len(p.acks) > 1 {
		// The head was not due when it was last looked at, and only a release
		// or the head's deadline can make it due, so nothing behind it is
		// either: this answer waits for those.
		return
	}
	// A parked head is checked now too: what it waits for may have been stored
	// before it was queued, and nothing else would look at it then.
	p.drainAcksLocked()
}

// ackQueueFull reports whether the write queue has taken its share of answers,
// half of it, so that releasing many at once does not overflow it and close the
// peer. It then marks p for resumeAcks.
func (p *peer) ackQueueFull() bool {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	if len(p.writeCh)+len(p.held) < max(1, cap(p.writeCh)/2) && !p.overBudgetLocked() {
		return false
	}
	p.acksBlocked = true
	return true
}

// resumeAcks sends more due answers once runWriter has written enough of the
// frames that made ackQueueFull stop. runWriter calls it after each write.
func (p *peer) resumeAcks() {
	if !p.server.storedAck() {
		return
	}
	p.wmu.Lock()
	resume := p.acksBlocked && len(p.writeCh)+len(p.held) <= cap(p.writeCh)/4 && !p.overBudgetLocked()
	if resume {
		p.acksBlocked = false
	}
	p.wmu.Unlock()
	if !resume {
		return
	}
	p.ackMu.Lock()
	defer p.ackMu.Unlock()
	if !p.ackDone {
		p.drainAcksLocked()
	}
}

// drainAcksLocked sends the due answers at the head of the queue, as many as
// the write queue has room for, and re-arms the MaxAckDelay timer for the new
// head. It reports whether a due answer is left waiting for room, which is not
// the store's delay, so no timer runs for it. ackMu is held.
func (p *peer) drainAcksLocked() (blocked bool) {
	s := p.server
	if p.room.permanent.Load() {
		p.dropAcksLocked() // the room is closing; its peers resend
		return false
	}
	storedSeq := p.room.storedSeq.Load()
	now := s.acksClock().now()
	sent := 0
	// trim drops the sent answers from the queue. It also runs by defer, so a
	// panic on a later head leaves no sent answer for dropAcksLocked to count
	// a second time.
	trim := func() {
		clear(p.acks[:sent]) // the array outlives them
		p.acks = p.acks[sent:]
		if len(p.acks) == 0 {
			p.acks = nil
		}
		sent = 0
	}
	defer trim()
	for sent < len(p.acks) {
		h := &p.acks[sent]
		if h.flag {
			if h.parked != nil {
				s.parkedRechecks.Add(1)
				held, seq, err := crdt.DocContainsUpdateV1Seq(p.room.doc, h.parked)
				if err != nil || !held {
					break
				}
				p.room.parkedBytes.Add(-int64(len(h.parked)))
				h.parked, h.seq = nil, seq
			}
			if h.seq > storedSeq {
				break
			}
		}
		if blocked = p.ackQueueFull(); blocked {
			break
		}
		p.sendSyncStatus(h.flag)
		s.pendingAcks.Add(-1)
		if h.flag {
			s.ackEvent(p.roomName, AckReleased, now.Sub(h.at))
		}
		sent++
	}
	trim()
	if blocked {
		p.stopAckTimerLocked()
	} else {
		p.armAckTimerLocked(now)
	}
	return blocked
}

// stopAckTimerLocked stops the MaxAckDelay check; ackMu is held.
func (p *peer) stopAckTimerLocked() {
	if p.ackTimerStop != nil {
		p.ackTimerStop()
		p.ackTimerStop = nil
	}
}

// armAckTimerLocked arms the MaxAckDelay check for the head of the queue, or
// stops it when the queue is empty; ackMu is held.
func (p *peer) armAckTimerLocked(now time.Time) {
	p.stopAckTimerLocked()
	d := p.server.MaxAckDelay
	if d <= 0 || len(p.acks) == 0 {
		return
	}
	p.ackTimerStop = p.server.acksClock().afterFunc(p.acks[0].at.Add(d).Sub(now), p.ackDeadline)
}

// ackDeadline runs when the head answer may have waited MaxAckDelay: it sends
// what is due, re-checking a parked head, and closes the peer if the head
// still waits.
//
// It runs on a timer goroutine, so it recovers a panic itself: the panic is
// logged with its stack, the peer's answers are dropped and the peer is closed
// with 4205, and its client resends what was not answered; the room and the
// process go on.
func (p *peer) ackDeadline() {
	p.ackMu.Lock()
	defer p.ackMu.Unlock()
	defer func() {
		if rv := recover(); rv != nil {
			log.Printf("ygo/websocket: AckDeadline panic for room %q: %v\n%s", p.roomName, rv, debug.Stack())
			p.dropAcksLocked()
			go p.closeWith(wsCodeResetConnection, wsReasonResetConnection)
		}
	}()
	if p.ackDone || len(p.acks) == 0 {
		return
	}
	if p.drainAcksLocked() {
		return
	}
	if len(p.acks) > 0 && p.server.acksClock().now().Sub(p.acks[0].at) >= p.server.MaxAckDelay {
		p.closeForAcksLocked("oldest answer too old")
	}
}

// closeForAcksLocked drops the queue and closes the peer with AckLimitClose,
// on another goroutine since the close writes to the connection. The client
// still holds every edit not answered 1 and resends it. ackMu is held.
func (p *peer) closeForAcksLocked(bound string) {
	s := p.server
	var waited time.Duration
	if len(p.acks) > 0 {
		waited = s.acksClock().now().Sub(p.acks[0].at)
	}
	s.log().Warn("closing peer: SyncStatus answers waiting for the store passed a bound",
		"room", p.roomName, "bound", bound, "waiting", len(p.acks), "oldest", waited)
	p.dropAcksLocked()
	s.ackEvent(p.roomName, AckClosedByBound, waited)
	code, reason, ok := sendableClose(s.AckLimitClose.Code, s.AckLimitClose.Reason)
	if !ok {
		code, reason = wsCodeResetConnection, wsReasonResetConnection
	}
	go p.closeWith(code, reason)
}

// dropAcksLocked forgets every answer the peer is owed, for good; ackMu is
// held.
func (p *peer) dropAcksLocked() {
	p.ackDone = true
	for _, e := range p.acks {
		if e.parked != nil {
			p.room.parkedBytes.Add(-int64(len(e.parked)))
		}
	}
	p.server.pendingAcks.Add(-int64(len(p.acks)))
	p.acks = nil
	p.stopAckTimerLocked()
}

// releaseAcks sends every peer of r the answers its stored prefix now covers,
// re-checking parked ones. r's persistence worker calls it after each stored
// flush, having published room.storedSeq first: a reader queues under ackMu
// and then reads storedSeq, so an answer is either seen here or due at once.
func (s *Server) releaseAcks(r *room) {
	r.mu.Lock()
	peers := make([]*peer, 0, len(r.peers))
	for p := range r.peers {
		peers = append(peers, p)
	}
	r.mu.Unlock()
	for _, p := range peers {
		p.releaseDueAcks()
	}
}

// releaseDueAcks sends p the answers that are due. ackMu is released by defer,
// so a panic in the drain, which the persistence worker recovers, leaves the
// peer able to disconnect.
func (p *peer) releaseDueAcks() {
	p.ackMu.Lock()
	defer p.ackMu.Unlock()
	if !p.ackDone {
		p.drainAcksLocked()
	}
}

// closeWith sends a close frame and closes the connection, from any goroutine. A
// peer that cannot take the frame within closeFrameTimeout is closed without it.
func (p *peer) closeWith(code int, reason string) {
	p.inputClosed.Store(true)
	_ = p.conn.WriteControl(gws.CloseMessage, gws.FormatCloseMessage(code, reason), time.Now().Add(closeFrameTimeout))
	p.closeConn()
}
