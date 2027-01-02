package websocket

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gws "github.com/gorilla/websocket"
	"golang.org/x/time/rate"

	"github.com/reearth/ygo/awareness"
	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/encoding"
	ygsync "github.com/reearth/ygo/sync"
)

// peer is one connected WebSocket client.
type peer struct {
	conn       *gws.Conn
	wmu        sync.Mutex // serialises concurrent writes
	closed     bool       // H2: true after handleDisconnect; guarded by wmu
	room       *room
	roomName   string              // C1: name used to delete room when empty
	server     *Server             // C1: back-reference for room map cleanup
	done       chan struct{}       // H1: closed when the read loop exits
	left       chan struct{}       // closed once handleDisconnect has removed the peer from its room
	clientIDs  map[uint64]struct{} // awareness clientIDs controlled by this peer
	cidMu      sync.Mutex
	writeCh    chan []byte   // buffered queue drained by runWriter goroutine
	writerDone chan struct{} // closed when runWriter exits
	// Byte-budget accounting under wmu, kept only when writeBudget > 0, with
	// the handshake numbered handshakeFrom to handshakeTo so it stays uncharged.
	queuedBytes   int64
	enqueued      uint64
	dequeued      uint64
	handshakeFrom uint64
	handshakeTo   uint64
	writeBudget   int64         // Server.PeerWriteQueueBytes when the peer connected
	joinDone      chan struct{} // closed when OnPeerJoin returns; nil if no join hook ran
	// needsResync is set (under wmu) when a broadcast is dropped because writeCh
	// was full under SlowPeerResync. runWriter clears it and sends a full-state
	// resync once the queue drains, so the peer converges without a reconnect.
	needsResync       bool
	queueClosed       bool          // set under wmu when the frame cap or byte budget closes the peer; later frames are dropped unlogged
	closeCode         int           // #104: WS close code queued via enqueueClose or sent for a cancel cause (0 = none); see closingLocked
	closeReason       string        // #104: WS close reason accompanying closeCode
	limiter           *rate.Limiter // per-peer inbound-message rate limiter; nil = unlimited (#51)
	readOnly          bool          // sync updates do not change the room; nor does awareness, which gets an empty response, unless awarenessWhileRO
	awarenessWhileRO  bool          // ConnectionConfig.AwarenessWhileReadOnly: while readOnly, awareness is applied and relayed as a read-write peer's; set with readOnly and read on the read loop
	identity          any           // ConnectionConfig.Identity, handed to OnPeerUpdate; set and read on the read loop
	hocuspocusFraming bool          // #104: docName-prefixed framing for this connection
	inputClosed       atomic.Bool   // set before the server closes, or starts to close, the connection while the read loop runs; the read loop drops input from then on
	closeWait         bool          // the closing handshake set the read deadline; under wmu
	readEnded         bool          // the read loop has ended; under wmu
	closeStuck        *time.Timer   // see startCloseWait; under wmu
	holdsConnSlot     bool          // ServeHTTP releases the MaxConnections slot, once the socket is closed
	closeSent         atomic.Bool   // a close frame was written to the peer; see lingerClose
	// askedForRest is set from a SyncStep1 sent after a trip of
	// Server.MaxIntegrateScan until the peer's next SyncStep2.
	askedForRest atomic.Bool
	// ctx is the request context ServeHTTP served this connection on, which
	// Server.OnTokenAuthContext and Server.OnPeerJoin receive; closeConn and
	// handleDisconnect cancel it.
	ctx       context.Context
	cancelCtx context.CancelFunc

	// disconnectOnce runs handleDisconnect's teardown once when callers race,
	// such as closeConn() waking the read loop during a ctx-cancel teardown.
	disconnectOnce sync.Once

	// held is the messages OnPeerSend held, in order; heldClosed is set once the
	// peer is closing and holds no more. Both are under wmu. heldKick wakes
	// runWriter when held gains a first message.
	held       []heldMessage
	heldClosed bool
	heldKick   chan struct{}

	// The SyncStatus answers waiting under StoredAck (ack.go), guarded by
	// ackMu: the queue, the stop function of the MaxAckDelay timer for its
	// head, and ackDone, set once the queue is dropped for good.
	ackMu        sync.Mutex
	acks         []ackEntry
	ackTimerStop func() bool
	ackDone      bool
	// acksBlocked is set while due answers wait for room in writeCh; under wmu.
	acksBlocked bool
}

// readOnlyAwarenessResponse is an awareness update with no entries, sent so a
// read-only client's provider stays connected.
var readOnlyAwarenessResponse = [...]byte{byte(msgAwareness), 1, 0}

// handleMessage decodes the outer message type and dispatches accordingly.
func (p *peer) handleMessage(data []byte) {
	dec := encoding.NewDecoder(data)
	if p.hocuspocusFraming {
		docName, err := dec.ReadVarString()
		if err != nil {
			p.server.log().Debug("discarded malformed hocuspocus frame: unreadable docName",
				"room", p.roomName, "err", err)
			return
		}
		if docName != p.roomName {
			p.server.log().Debug("hocuspocus frame docName mismatch (processing anyway)",
				"room", p.roomName, "docName", docName)
		}
	}
	outerType, err := dec.ReadVarUint()
	if err != nil {
		// Debug, not Warn: the rate is attacker-controlled, so a noisier level
		// would be a log-flood vector. Still logged so an operator can see that
		// frames are being discarded (N-12).
		p.server.log().Debug("discarded malformed message: unreadable outer type",
			"room", p.roomName, "err", err)
		return
	}

	switch outerType {
	case msgSync, msgSyncReply:
		// Sync payload follows directly (no VarBytes wrapper). A SyncReply asks
		// only that a SyncStep1 not be answered with another, and this server
		// answers neither tag that way.
		payload := dec.RemainingBytes()
		subType, update, err := ygsync.ReadSyncMessage(payload)
		if err != nil {
			p.discardMalformedSync(err)
			return
		}
		if subType != ygsync.MsgSyncStep1 {
			p.applySyncUpdate(subType, update, payload)
			return
		}
		// Peer sent step-1 — send step-2 reply only to them. Read-only peers
		// may still request state (#59).
		p.answerSyncStep1(update)

	case msgAwareness:
		// Awareness payload is VarBytes-wrapped (y-websocket protocol).
		awBytes, err := dec.ReadVarBytes()
		if err != nil {
			p.server.log().Debug("discarded malformed awareness frame",
				"room", p.roomName, "err", err)
			return
		}
		if p.readOnly && !p.awarenessWhileRO {
			// A viewer cannot change shared awareness unless its connection keeps
			// it (ConnectionConfig.AwarenessWhileReadOnly), but its provider needs
			// a reply to stay connected.
			p.write(readOnlyAwarenessResponse[:])
			return
		}
		res, err := p.applyAwareness(awBytes)
		if err != nil {
			// Drop invalid awareness updates; do not broadcast.
			p.server.log().Debug("discarded unappliable awareness update",
				"room", p.roomName, "err", err)
			return
		}
		if res.Refused {
			p.server.log().Debug("refused awareness entries past a cap",
				"room", p.roomName)
		}
		if out := awarenessFanout(p.room.awareness, awBytes, res); out != nil {
			p.broadcastAwareness(out)
		}

	case msgAuth:
		p.handleAuth(dec)

	case msgQueryAwareness:
		p.sendAwareness(p.room.awareness.EncodeUpdate(nil))

	case msgStateless:
		// Hocuspocus tag 5 (#55). Arbitrary out-of-band signal addressed
		// to the server only (no broadcast). Surface to the embedding
		// application via Server.OnStateless if configured.
		payload, err := dec.ReadVarString()
		if err != nil {
			p.server.log().Debug("discarded malformed stateless frame",
				"room", p.roomName, "err", err)
			return
		}
		if hook := p.server.OnStateless; hook != nil {
			p.server.safeHook("OnStateless", func() {
				hook(StatelessInfo{Room: p.roomName, Payload: payload, IsBroadcast: false})
			})
		}

	case msgBroadcastStateless:
		// Hocuspocus tag 6 (#55). Arbitrary out-of-band signal that the
		// sender wants delivered to all other peers in the room. Re-emit
		// as a plain Stateless (tag 5) frame so the receiving clients
		// can dispatch it through the same handler they already use for
		// server-originated stateless messages — matches Hocuspocus's
		// behaviour where BroadcastStateless from one connection arrives
		// at others as Stateless.
		payload, err := dec.ReadVarString()
		if err != nil {
			p.server.log().Debug("discarded malformed broadcast-stateless frame",
				"room", p.roomName, "err", err)
			return
		}
		p.broadcast(encoding.EncodeBytes(func(enc *encoding.Encoder) {
			enc.WriteVarUint(msgStateless)
			enc.WriteVarString(payload)
		}), true)
		if hook := p.server.OnStateless; hook != nil {
			p.server.safeHook("OnStateless", func() {
				hook(StatelessInfo{Room: p.roomName, Payload: payload, IsBroadcast: true})
			})
		}

	case msgClose:
		// Hocuspocus tag 7 (#55). Graceful close with an optional VarString
		// reason. The reason is informational; the canonical Hocuspocus
		// server discards it. We read it for the log line (best effort)
		// and close the underlying connection. handleDisconnect will run
		// when the read loop notices EOF.
		reason, _ := dec.ReadVarString() // optional; silent on parse error
		p.server.log().Info("peer requested close",
			"room", p.roomName, "reason", reason)
		p.closeConn()

	case msgSyncStatus:
		// Hocuspocus tag 8 (#55). Server→client ack carrying a single
		// VarUint flag (1 = applied, 0 = not applied), which applySyncUpdate
		// sends for every SyncStep2 or Update. If a client sends one to us,
		// consume the payload silently.
		_, _ = dec.ReadVarUint()

	case msgPing:
		// Hocuspocus tag 9 (#55). Liveness check — reply with a single-byte
		// Pong frame. (gorilla/websocket's protocol-level ping/pong is
		// separate; Hocuspocus uses an application-level ping because some
		// load balancers eat the protocol frames.)
		p.write(encoding.EncodeBytes(func(enc *encoding.Encoder) {
			enc.WriteVarUint(msgPong)
		}))

	case msgPong:
		// Hocuspocus tag 10 (#55). Reply to a server-sent Ping. ygo does
		// not currently send Pings, so this is a no-op pass-through that
		// just keeps the dispatcher from dropping the frame.
	}
}

// applySyncUpdate handles a SyncStep2 or Update (update, the sync payload's
// content) that a peer sent under Sync (tag 0) or SyncReply (tag 4): it applies
// the update to the room, through Server.OnPeerUpdate when one is set, and
// broadcasts payload to the room's other peers once the room has applied it,
// unless the room already held all of it. A read-only peer's update is neither
// applied nor broadcast (#59). An update the hook refused is not broadcast, and
// the peer is then closed (see PeerUpdateHook).
//
// On a connection using Hocuspocus framing it answers every such frame with
// exactly one SyncStatus (tag 8), in the order the frames arrived, so a client
// can pair each answer with the frame it sent: 1 once the room applied the
// update; for a read-only peer, 0 for an Update, and for a SyncStep2 1 when the
// room already holds everything in it and 0 otherwise, which is how
// @hocuspocus/server answers when the update decodes. Two differences: (1) an
// update the room does not fully apply (ApplyUpdateV1 fails: its V1 bytes do
// not decode, it overflows MaxPendingItems, or it passes MaxIntegrateScan) is
// answered 0, where @hocuspocus/server answers 1, since Yjs has no pending cap
// and y-protocols swallows the decode error; 1 would tell the client the room
// holds an edit it does not. Whatever part of such an update did integrate is still broadcast,
// on either framing. (2) A read-only peer's SyncStep2 whose update does not
// decode is answered 0, where @hocuspocus/server closes with 4403, which would
// stop @hocuspocus/provider from reconnecting. A sync message whose own framing
// does not decode never reaches here: see discardMalformedSync.
//
// Under StoredAck an answer 1 waits until what it answers is stored (see
// Server.StoredAck and peer.answer); answers keep their order either way.
func (p *peer) applySyncUpdate(subType int, update, payload []byte) {
	if p.readOnly {
		if p.hocuspocusFraming {
			if subType != ygsync.MsgSyncStep2 {
				p.answer(false, 0, nil)
				return
			}
			held, seq := p.roomHoldsSeq(update)
			p.answer(held, seq, nil)
		}
		return
	}
	if subType == ygsync.MsgSyncStep2 {
		p.askedForRest.Store(false)
	}
	applied, res, closeWith := p.applyPeerUpdate(update)
	if !applied {
		p.answer(false, 0, nil)
		if closeWith != nil {
			p.enqueueClose(closeWith.Code, closeWith.Reason)
		}
		return
	}
	if !res.Held {
		p.broadcastSync(payload)
	}
	if res.Parked && subType == ygsync.MsgUpdate {
		// An Update is one local transaction of its sender, which waits on
		// content the room lacks: answered once the room holds all of it.
		p.answer(true, 0, update)
		return
	}
	if res.Parked && p.server.storedAck() {
		// A SyncStep2 carries the sender's own pending structs, which may never
		// complete; its own edits integrated, so it is answered for them.
		p.server.ackEvent(p.roomName, AckStep2ParkedRemainder, 0)
	}
	p.answer(true, res.Seq, nil)
}

// errRoomClosed refuses an update to a room CloseRoom has removed.
var errRoomClosed = errors.New("ygo/websocket: room closed")

// applyToRoom applies update to the room's document and reports whether the
// room already held all of it and, under StoredAck, whether any of it is left
// parked and which commit number covers it (crdt.ApplyUpdateV1Seq). An update
// that fails partway can leave part of itself in the room, integrated or
// parked; applyToRoom then broadcasts that part, and only that part, to the
// room's other peers. When the bound stopped it and that part is not empty, it
// also sends the peer a SyncStep1 so its client answers with the rest; it asks
// again only once the peer has sent a SyncStep2.
func (p *peer) applyToRoom(update []byte) (crdt.AppliedUpdate, error) {
	rm := p.room
	rm.mu.Lock()
	if rm.closed {
		rm.mu.Unlock()
		return crdt.AppliedUpdate{}, errRoomClosed
	}
	rm.applying++
	rm.mu.Unlock()
	defer func() {
		rm.mu.Lock()
		rm.applying--
		rm.mu.Unlock()
	}()
	defer rm.sendDrained(&delivery{origin: p, update: update})()
	opts := crdt.ApplyOptions{MaxIntegrateScan: p.server.MaxIntegrateScan}
	var res crdt.AppliedUpdate
	var err error
	if p.server.storedAck() {
		res, err = crdt.ApplyUpdateV1Seq(p.room.doc, update, p, opts)
	} else {
		res.Landed, res.Held, err = crdt.ApplyUpdateV1With(p.room.doc, update, p, opts)
	}
	if err != nil && res.Landed != nil {
		p.broadcastSync(ygsync.EncodeUpdate(res.Landed))
		if errors.Is(err, crdt.ErrIntegrateScanBudget) && p.askedForRest.CompareAndSwap(false, true) {
			p.sendSync(ygsync.EncodeSyncStep1(rm.doc))
		}
	}
	return res, err
}

// roomHoldsSeq reports whether the room's document already holds everything
// the V1 update carries, with the commit number read under the same lock (see
// crdt.DocContainsUpdateV1Seq). An update that does not decode is not held.
func (p *peer) roomHoldsSeq(update []byte) (bool, uint64) {
	held, seq, err := crdt.DocContainsUpdateV1Seq(p.room.doc, update)
	if err != nil {
		p.server.log().Debug("read-only sync message does not decode",
			"room", p.roomName, "err", err)
		return false, 0
	}
	return held, seq
}

// sendSyncStatus writes a SyncStatus (tag 8) frame carrying 1 when applied is
// true and 0 otherwise, on a connection using Hocuspocus framing only:
// y-websocket clients do not know tag 8.
func (p *peer) sendSyncStatus(applied bool) {
	if !p.hocuspocusFraming {
		return
	}
	var flag uint64
	if applied {
		flag = 1
	}
	p.write(encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(msgSyncStatus)
		enc.WriteVarUint(flag)
	}))
}

// discardMalformedSync drops a Sync or SyncReply frame whose sync message
// does not decode. On a connection using Hocuspocus framing it also closes
// the connection with 1002 (protocol error) and sends no SyncStatus: the frame
// can be paired with no answer, so the client's pairing ends with the
// connection. @hocuspocus/server 2.15.3 differs: on a read-write connection it
// answers a truncated SyncStep2 or Update with SyncStatus(1), because
// y-protocols catches the read error along with the apply error, and it
// answers 0 or closes with 4403 for the other frames it cannot read. An answer
// of 1 would acknowledge an edit the room never saw, and 4403 would stop
// @hocuspocus/provider from reconnecting.
func (p *peer) discardMalformedSync(err error) {
	p.server.log().Debug("discarded malformed sync message",
		"room", p.roomName, "err", err)
	if p.hocuspocusFraming {
		p.enqueueClose(gws.CloseProtocolError, "malformed sync message")
	}
}

// handleAuth processes a Hocuspocus in-band Auth (tag 2) sub-message. No-op
// when Server.OnTokenAuth and Server.OnTokenAuthContext are both nil
// (backward compatible with the legacy silent-ignore behavior).
func (p *peer) handleAuth(dec *encoding.Decoder) {
	hookName, hook := "OnTokenAuthContext", p.server.OnTokenAuthContext
	if hook == nil {
		legacy := p.server.OnTokenAuth
		if legacy == nil {
			return
		}
		hookName = "OnTokenAuth"
		hook = func(_ context.Context, room, token string) (ConnectionConfig, error) { return legacy(room, token) }
	}
	subType, err := dec.ReadVarUint()
	if err != nil || subType != authTypeToken {
		return // only client Token(0) sub-messages are actionable
	}
	token, err := dec.ReadVarString()
	if err != nil {
		p.server.log().Debug("discarded malformed auth token frame", "room", p.roomName, "err", err)
		return
	}

	cfg, authErr := p.safeTokenAuth(hookName, hook, token)
	if authErr != nil {
		p.write(encodeAuthMessage(authTypePermissionDenied, authErr.Error()))
		// Full error text goes in the PermissionDenied data frame above; the
		// WS close frame uses a short constant reason because control frames
		// cap the payload at 125 bytes (a long reason would drop the close).
		p.enqueueClose(wsCodeUnauthorized, wsReasonUnauthorized)
		return
	}

	// safe: all three are only read on this read-loop goroutine
	p.readOnly, p.awarenessWhileRO, p.identity = cfg.ReadOnly, cfg.AwarenessWhileReadOnly, cfg.Identity
	if p.readOnly && !p.awarenessWhileRO {
		p.removeOwnAwareness() // the peer can no longer update or remove it
	}
	scope := "read-write"
	if cfg.ReadOnly {
		scope = "readonly"
	}
	p.write(encodeAuthMessage(authTypeAuthenticated, scope))
}

// safeTokenAuth calls hook, converting a panic into a denial.
func (p *peer) safeTokenAuth(hookName string, hook func(context.Context, string, string) (ConnectionConfig, error), token string) (cfg ConnectionConfig, err error) {
	defer func() {
		if r := recover(); r != nil {
			p.server.log().Warn(hookName+" panicked; denying", "room", p.roomName, "panic", r)
			cfg = ConnectionConfig{}
			err = fmt.Errorf("authentication error")
		}
	}()
	return hook(p.ctx, p.roomName, token)
}

// encodeAuthMessage builds a tag-2 auth reply: VarUint(msgAuth) VarUint(sub)
// VarString(s). docName framing (if enabled) is applied later in writeToConn.
//
// s is app-supplied (an OnTokenAuth hook's error text via authErr.Error(), or
// the "read-write"/"readonly" scope label) and this runs on a live connection
// goroutine. WriteVarString now panics on invalid UTF-8 (#209/Task 1), but an
// application returning a malformed error string is not this library's fault
// to crash a goroutine over, nor severe enough to warrant dropping the peer's
// connection the way a genuine protocol violation would. So this is the one
// place in the UTF-8 validation work that COERCES instead of rejecting:
// strings.ToValidUTF8 repairs the string in place (U+FFFD for bad runs),
// keeping the diagnostic readable and the connection alive. Do not "fix" this
// inconsistency with roomname.Valid's reject-outright rule — that guards a
// wire/relay identifier, this guards a live goroutine against an
// application's own string.
func encodeAuthMessage(subType uint64, s string) []byte {
	s = strings.ToValidUTF8(s, "�")
	return encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(msgAuth)
		enc.WriteVarUint(subType)
		enc.WriteVarString(s)
	})
}

// enqueueClose queues a WS close (with an application close code) AFTER any
// frames already in writeCh. The close control frame is emitted by runWriter
// on the writer goroutine, preserving ordering (a preceding PermissionDenied
// data frame is flushed first) and the single-writer invariant. A nil sentinel
// on writeCh signals runWriter to close. From the call on, the read loop
// handles no further frame from this peer, including ones it has already
// received: the close means nothing more from the connection lands.
//
// Callers MUST invoke enqueueClose only from the peer's own read-loop
// goroutine (the same goroutine that runs the deferred handleDisconnect).
// Unlike write()/broadcast(), which hold wmu across both the closed-check and
// the writeCh send, enqueueClose releases wmu before the send below: its
// full-queue fallback calls sendCloseFrame(), which re-locks wmu, and
// sync.Mutex is not reentrant, so holding wmu across the send would deadlock
// on that path. Because handleDisconnect (the sole close(p.writeCh) site)
// runs sequentially after enqueueClose's caller on the same goroutine, this
// send can never race the channel close today.
func (p *peer) enqueueClose(code int, reason string) {
	p.inputClosed.Store(true)
	p.wmu.Lock()
	if p.closed {
		p.wmu.Unlock()
		return
	}
	p.closeCode = code
	p.closeReason = reason
	p.closeHeldLocked()
	p.wmu.Unlock()

	func() {
		defer func() {
			if recover() != nil {
				// writeCh already closed by handleDisconnect (a future
				// cross-goroutine misuse) — close directly instead of
				// panicking.
				p.sendCloseFrame()
			}
		}()
		select {
		case p.writeCh <- nil:
		default:
			// Queue full: the close frame goes out now, ahead of the queued
			// frames, which are never written after it (see writeToConn),
			// and the closing handshake still runs.
			p.sendCloseFrame()
		}
	}()
}

// closeHandshakeTimeout is how long a peer sent a close frame has to answer with
// its own. The peer keeps its place in its room until then, so this is short; a
// peer still reading what came before the frame is then lingered (lingerClose).
const closeHandshakeTimeout = 5 * time.Second

// lingerTimeout is how long lingerClose waits for the peer to close.
const lingerTimeout = 10 * time.Second

// sendCloseFrame writes the queued close frame and leaves the connection to the
// closing handshake (RFC 6455, section 1.4): the read loop drops input until the
// peer's close frame arrives or closeHandshakeTimeout passes. Closing the socket
// at once would reset it if the peer is still sending, and the reset discards
// the frame. Called only from runWriter or enqueueClose's full-queue fallback.
func (p *peer) sendCloseFrame() {
	p.wmu.Lock()
	code, reason := p.closeCode, p.closeReason
	p.wmu.Unlock()
	if code == 0 || !p.writeClose(code, reason, p.server.peerWriteTimeout()) || p.startCloseWait() != nil {
		p.closeConn()
	}
}

// writeClose writes a close frame ahead of any queued frame, unless one was
// already sent, and reports whether the closing handshake has begun. From the
// call on nothing is queued for the peer and its input is dropped. It does
// nothing once the read loop has ended (endReading). Callers do not hold wmu.
func (p *peer) writeClose(code int, reason string, timeout time.Duration) bool {
	p.inputClosed.Store(true)
	p.wmu.Lock()
	if p.closeCode == 0 {
		if p.readEnded {
			p.wmu.Unlock()
			return false
		}
		p.closeCode, p.closeReason = code, reason
	}
	p.closeHeldLocked()
	p.wmu.Unlock()
	if p.cancelCtx != nil {
		p.cancelCtx()
	}
	err := p.conn.WriteControl(gws.CloseMessage,
		gws.FormatCloseMessage(code, reason), time.Now().Add(timeout))
	if err != nil && !errors.Is(err, gws.ErrCloseSent) {
		return false
	}
	p.closeSent.Store(true)
	return true
}

// startCloseWait gives the peer closeHandshakeTimeout to answer; the read
// loop's own deadlines no longer apply (setReadDeadline). Should the read loop or
// its teardown be blocked then, in a hook or on ackMu, a timer closes the socket.
func (p *peer) startCloseWait() error {
	p.wmu.Lock()
	p.closeWait = true
	if p.closeStuck == nil && !p.readEnded {
		p.closeStuck = time.AfterFunc(closeHandshakeTimeout+closeFrameTimeout, p.closeConn)
	}
	err := p.conn.SetReadDeadline(time.Now().Add(closeHandshakeTimeout))
	p.wmu.Unlock()
	if err == nil {
		// MaxAckDelay must not cut the handshake. Last, since an ack check can
		// hold ackMu as long as a transaction on the document.
		p.dropAcks()
	}
	return err
}

// endReading marks the read loop ended, after which no close with a code
// begins, and reports whether one has.
func (p *peer) endReading() (closing bool) {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	p.readEnded = true
	return p.closingLocked() || p.closeSent.Load()
}

// stopCloseStuck stops startCloseWait's timer.
func (p *peer) stopCloseStuck() {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	if p.closeStuck != nil {
		p.closeStuck.Stop()
	}
}

// setReadDeadline sets the read loop's deadline unless the closing handshake
// has set its own, which another goroutine can do at any time.
func (p *peer) setReadDeadline(t time.Time) error {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	if p.closeWait {
		return nil
	}
	return p.conn.SetReadDeadline(t)
}

// closeWith closes the peer with a code from any goroutine but its read loop,
// and waits until the read loop ends. A peer that cannot take the frame within
// closeFrameTimeout is closed without it, and one whose read loop outlasts the
// handshake, blocked in a hook, is closed then.
func (p *peer) closeWith(code int, reason string) {
	if !p.writeClose(code, reason, closeFrameTimeout) || p.startCloseWait() != nil {
		p.closeConn()
		return
	}
	stuck := time.NewTimer(closeHandshakeTimeout + closeFrameTimeout)
	defer stuck.Stop()
	select {
	case <-p.done:
	case <-p.server.shutdownCh:
		p.closeConn()
	case <-stuck.C:
		p.closeConn()
	}
}

// lingerClose ends the connection of a peer that did not answer a close frame
// in time, without the reset that would discard what it has yet to read: it
// shuts the write side, then drops input until the peer closes, lingerTimeout
// passes or the server shuts down. Over TLS CloseWrite sends only close_notify,
// which ends the stream for the peer too.
func (p *peer) lingerClose() { linger(p.conn.NetConn(), p.server.shutdownCh) }

func linger(nc net.Conn, shutdown <-chan struct{}) {
	defer func() { _ = nc.Close() }()
	// Before CloseWrite, which over TLS can block on a peer that reads nothing.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-shutdown:
			// Under TLS, whose own Close waits for a blocked CloseWrite.
			raw := nc
			if t, ok := nc.(*tls.Conn); ok {
				raw = t.NetConn()
			}
			_ = raw.Close()
		case <-done:
		}
	}()
	half, ok := nc.(interface{ CloseWrite() error })
	if !ok || half.CloseWrite() != nil {
		return
	}
	if nc.SetReadDeadline(time.Now().Add(lingerTimeout)) == nil {
		_, _ = io.Copy(io.Discard, nc)
	}
}

// readFailed notes why the read loop ended. For a frame over the read limit
// gorilla has already written the close frame, 1009.
func (p *peer) readFailed(err error) (answered bool) {
	if errors.Is(err, gws.ErrReadLimit) {
		p.inputClosed.Store(true)
		p.closeSent.Store(true)
	}
	var closed *gws.CloseError
	return errors.As(err, &closed)
}

// closingLocked reports, with wmu held, whether a close frame is queued for the
// peer or was sent. Nothing more is queued then: RFC 6455 (section 5.5.1) allows
// no data frame after it, and the frames would close the peer as a slow one.
func (p *peer) closingLocked() bool {
	return p.closeCode != 0
}

// applyAwareness applies an awareness frame from this peer, recording which
// client IDs it owns so they can be removed when it disconnects. Each entry is
// judged against Server.MaxAwarenessClientsPerConn as the room applies it,
// under the awareness lock, so the verdict uses the outcome the entry really
// has. An entry asserting state for a client that is not live, on behalf of a
// connection that does not already own it, is an introduction: it takes a
// slot, and is refused when none is free. A client that stops being live
// releases its slot.
func (p *peer) applyAwareness(payload []byte) (awareness.ApplyResult, error) {
	limit := p.server.maxAwarenessClientsPerConn()
	localID := p.room.awareness.ClientID()
	pruned := false
	admit := func(e awareness.AdmitEntry, isLive func(uint64) bool) bool {
		p.cidMu.Lock()
		defer p.cidMu.Unlock()
		_, owned := p.clientIDs[e.ClientID]
		if limit < 0 {
			// Gate disabled: track every ID applied, up to the ceiling that
			// bounds the removal slice handleDisconnect builds.
			if !owned && len(p.clientIDs) < maxAwarenessClientsPerPeer {
				p.clientIDs[e.ClientID] = struct{}{}
			}
			return true
		}
		switch {
		case !e.Live:
			delete(p.clientIDs, e.ClientID)
		case e.ClientID == localID:
			// The room's own client cannot be removed from the wire, so a
			// peer claiming it would leave presence nobody can retire.
			return false
		case e.WasLive || owned:
			// Updating a live client, or re-asserting one this connection
			// already answers for, introduces nothing.
		default:
			if len(p.clientIDs) >= limit && !pruned {
				// Owned clients can stop being live without this connection's
				// say (expiry, another peer's null); drop those before refusing.
				// Within one frame only its own entries change liveness, and
				// they release their slots above, so once per frame suffices.
				pruned = true
				for id := range p.clientIDs {
					if !isLive(id) {
						delete(p.clientIDs, id)
					}
				}
			}
			if len(p.clientIDs) >= limit {
				return false
			}
			p.clientIDs[e.ClientID] = struct{}{}
		}
		return true
	}
	return p.room.awareness.ApplyUpdateWith(payload, p, awareness.ApplyOptions{Admit: admit})
}

// awarenessFanout returns what to forward of an applied awareness frame: the
// frame itself when the room applied it exactly as sent, otherwise the room's
// state for only the clients it applied, so nothing the room refused or
// dropped reaches anyone. Nil means there is nothing to forward.
func awarenessFanout(aw *awareness.Awareness, frame []byte, res awareness.ApplyResult) []byte {
	if !res.Refused && !res.Altered {
		return frame
	}
	if len(res.Applied) == 0 {
		return nil
	}
	seen := make(map[uint64]struct{}, len(res.Applied))
	ids := make([]uint64, 0, len(res.Applied))
	for _, id := range res.Applied {
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	return aw.EncodeUpdate(ids)
}

// handleDisconnect removes the peer from the room and broadcasts awareness
// removal for all clientIDs the peer owned.
//
// disconnectOnce ensures the full teardown body runs at most once even when
// multiple callers race — e.g. broadcast()'s closeConn() waking the read loop
// while the ctx-cancel goroutine concurrently reaches this point.
func (p *peer) handleDisconnect(ctx context.Context) {
	p.disconnectOnce.Do(func() {
		// Before the waits below, so a join hook waiting on it returns now.
		if p.cancelCtx != nil {
			p.cancelCtx()
		}

		p.dropAcks()
		p.stopCloseStuck()

		// H2: mark closed so concurrent broadcast writes skip this peer.
		// Close writeCh after marking closed so runWriter can drain and exit.
		// Both operations are done under wmu so broadcast() sees a consistent
		// state (closed=true is visible before writeCh is closed).
		p.wmu.Lock()
		p.closed = true
		p.closeHeldLocked()
		close(p.writeCh)
		p.wmu.Unlock()

		// Wait for the per-peer writer goroutine to fully exit before we touch
		// the connection in the teardown path. The writer will see the closed
		// channel and exit cleanly.
		<-p.writerDone

		rm := p.room

		// Acquire both locks (server map first, then room) to atomically remove
		// the peer and, if the room is now empty, delete the room from the server
		// map and stop the persistence goroutine. This prevents a TOCTOU race
		// where a new peer joins between the emptiness check and room deletion,
		// which would fork the logical document into two rooms.
		p.server.rmu.Lock()
		rm.mu.Lock()
		delete(rm.peers, p)
		rm.epoch++
		empty := len(rm.peers) == 0
		epoch := rm.epoch
		if empty {
			rm.lastPeerHooks++
		}
		rm.mu.Unlock()
		p.server.rmu.Unlock()
		if p.left != nil {
			close(p.left)
		}

		// Before any eviction below stops the relay lane, and guarded so that an
		// embedder's panicking observer cannot end the teardown.
		p.server.safeHook("awareness observer", p.removeOwnAwareness)

		// After close(p.left): a join hook may be inside a CloseRoom that waits
		// for this peer to leave.
		if p.joinDone != nil {
			<-p.joinDone
		}
		if hook := p.server.OnPeerLeave; hook != nil {
			p.server.safeHook("OnPeerLeave", func() { hook(ctx, p.info()) })
		}

		// Release semaphore slots now that the peer has left. These run
		// regardless of the eviction decision below.
		if rm.peerSem != nil {
			rm.peerSem.Release(1)
		}
		if sem := p.server.connSemaphore(); sem != nil && !p.holdsConnSlot {
			sem.Release(1)
		}

		// roomEvicted distinguishes "we were the path that removed rm from
		// s.rooms" from "rm was already gone (CloseRoom won the race)".
		// Only the evicting path fires OnUnloadDocument — without this
		// guard a concurrent CloseRoom + last-peer-disconnect double-fires
		// the hook on the same room name. (#93 self-review B1.)
		roomEvicted := false

		// FLUSH-BEFORE-EVICT (#175 follow-up). When the room is now empty, make
		// the pending coalesced batch durable BEFORE evicting the room from
		// s.rooms — while the worker is still alive and the room is still
		// discoverable. A quick reconnect then either finds this warm room or
		// reads an up-to-date store, never a stale one. We must NOT close
		// persistStop for this flush: closing it triggers the worker's own
		// exit-flush, but a reconnect can beat that; the flushReq path is what
		// guarantees durability-while-discoverable. Guard against a worker that
		// already exited (e.g. CloseRoom raced us) via the persistDone branch.
		//
		// The ack is a real durability barrier: flushOK is true only if the batch
		// was actually persisted. On failure we ABORT eviction below — keeping the
		// room + worker alive so the retained batch is retried on the next teardown
		// / Shutdown, and a reconnect meanwhile finds the warm in-memory doc rather
		// than reloading a stale store (which would silently lose the edit).
		// CRITICAL: no lock (rmu / rm.mu) may be held across the send/ack; the ack
		// is buffered (cap 1) so the worker never blocks reporting the result.
		flushOK := true
		if empty && rm.flushReq != nil {
			ack := make(chan bool, 1)
			select {
			case rm.flushReq <- ack:
				flushOK = <-ack
			case <-rm.persistDone:
				// Worker already gone (raced by CloseRoom/shutdown); its exit-flush
				// handled durability best-effort. Leave flushOK true so eviction can
				// still finish tearing down this defunct room.
			}
		}

		// Re-check emptiness under the locks and evict only if still empty AND the
		// flush persisted: a peer may have reconnected during the (possibly slow)
		// flush above, or the flush may have failed. evict gates both the
		// persistStop close and the persistDone wait so they stay consistent —
		// when we abort (flush failed) the worker stays alive and we must NOT wait
		// on persistDone (it would block forever).
		//
		// IDLE RESIDENCY (#183). When Server.RoomIdleTimeout > 0, a still-empty
		// room whose flush succeeded is NOT evicted: instead we stamp
		// rm.idleSince and leave it resident (persistStop stays open, worker
		// stays alive) so a rejoin reuses the warm in-memory doc with no
		// reload. This only changes what happens on the safe (flushOK) path;
		// a flush failure still leaves the room alive exactly as before
		// (evict stays false), matching pre-#183 behaviour, and does NOT stamp
		// idleSince — an unflushed room isn't safely idle. RoomIdleTimeout==0
		// evicts when stillEmpty && flushOK and no caller is inside the room.
		stillEmpty := false
		evict := false
		handOff := false
		if empty {
			idleTimeout := p.server.RoomIdleTimeout
			p.server.rmu.Lock()
			rm.mu.Lock()
			stillEmpty = len(rm.peers) == 0
			if stillEmpty && flushOK {
				if idleTimeout > 0 {
					rm.idleSince = time.Now()
				} else if rm.inflight == 0 && rm.epoch == epoch && rm.lastPeerHooks == 1 {
					evict = true // only this leave's OnLastPeer is pending
				} else {
					// A caller inside the room would lose its later writes, and one
					// that left during the flush may have missed it, so the room is
					// handed on once OnLastPeer has run.
					handOff = true
				}
			}
			if evict {
				if current, stillIn := p.server.rooms[p.roomName]; stillIn && current == rm {
					delete(p.server.rooms, p.roomName)
					roomEvicted = true
				}
				if rm.persistStop != nil {
					select {
					case <-rm.persistStop:
						// already closed by CloseRoom
					default:
						close(rm.persistStop)
					}
				}
			}
			rm.mu.Unlock()
			p.server.rmu.Unlock()

			// Wait for the persistence goroutine to drain and exit before the
			// room reference becomes garbage. Only wait when we actually evicted
			// (closed persistStop, or found it already closed by CloseRoom):
			// otherwise the worker is still running (a peer rejoined, or we aborted
			// on flush failure) and this would block forever.
			if evict && rm.persistDone != nil {
				<-rm.persistDone
			}
		}

		// #60 — Fire lifecycle hooks AFTER locks released and persistence
		// drain finished. OnLastPeer signals the 1→0 transition; the room
		// may or may not also be evicted (eviction is currently eager but
		// could become lazy in a future release). OnUnloadDocument fires
		// only when we were the path that actually evicted the room from
		// the server map (roomEvicted) — otherwise CloseRoom raced us and
		// has already / will already fire it. Both hooks are panic-safe.
		if empty {
			if hook := p.server.OnLastPeer; hook != nil {
				p.server.safeHook("OnLastPeer", func() {
					hook(context.Background(), p.roomName)
				})
			}
		}
		if empty {
			rm.mu.Lock()
			rm.lastPeerHooks--
			handOff = handOff || (rm.evictPending && rm.lastPeerHooks == 0)
			rm.mu.Unlock()
		}
		if handOff { // after OnLastPeer, which fires before OnUnloadDocument
			p.server.deferEagerReap(p.roomName, rm)
		}
		if roomEvicted {
			// Stop the awareness auto-expiry goroutine (if any) so it doesn't
			// outlive the room. Idempotent; no-op when expiry was never started.
			rm.awareness.Destroy()
			p.server.teardownRelayRoom(rm, p.roomName)
			if hook := p.server.OnUnloadDocument; hook != nil {
				p.server.safeHook("OnUnloadDocument", func() {
					hook(context.Background(), p.roomName)
				})
			}
		}
	})
}

// removeOwnAwareness removes the presence of this peer's clients and tells the
// room, keeping any whose removal lost to a newer update for a later call.
func (p *peer) removeOwnAwareness() {
	p.cidMu.Lock()
	clientIDs := make([]uint64, 0, len(p.clientIDs))
	for id := range p.clientIDs {
		clientIDs = append(clientIDs, id)
	}
	p.cidMu.Unlock()
	if len(clientIDs) == 0 {
		return
	}
	removalBytes := encodeAwarenessRemoval(p.room.awareness, clientIDs)
	if removalBytes == nil {
		return
	}
	if err := p.room.awareness.ApplyUpdate(removalBytes, nil); err != nil {
		p.server.log().Warn("apply removal awareness failed", "room", p.roomName, "err", err)
	}
	live := p.room.awareness.GetStates()
	p.cidMu.Lock()
	for _, id := range clientIDs {
		if _, ok := live[id]; !ok {
			delete(p.clientIDs, id)
		}
	}
	p.cidMu.Unlock()
	p.broadcastAwareness(removalBytes)
}

// encodeAwarenessRemoval builds a raw awareness update that marks the given
// client IDs as removed (null state), at each client's CURRENT clock as the
// room's shared Awareness sees it — deliberately NOT incremented (#226).
//
// An earlier version bumped by one, on the (wrong) assumption that a
// removal needs a fresh clock to be admitted. It does not: Awareness.
// ApplyUpdate's equal-clock rule already accepts a null entry at the SAME
// clock as an existing active one ("equal clock + null + currently-active
// -> accept" — see that method's doc and its #73 vector C2 comment) — every
// id reaching this function came from aw.GetStates(), which only returns
// active entries, so that gate is satisfied as-is. Bumping past it instead
// created a real bug: a disconnecting client's rejoin heartbeat (Awareness.
// Heartbeat) ALSO bumps by exactly one, from that client's own last-known
// clock — which, absent any intervening update, is the identical base this
// function reads from aw.GetStates(). The removal and the rejoin then
// landed on the SAME clock, and at an equal clock ApplyUpdate always favors
// the null side over an active one no matter which arrives first at a
// given peer — so a client that disconnected and immediately rejoined had
// its genuine reappearance silently suppressed everywhere else in the room.
// Leaving the clock unbumped removes the tie entirely: the rejoin's own
// bump is now strictly newer than the removal in every case, and
// ApplyUpdate's ordinary newer-clock path (not the equal-clock one) admits
// it unconditionally, regardless of arrival order. See
// TestUnit_EncodeAwarenessRemoval_UnbumpedSurvivesRejoinTie.
//
// This also matches y-protocols' removeAwarenessStates: it bumps the clock
// only when the removed client IS the awareness instance's own local
// client (a self-transition, mirrored here by Awareness.ApplyUpdate's
// separate self-state-protection path); for every other client — exactly
// this function's case, synthesising a removal on ANOTHER client's behalf —
// it just deletes the entry and leaves the clock alone.
func encodeAwarenessRemoval(aw *awareness.Awareness, clientIDs []uint64) []byte {
	states := aw.GetStates()
	var toRemove []struct {
		id    uint64
		clock uint64
	}
	for _, id := range clientIDs {
		if cs, ok := states[id]; ok {
			toRemove = append(toRemove, struct {
				id    uint64
				clock uint64
			}{id, cs.Clock})
		}
	}
	if len(toRemove) == 0 {
		return nil
	}
	return encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(uint64(len(toRemove)))
		for _, item := range toRemove {
			enc.WriteVarUint(item.id)
			enc.WriteVarUint(item.clock)
			enc.WriteVarString("null")
		}
	})
}

// syncFrame wraps a sync message as a frame (outer type 0, raw payload).
func syncFrame(syncMsg []byte) []byte {
	return encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(msgSync)
		enc.WriteRaw(syncMsg) // sync payload is NOT VarBytes-wrapped
	})
}

// awarenessFrame wraps an awareness message as a frame (outer type 1,
// VarBytes payload).
func awarenessFrame(awMsg []byte) []byte {
	return encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(msgAwareness)
		enc.WriteVarBytes(awMsg) // awareness payload IS VarBytes-wrapped
	})
}

// sendSync writes a sync message (outer type 0, raw payload) to this peer.
func (p *peer) sendSync(syncMsg []byte) {
	p.write(syncFrame(syncMsg))
}

// sendAwareness writes an awareness message (outer type 1, VarBytes payload)
// to this peer.
func (p *peer) sendAwareness(awMsg []byte) {
	p.write(awarenessFrame(awMsg))
}

// broadcastSync sends a sync message to all OTHER peers in the room.
func (p *peer) broadcastSync(syncMsg []byte) {
	p.broadcast(encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(msgSync)
		enc.WriteRaw(syncMsg)
	}), true)
}

// broadcastAwareness sends an awareness update to every current room peer, including its sender.
func (p *peer) broadcastAwareness(awMsg []byte) {
	p.broadcast(encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(msgAwareness)
		enc.WriteVarBytes(awMsg)
	}), false)
}

// broadcast enqueues data for delivery to peers in the room. If excludeSelf
// is true, the calling peer is excluded.
//
// When a target peer's writeCh is full (slow peer, dead connection, or
// receiver lagging), the peer is disconnected rather than dropping the
// message. This matches Rust yrs-warp's bounded-broadcast pattern: a
// dropped message would leave the peer with a silent gap in their sync
// stream that only resolves on the next exchange. Disconnecting forces
// a reconnect-and-resync flow which the CRDT's pending-structs
// machinery handles cleanly.
//
// A target past Server.PeerWriteQueueBytes is closed before the frame cap is
// checked (see enqueueLocked).
func (p *peer) broadcast(data []byte, excludeSelf bool) {
	p.room.mu.Lock()
	targets := make([]*peer, 0, len(p.room.peers))
	for other := range p.room.peers {
		if excludeSelf && other == p {
			continue
		}
		targets = append(targets, other)
	}
	p.room.mu.Unlock()

	for _, other := range targets {
		// Guard against sending to a closed channel: check p.closed under
		// wmu before attempting the channel send. handleDisconnect sets closed
		// under wmu before closing writeCh, so this is race-free. A closing
		// peer is skipped too (closingLocked).
		other.wmu.Lock()
		if other.closed || other.queueClosed || other.closingLocked() {
			other.wmu.Unlock()
			continue
		}
		if full := other.enqueueLocked(data, "broadcast", false); full {
			// Queue full.
			if p.server.SlowPeerPolicy == SlowPeerResync {
				// Drop this stale delta and flag an in-place resync; runWriter
				// sends a full-state SyncStep2 once the queue drains, so the peer
				// converges without a reconnect.
				other.needsResync = true
				p.server.log().Debug("peer write queue full; scheduling in-place resync",
					"room", other.roomName,
					"queueSize", cap(other.writeCh))
			} else {
				// Disconnect the slow peer; the read loop runs handleDisconnect.
				p.server.log().Warn("peer write queue full; closing slow peer",
					"room", other.roomName,
					"queueSize", cap(other.writeCh))
				other.closeQueueLocked()
			}
		}
		other.wmu.Unlock()
	}
}

// write enqueues a raw binary message for delivery to this peer via the
// per-peer writer goroutine. H2: skips the write if the peer has already
// been marked closed, or is closing (closingLocked). If the queue is full the
// peer is disconnected: a dropped handshake reply (sendSync / sendAwareness)
// leaves the remote peer hung waiting for a response it will never receive.
// Closing the connection forces a reconnect-and-resync, matching the broadcast
// contract.
// A frame over Server.PeerWriteQueueBytes closes it too (see enqueueLocked).
func (p *peer) write(data []byte) {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	p.writeLocked(data, false)
}

// writeLocked is write with wmu held, leaving handshake frames outside the
// byte budget.
func (p *peer) writeLocked(data []byte, handshake bool) {
	if p.closed || p.queueClosed || p.closingLocked() {
		return
	}
	if full := p.enqueueLocked(data, "direct send", handshake); full {
		// Queue full during a direct send (e.g. handshake reply) — disconnect.
		// Unlike a silent drop, closing the connection lets the CRDT
		// pending-structs machinery recover via reconnect-and-resync.
		p.server.log().Warn("peer write queue full during direct send; closing peer",
			"room", p.roomName,
			"queueSize", cap(p.writeCh))
		p.closeQueueLocked()
	}
}

// closeConn closes the connection and makes the read loop drop unhandled
// input, since a reconnecting client sends its updates again.
func (p *peer) closeConn() {
	p.inputClosed.Store(true)
	if p.cancelCtx != nil {
		p.cancelCtx()
	}
	_ = p.conn.Close()
}

// closeQueueLocked closes a peer whose write queue overflowed, with wmu held,
// and marks it so that the overflow is logged once.
func (p *peer) closeQueueLocked() {
	p.queueClosed = true
	p.closeHeldLocked()
	p.closeConn()
}

// runWriter is the dedicated per-peer broadcast writer, serialising writeCh
// to the connection until writeCh closes or a write fails. With
// Server.OnPeerSend set it also moves the messages the hook held into
// writeCh as their waits close (nextFrame).
//
// This pattern mirrors Rust yrs-warp's per-peer sink task. It replaces
// the previous "spawn one goroutine per peer per broadcast" model, which
// produced unbounded goroutine churn under high broadcast cardinality
// and had no backpressure mechanism.
func (p *peer) runWriter() {
	defer close(p.writerDone)
	for {
		data, ok := p.nextFrame()
		if !ok {
			return
		}
		if data == nil {
			// close-directive sentinel (#104 G1): flush is done; emit the WS
			// close control frame on this goroutine, then stop.
			p.sendCloseFrame()
			return
		}
		if p.writeBudget > 0 {
			p.wmu.Lock()
			p.creditLocked(len(data))
			p.wmu.Unlock()
		}
		if !p.writeToConn(data) {
			return
		}
		p.resumeAcks()

		// SlowPeerResync: if a broadcast was dropped while this peer was behind,
		// resync it now that the backlog has drained. Gated on the policy so the
		// default SlowPeerDisconnect path takes no extra lock per write.
		// SlowPeerPolicy, like the other Server config fields, is expected to be
		// set before ServeHTTP and not mutated while serving, so this read is
		// unsynchronised.
		if p.server.SlowPeerPolicy == SlowPeerResync && !p.maybeResync() {
			return
		}
	}
}

// writeToConn performs one conn write for the runWriter goroutine. wmu is held
// only long enough to read the closed flag; the (possibly blocking) WriteMessage
// runs WITHOUT wmu so that a slow peer cannot stall broadcast(), which must take
// the same wmu to enqueue frames for OTHER peers. This is safe because runWriter
// is the sole goroutine that ever calls conn.WriteMessage (all sends funnel
// through writeCh), and gorilla/websocket permits conn.Close() — used by the
// disconnect path and teardown — to run concurrently with a write. Returns false
// when the writer goroutine should exit. A write refused because a close frame
// went out first is left to that close's handshake.
//
// A failed write closes the connection with closeConn, because gorilla's read
// side outlives a write timeout and would keep the peer in its room.
func (p *peer) writeToConn(data []byte) bool {
	p.wmu.Lock()
	closed := p.closed
	p.wmu.Unlock()
	if closed {
		return false
	}
	if p.hocuspocusFraming {
		data = encoding.EncodeBytes(func(enc *encoding.Encoder) {
			enc.WriteVarString(p.roomName)
			enc.WriteRaw(data)
		})
	}
	if err := p.conn.SetWriteDeadline(time.Now().Add(p.server.peerWriteTimeout())); err != nil {
		p.server.log().Debug("set write deadline failed; closing", "room", p.roomName, "err", err)
		p.closeConn()
		return false
	}
	if err := p.conn.WriteMessage(gws.BinaryMessage, data); err != nil {
		if errors.Is(err, gws.ErrCloseSent) {
			// The close frame overtook the queue. Drop the rest now rather than
			// hold it until handleDisconnect closes writeCh.
			p.server.log().Debug("close frame sent ahead of queued frames; dropping them", "room", p.roomName)
			for range p.writeCh {
			}
			return false
		}
		// A write that fails after the server closed the connection is expected.
		lg := p.server.log()
		logf := lg.Warn
		if p.inputClosed.Load() {
			logf = lg.Debug
		}
		logf("write to peer failed; closing", "room", p.roomName, "err", err)
		p.closeConn()
		return false
	}
	return true
}

// maybeResync sends a one-shot full-state resync (SyncStep2 + current awareness)
// when a broadcast was dropped under SlowPeerResync and the write queue has since
// drained. The full state supersedes the dropped incremental updates, so the peer
// converges without a reconnect. Returns false if the connection is dead and the
// writer goroutine should exit.
//
// This runs only in the runWriter goroutine, so the frame writes here cannot race
// another conn writer; wmu is taken only to read the closed/needsResync flags,
// never held across a write (see writeToConn for why).
func (p *peer) maybeResync() bool {
	p.wmu.Lock()
	// Wait until the backlog has fully drained so the resync is not immediately
	// followed by now-stale queued deltas.
	if p.closed || p.queueClosed || !p.needsResync || len(p.writeCh) > 0 {
		notClosed := !p.closed && !p.queueClosed
		p.wmu.Unlock()
		return notClosed
	}
	p.needsResync = false
	p.wmu.Unlock()

	// Build resync frames without holding wmu: crdt.Doc and Awareness are
	// internally synchronised.
	step2 := syncFrame(encodeSyncStep2Msg(crdt.EncodeStateAsUpdateV1(p.room.doc, nil)))
	aw := awarenessFrame(p.room.awareness.EncodeUpdate(nil))

	// Send the frames via the same wmu-free write path as normal broadcasts, so a
	// slow peer cannot stall broadcast() during the resync either.
	for _, frame := range [][]byte{step2, aw} {
		if !p.writeToConn(frame) {
			return false
		}
	}
	p.server.log().Debug("sent in-place resync to recovered slow peer", "room", p.roomName)
	return true
}
