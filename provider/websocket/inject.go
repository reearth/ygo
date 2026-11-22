// Server-side document injection — BroadcastUpdate, Apply, and CloseRoom
// plus their types, error sentinels, and hook signature. See doc.go for the
// package-level overview.
package websocket

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/encoding"
	"github.com/reearth/ygo/internal/updatecheck"
	ygsync "github.com/reearth/ygo/sync"
)

// InjectOp identifies which server-side write path is being invoked.
type InjectOp int

const (
	// OpBroadcastUpdate is passed to OnInject when BroadcastUpdate is
	// the calling method.
	OpBroadcastUpdate InjectOp = iota
	// OpApply is passed to OnInject when Apply is the calling method.
	OpApply
)

// String returns a human-readable name for the op.
func (o InjectOp) String() string {
	switch o {
	case OpBroadcastUpdate:
		return "BroadcastUpdate"
	case OpApply:
		return "Apply"
	default:
		return "unknown"
	}
}

// InjectInfo is passed to OnInject. Additional fields may be added in
// future versions; callers must not rely on the struct being fixed-size.
//
// Fields:
//   - Room: the room name the operation targets.
//   - Op: identifies the calling method (BroadcastUpdate or Apply).
//   - UpdateSize: length of the update bytes for BroadcastUpdate,
//     or 0 for Apply (the delta has not yet been produced).
type InjectInfo struct {
	// Room is the room name the operation targets.
	Room string
	// Op identifies the calling method.
	Op InjectOp
	// UpdateSize is the length of the update bytes for BroadcastUpdate,
	// or 0 for Apply (the delta has not yet been produced).
	UpdateSize int
}

// InjectHook is called before every server-side write. Return a non-nil
// error to refuse the operation; the error is wrapped and returned to
// the caller.
type InjectHook func(ctx context.Context, info InjectInfo) error

// StatelessInfo is passed to Server.OnStateless when a Hocuspocus
// Stateless (#55, tag 5) or BroadcastStateless (#55, tag 6) message
// arrives from a peer. Additional fields may be added in future
// versions; callers must not rely on the struct being fixed-size.
type StatelessInfo struct {
	// Room is the room name the message arrived on.
	Room string
	// Payload is the UTF-8 string carried by the stateless message.
	// Empty payloads are valid (Hocuspocus does not require non-empty).
	Payload string
	// IsBroadcast reports whether the message arrived as
	// BroadcastStateless (tag 6) rather than plain Stateless (tag 5).
	// When true the server has already fanned the payload out to all
	// other peers in the room as a Stateless (tag 5) frame by the time
	// the hook fires.
	IsBroadcast bool
}

// StatelessHook is called when a peer sends a Hocuspocus Stateless or
// BroadcastStateless message. The hook is purely informational — it
// runs after any broadcast fan-out has already happened and its return
// value has no effect on the server. Use it to surface out-of-band
// signals (Tiptap comments, custom presence metadata, application
// heartbeats) to the embedding application.
//
// The hook is invoked on the peer's read goroutine; long-running work
// should be dispatched to a separate goroutine to avoid blocking
// subsequent message processing for that peer.
type StatelessHook func(info StatelessInfo)

// applyOriginSentinel is the concrete type of the private per-call origin
// Server.Apply stamps on its own transaction. Apply's doc.OnUpdate observer
// compares an update's origin against ITS OWN instance of this type by == to
// capture only the update(s) its own transact() calls produced — not a
// concurrent relay injection or peer write landing on the same room.
//
// This type MUST stay a non-zero-size struct (the `_ byte` field is load-
// bearing — do not remove it, and do not "simplify" this back to `struct{}`).
// See cluster.go's relayOriginSentinel doc comment for the full mechanism:
// in short, Go satisfies every *zero-size* allocation from the same
// `runtime.zerobase` address, so a bare `new(struct{})` here once compared ==
// to AttachRelay's own relay-echo sentinel (also a bare `new(struct{})`).
// That had two consequences, both silent: (1) every Apply-driven write was
// misidentified by the relay's echo guard as a self-echo and never
// published to the cluster — permanent cross-node divergence; (2) a
// concurrent relay-injected update (carrying the relay's sentinel as origin)
// could be captured into the delta Apply returns to its caller, since `o !=
// origin` below failed to exclude it. Distinct non-zero-size named types
// for the two sentinels close both gaps structurally.
type applyOriginSentinel struct{ _ byte }

// Error sentinels returned by BroadcastUpdate, Apply, and CloseRoom.
// Callers should compare with errors.Is rather than ==.
var (
	// ErrServerShutdown is returned when a server-side write is attempted
	// after Server.Shutdown has been called.
	ErrServerShutdown = errors.New("ygo/websocket: server is shut down")
	// ErrInvalidRoomName is returned when a room name fails validation
	// (empty, > 255 bytes, path-unsafe, or contains control characters).
	ErrInvalidRoomName = errors.New("ygo/websocket: invalid room name")
	// ErrRoomNotFound is returned when a server-side write targets a
	// room that does not currently exist. May occur if the last peer
	// disconnected concurrently; callers broadcasting to ephemeral rooms
	// should treat this as non-fatal.
	ErrRoomNotFound = errors.New("ygo/websocket: room not found")
	// ErrRoomHasPeers is returned by CloseRoom when called with force=false
	// on a room that still has connected peers, or a join, Apply or Inject
	// in progress.
	ErrRoomHasPeers = errors.New("ygo/websocket: room has connected peers")
	// ErrRoomInUse is returned by CloseRoom with force=true while an Apply
	// callback or a relay Inject is inside the room.
	ErrRoomInUse = errors.New("ygo/websocket: room is in use")
	// ErrNotInApply is returned by CloseRoomWithin when no caller is inside the room.
	ErrNotInApply = errors.New("ygo/websocket: not inside an Apply on the room")
	// ErrInvalidUpdate is returned when BroadcastUpdate cannot parse the
	// caller-supplied update bytes as a V1 update.
	ErrInvalidUpdate = errors.New("ygo/websocket: invalid V1 update")
	// ErrUpdateTooLarge is returned when an update exceeds MaxUpdateBytes.
	ErrUpdateTooLarge = errors.New("ygo/websocket: update exceeds MaxUpdateBytes")
	// ErrTooManyRooms is returned when auto-creating a room would
	// exceed Server.MaxRooms.
	ErrTooManyRooms = errors.New("ygo/websocket: MaxRooms exceeded")
	// ErrNoChanges is returned by Apply when fn produces no delta
	// (either never called transact or called transact with a no-op body).
	ErrNoChanges = errors.New("ygo/websocket: no changes produced")
	// ErrInjectRefused is returned when the OnInject hook returns a
	// non-nil error. The hook's error is wrapped as the cause and
	// remains reachable via errors.Unwrap.
	ErrInjectRefused = errors.New("ygo/websocket: inject refused")
)

// effectiveMaxUpdateBytes returns the server's configured per-update
// cap, or the default 64 MiB (matching the peer frame cap) when unset.
func (s *Server) effectiveMaxUpdateBytes() int {
	if s.MaxUpdateBytes > 0 {
		return s.MaxUpdateBytes
	}
	return int(maxWSMessageBytes)
}

// BroadcastUpdate fans out a pre-encoded V1 update to all peers
// currently connected to the named room. It does NOT apply the update
// to the server's doc; callers who want the server's state to reflect
// the broadcast must call crdt.ApplyUpdateV1 first (or use Apply).
// Failing to do so creates divergence: live peers see the update, but
// peers joining after the broadcast receive the server's stale state
// via sync step 2.
//
// The update is checked first by decoding it into a scratch document; bytes
// that do not decode return ErrInvalidUpdate. The check does not apply
// MaxPendingItems: decoded without the room's state, an incremental update
// parks every item that depends on that state, and the room's document, which
// holds that state, enforces MaxPendingItems when it applies the update.
//
// Peer write failures during fan-out do not produce an error: writes
// are dispatched in goroutines with a per-write deadline (writeTimeout),
// matching the existing peer-broadcast path. A slow peer cannot block
// the broadcast to other peers.
//
// The context bounds the wait for a room that is still loading.
func (s *Server) BroadcastUpdate(ctx context.Context, room string, update []byte) error {
	return s.broadcastUpdate(ctx, room, update, true)
}

// broadcastUpdate is the implementation behind BroadcastUpdate. fireHook
// controls whether the OnInject policy hook runs: public BroadcastUpdate (and
// thus all existing callers) passes true, preserving the documented behaviour.
// The relay Inject path passes false: an inbound relay update has already been
// applied to the local doc, so letting OnInject veto the fan-out would mutate
// this node's doc while peers never receive it — silently diverging this node
// from the cluster (FIX H). OnInject is for LOCALLY-originated server writes
// (rate limits / content policy), not for replaying remote cluster traffic.
func (s *Server) broadcastUpdate(ctx context.Context, room string, update []byte, fireHook bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-s.shutdownCh:
		return ErrServerShutdown
	default:
	}
	if !isValidRoomName(room) {
		return ErrInvalidRoomName
	}
	if len(update) > s.effectiveMaxUpdateBytes() {
		return ErrUpdateTooLarge
	}
	// Validate by decoding into a throwaway doc. If the bytes are
	// malformed, peers would reject them anyway; catching at the
	// server boundary surfaces caller bugs eagerly. This is the bundled
	// stores' check, with no pending cap: the room's document has already
	// applied the update (callers apply first, and Inject applies before it
	// rebroadcasts), so refusing here would only keep it from the peers.
	if err := updatecheck.ValidateV1(update); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidUpdate, err)
	}
	if fireHook && s.OnInject != nil {
		if err := s.OnInject(ctx, InjectInfo{
			Room:       room,
			Op:         OpBroadcastUpdate,
			UpdateSize: len(update),
		}); err != nil {
			return fmt.Errorf("%w: %w", ErrInjectRefused, err)
		}
	}
	s.rmu.RLock()
	rm, ok := s.rooms[room]
	s.rmu.RUnlock()
	if !ok {
		return ErrRoomNotFound
	}
	// Gate on the room's load barrier (#182). For the public BroadcastUpdate path
	// this waits until the off-lock load finished; for the relay Inject path the
	// room was already obtained via getOrCreateRoom (ready closed), so this is a
	// no-op. A room whose load failed was removed from s.rooms and is treated as
	// not found. The wait holds no lock, so it cannot stall other rooms.
	select {
	case <-rm.ready:
	case <-ctx.Done():
		return ctx.Err()
	}
	if rm.loadErr != nil {
		return ErrRoomNotFound
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	rm.writeUpdate(update)
	return nil
}

// writeUpdate sends a V1 update to every peer in the room.
func (r *room) writeUpdate(update []byte) {
	r.mu.Lock()
	targets := make([]*peer, 0, len(r.peers))
	for p := range r.peers {
		targets = append(targets, p)
	}
	r.mu.Unlock()
	data := encodeBroadcastWire(update)
	for _, p := range targets {
		p.write(data)
	}
}

// Apply auto-creates the room if needed, runs fn with a bound transact
// helper, captures the update(s) produced by fn's transaction(s), and
// fans the result out to all connected peers.
//
// fn MUST call transact() to mutate the doc. Calls to doc.GetText,
// doc.GetMap, doc.GetXmlFragment, etc. must happen OUTSIDE transact():
// these acquire the doc's write lock, which transact() already holds,
// so calling them inside would deadlock.
//
// fn should be fast — it runs inside the doc's write lock and blocks
// all peer reads and writes to the room for the duration.
//
// fn must not spawn goroutines that call transact after fn returns.
// Any such late transact invocation will commit to the doc (the
// origin is still recognized by the private OnUpdate listener until
// the deferred unsub fires) but its delta will not be captured or
// broadcast — Apply's captured-snapshot happens immediately after
// fn returns. The doc state will drift from live peers in the same
// way an unapplied BroadcastUpdate does.
//
// ctx bounds the wait for a room another caller is loading.
// It does not cancel that load or a running callback.
// Once fn commits, persistence and broadcast complete even if ctx is cancelled.
//
// When Apply creates the room, an adapter that implements
// PersistenceAdapterLoadContext loads it with ctx, and can stop that load
// when ctx is done.
//
// IMPORTANT: if fn calls doc.Transact directly (bypassing the supplied
// transact helper), the delta is NOT captured and Apply returns
// ErrNoChanges even though the doc has been mutated. This is a
// contract violation, but the behavior is well-defined.
//
// IMPORTANT: ErrUpdateTooLarge is post-hoc. The size check runs after
// the transaction commits and after persistence has enqueued the
// update. On this error the server's doc reflects fn's mutation and
// the update IS persisted, but peers do NOT see it. This creates the
// same divergence hazard as a BroadcastUpdate without ApplyUpdateV1.
// Callers who set MaxUpdateBytes should size-bound fn's effects
// explicitly or prepare to reconcile via a sync step 1/2 exchange.
//
// NOTE: a panic inside fn propagates to the caller. The OnUpdate
// subscription is cleaned up via defer, so no listener leaks. Starting
// in v1.1.1, Doc.Transact is panic-safe: the doc lock is released and
// observers fire with whatever partial state fn committed before the
// panic. Apply therefore broadcasts that partial state to peers and
// triggers persistence before re-raising the panic. Callers should
// still avoid panicking fn bodies in production because the doc is
// left with unrolled-back partial mutations; recover and either
// reconcile via sync or recreate the doc from persistence.
func (s *Server) Apply(
	ctx context.Context,
	room string,
	fn func(doc *crdt.Doc, transact func(func(*crdt.Transaction))),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-s.shutdownCh:
		return ErrServerShutdown
	default:
	}
	if !isValidRoomName(room) {
		return ErrInvalidRoomName
	}
	if s.OnInject != nil {
		if err := s.OnInject(ctx, InjectInfo{
			Room:       room,
			Op:         OpApply,
			UpdateSize: 0,
		}); err != nil {
			return fmt.Errorf("%w: %w", ErrInjectRefused, err)
		}
	}
	rm, _, err := s.getOrCreateRoom(ctx, room)
	if err != nil {
		return err
	}
	// Balance the inflight++ from getOrCreateRoom: this call uses rm
	// synchronously and then returns, so a deferred release is correct
	// (#193 review). Also protects rm from a concurrent eviction while in use.
	defer s.releaseInflightAsync(room, rm)
	rm.clearIdle() // #183: Apply mutates the doc immediately; no registration delay.
	// see markIdleIfEmpty
	defer s.markIdleIfEmpty(rm)

	origin := &applyOriginSentinel{}
	var (
		captured   [][]byte
		capturedMu sync.Mutex
	)
	unsub := rm.doc.OnUpdate(func(update []byte, o any) {
		if o != origin {
			return
		}
		// Mutex guards against the (unusual but legal) case where fn
		// spawns a goroutine that calls transact() concurrently with
		// the main fn body. Also guards against deep-observer chains
		// that re-enter transact.
		capturedMu.Lock()
		captured = append(captured, update)
		capturedMu.Unlock()
	})
	defer unsub()

	transact := func(inner func(*crdt.Transaction)) {
		rm.doc.Transact(inner, origin)
	}

	// NOTE: the fan-out logic below is near-identical to the normal-path
	// fan-out later in this function. The two paths diverge only in error
	// handling: the normal path returns ErrNoChanges / ErrUpdateTooLarge /
	// wrapped MergeUpdatesV1 errors to the caller, while fan() silently
	// best-efforts these (no caller to return to on the panic path).
	// Keep the two in sync — a divergence in size check, merge logic,
	// target snapshot, or encodeBroadcastWire use would mean peers see
	// different framing between normal and panic paths.
	// fan broadcasts whatever has been captured so far to all connected peers.
	// Called on both the normal path and the panic path so partial-state
	// mutations are always propagated (matching the godoc contract).
	fan := func() {
		capturedMu.Lock()
		capturedCopy := make([][]byte, len(captured))
		copy(capturedCopy, captured)
		capturedMu.Unlock()

		if len(capturedCopy) == 0 {
			return
		}
		var merged []byte
		if len(capturedCopy) == 1 {
			merged = capturedCopy[0]
		} else {
			m, mergeErr := crdt.MergeUpdatesV1(capturedCopy...)
			if mergeErr != nil {
				return // best-effort on panic path
			}
			merged = m
		}
		if len(merged) > s.effectiveMaxUpdateBytes() {
			return // size-limit: skip fan-out (same as ErrUpdateTooLarge on normal path)
		}
		rm.mu.Lock()
		targets := make([]*peer, 0, len(rm.peers))
		for p := range rm.peers {
			targets = append(targets, p)
		}
		rm.mu.Unlock()
		data := encodeBroadcastWire(merged)
		for _, p := range targets {
			p.write(data)
		}
	}

	// On panic: broadcast partial state, then re-raise so the caller
	// receives the original panic value.
	var fnPanic any
	func() {
		defer func() { fnPanic = recover() }()
		fn(rm.doc, transact)
	}()
	if fnPanic != nil {
		fan()
		panic(fnPanic)
	}

	capturedMu.Lock()
	capturedCopy := make([][]byte, len(captured))
	copy(capturedCopy, captured)
	capturedMu.Unlock()

	if len(capturedCopy) == 0 {
		return ErrNoChanges
	}

	var merged []byte
	if len(capturedCopy) == 1 {
		merged = capturedCopy[0]
	} else {
		m, err := crdt.MergeUpdatesV1(capturedCopy...)
		if err != nil {
			return fmt.Errorf("ygo/websocket: merging captured updates: %w", err)
		}
		merged = m
	}
	if len(merged) > s.effectiveMaxUpdateBytes() {
		return ErrUpdateTooLarge
	}

	rm.mu.Lock()
	targets := make([]*peer, 0, len(rm.peers))
	for p := range rm.peers {
		targets = append(targets, p)
	}
	rm.mu.Unlock()

	data := encodeBroadcastWire(merged)
	for _, p := range targets {
		p.write(data)
	}
	return nil
}

// encodeBroadcastWire wraps a V1 update in the outer sync frame used by
// both peer and server-side broadcasts:
//
//	[msgSync][MsgUpdate][VarBytes(update bytes)]
//
// The outer sync type byte is NOT VarBytes-wrapped (matching broadcastSync),
// but the update payload inside the sync message IS VarBytes-wrapped (matching
// what ApplySyncMessage expects for MsgUpdate and MsgSyncStep2 messages).
func encodeBroadcastWire(update []byte) []byte {
	enc := encoding.NewEncoder()
	enc.WriteVarUint(msgSync)
	enc.WriteVarUint(ygsync.MsgUpdate)
	enc.WriteVarBytes(update)
	return enc.Bytes()
}

// CloseRoom removes the named room from the server. Drains the room's
// persistence write queue and deletes the room from the server's map so
// that subsequent GetDoc / BroadcastUpdate / Apply calls do not see it.
//
// If peers are connected:
//   - force=false: returns ErrRoomHasPeers without modifying state. A peer
//     that joins while CloseRoom runs counts too.
//   - force=true:  closes each peer connection, dropping input its read loop
//     has not handled, and waits for its read loop to exit, then deletes the
//     room. A peer that joins while CloseRoom runs is closed the same way
//     before the CloseRoom call that deletes the room returns. A closed
//     peer's disconnect handler, and so OnPeerLeave and OnLastPeer, can still
//     be running when CloseRoom returns.
//
// Without force, a join, Apply callback or relay Inject inside the room also
// returns ErrRoomHasPeers. With force, an Apply callback or relay Inject inside
// the room returns ErrRoomInUse without waiting and leaves the room resident; a
// caller already inside is refused before any peer is closed, and one that
// enters while force closes the peers leaves those peers closed, and with
// RoomIdleTimeout zero evicts the room when it returns, so a retry can get
// ErrRoomNotFound. A join in
// progress does not refuse a force close: its peer is closed if it registers
// before the room is deleted, and refused if after. A caller inside its own
// Apply on the room uses CloseRoomWithin.
//
// CloseRoom flushes again while callers or peers keep leaving the room during
// its flush, as each may have left an edit the flush missed. If that goes on
// past four flushes, it returns ErrRoomInUse with force and ErrRoomHasPeers
// without, and with RoomIdleTimeout zero the room is evicted once it is quiet.
// While peers' updates are being applied, a force close closes the room's
// peers, waits for each to finish the message it is handling, its hooks
// included, and flushes again, without counting the flush, up to 64 times;
// peers it closed stay closed if it then returns ErrRoomInUse. As with the
// peers it closes first, a hook that waits for the close blocks it. A peer's
// update that arrives once the room is deleted is refused. When peers that
// joined during the flush sent edits, or the flush failed, the persistence
// worker tries to store the rest as it exits, and a load of the room meanwhile
// waits for it to finish, including its Compact on unload.
//
// CloseRoom is primarily intended for releasing rooms created by Apply
// that never accumulated peer connections. In eager-evict mode
// (RoomIdleTimeout == 0) such rooms linger until process exit without
// it; with RoomIdleTimeout > 0 the idle sweeper reclaims them once they
// have been idle that long.
func (s *Server) CloseRoom(name string, force bool) error {
	return s.CloseRoomContext(context.Background(), name, force)
}

// CloseRoomContext is CloseRoom with a cancellable room-load wait.
// By default a close that has started runs to completion despite cancellation.
// With Server.CancelRoomCloseWaits, cancellation can also stop the wait for
// peers, persistence, or finalization. Before removal it prevents this call
// from removing the room, but does not reopen peers already disconnected.
// After removal, only the removed room is finalized, even if the call returns
// ctx.Err().
//
// A ctx.Err() result does not say whether the room was removed. A later
// ErrRoomNotFound says only that it is no longer resident: its last writes and
// its unload hook may still be running. OnUnloadDocument reports the end.
func (s *Server) CloseRoomContext(ctx context.Context, name string, force bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.closeRoom(ctx, name, force, nil, nil)
}

// CloseRoomWithin is CloseRoom for a caller inside its own Apply on the room,
// whose in-flight count it discounts. doc is the document that Apply passed to
// its callback. If the name holds another room instance when the call starts,
// it returns ErrRoomNotFound. Any other caller inside the room still refuses
// the close as it does CloseRoom, and a call with no caller inside returns
// ErrNotInApply. The
// discount trusts the caller: made outside its Apply while another caller is
// inside, it evicts that caller's room. Call it from the Apply callback, not
// from a transact callback, as the callback's last act: a force close waits
// for each peer's read loop, which needs the document lock transact holds, and
// later mutations go to a document the server no longer holds.
func (s *Server) CloseRoomWithin(name string, doc *crdt.Doc, force bool) error {
	return s.CloseRoomWithinContext(context.Background(), name, doc, force)
}

// CloseRoomWithinContext is CloseRoomWithin with the cancellation behavior
// described by CloseRoomContext.
func (s *Server) CloseRoomWithinContext(ctx context.Context, name string, doc *crdt.Doc, force bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if doc == nil {
		return ErrNotInApply
	}
	return s.closeRoom(ctx, name, force, doc, nil)
}

// maxCloseApplyWaits bounds the flushes a close makes after waiting for peers'
// updates to apply.
const maxCloseApplyWaits = 64

// closeInUseErr refuses a close while another caller is inside the room, the
// calling Apply discounted when within is set; rm.mu must be held.
func (rm *room) closeInUseErr(within *crdt.Doc, force bool) error {
	self := 0
	if within != nil {
		self = 1
	}
	callers := rm.inflight - rm.joining
	switch {
	case callers < self:
		return ErrNotInApply
	case !force && rm.inflight > self:
		return ErrRoomHasPeers
	case callers > self:
		return ErrRoomInUse
	}
	return nil
}

// closeRoom shares close admission and teardown between the public close
// methods. A non-nil only closes the room only while name still holds that
// instance, and returns ErrRoomNotFound otherwise, for a close the server
// itself decided about one room instance.
func (s *Server) closeRoom(ctx context.Context, name string, force bool, within *crdt.Doc, only *room) error {
	select {
	case <-s.shutdownCh:
		return ErrServerShutdown
	default:
	}
	if !isValidRoomName(name) {
		return ErrInvalidRoomName
	}

	// Find the room, waiting out any in-progress off-lock load (#182). Evicting a
	// room whose loadRoom is still running would race the loader (which may still
	// wire the persistence worker, or remove the placeholder on failure). A
	// loading room has no peers yet, so waiting is safe; we release s.rmu across
	// the wait so we neither reintroduce the global stall this fix removes nor
	// deadlock the loader's failure-path delete (which needs s.rmu). After the
	// wait we re-look-up: the load may have failed and removed the placeholder, or
	// the room may have been evicted/replaced.
	var adm closeAdmission
	for {
		adm = s.admitClose(ctx, name, force, within, only)
		if adm.err != nil {
			return adm.err
		}
		if adm.loading == nil {
			break
		}
		select {
		case <-adm.loading:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	rm, peers, dones := adm.rm, adm.peers, adm.dones

	// Close each connection outside the locks. handleDisconnect reacquires
	// s.rmu and rm.mu, so we MUST have released both before entering this
	// block to avoid deadlock.
	waitCtx := context.Background()
	if s.CancelRoomCloseWaits {
		waitCtx = ctx
	}
	if err := waitCtx.Err(); err != nil {
		return err
	}
	for _, p := range peers {
		p.closeConn()
	}
	if err := waitClosePeers(waitCtx, dones); err != nil {
		return err
	}
	epoch := rm.currentEpoch() // after the leaves of the peers closed above

	// FLUSH-BEFORE-EVICT (#175 follow-up). Make the pending coalesced batch
	// durable while rm is still in s.rooms — before re-acquiring s.rmu to
	// delete it — so a concurrent GetDoc / reconnect reads up-to-date state
	// rather than a stale store. Uses the flushReq path (worker stays alive,
	// room discoverable) instead of relying on close(persistStop)'s exit-flush.
	// Guard against a worker that already exited: a last-peer handleDisconnect
	// forced above may have already evicted the room and closed persistStop, in
	// which case the persistDone branch is taken and the flush is a harmless
	// no-op. No lock is held across the send/ack; the ack is buffered (cap 1) so
	// the worker never blocks reporting the result.
	//
	// Unlike handleDisconnect, CloseRoom is a FORCED admin removal: it proceeds to
	// evict regardless of flush success. The close(persistStop) below drives the
	// worker's exit-flush as the retry, so a false result here is not fatal — we
	// only log it (best effort) and do not abort. Without force, a peer that
	// joined meanwhile keeps the room open below, and its worker keeps running.
	// A caller that left during a flush may have committed after it, so the
	// close flushes again while the epoch moves.
	var flushFailed bool
	var deleted closePassResult
	applyWaits := 0
	for pass := 1; ; {
		flushFailed = false
		if rm.flushReq != nil {
			ack := make(chan bool, 1)
			select {
			case rm.flushReq <- ack:
				select {
				case ok := <-ack:
					if !ok {
						flushFailed = true
						s.log().Warn("CloseRoom flush did not fully persist", "room", name)
					}
				case <-waitCtx.Done():
					return waitCtx.Err()
				}
			case <-rm.persistDone:
			case <-waitCtx.Done():
				return waitCtx.Err()
			}
		}

		res := s.closePass(waitCtx, rm, name, within, force, epoch, applyWaits < maxCloseApplyWaits, flushFailed)
		switch res.step {
		case closeGone:
			// The close that removed this room owns its cleanup.
			return waitCloseSignal(waitCtx, rm.persistDone)
		case closeRefused:
			return res.err
		case closeApplyWait:
			// Joins bring these waits, so the flushes they cost are not passes.
			applyWaits++
			for _, p := range res.peers {
				p.closeConn()
			}
			for _, p := range res.peers {
				if err := waitCloseSignal(waitCtx, p.left); err != nil {
					return err
				}
			}
			epoch = rm.currentEpoch()
			continue
		case closeEpochMoved:
			epoch = res.epoch
			pass++
			if pass > maxEvictFlushes {
				if s.RoomIdleTimeout <= 0 {
					s.deferEagerReap(name, rm)
				}
				if force {
					return ErrRoomInUse
				}
				return ErrRoomHasPeers
			}
			continue
		}
		deleted = res // closeDeleted
		break
	}
	latePeers, lateDones, finalized := deleted.peers, deleted.dones, deleted.finalized

	if waitCtx.Done() == nil {
		s.finalizeRoomClose(rm, name, latePeers, lateDones, finalized)
		return nil
	}
	go s.finalizeRoomClose(rm, name, latePeers, lateDones, finalized)
	return waitCloseSignal(waitCtx, finalized)
}

func (s *Server) finalizeRoomClose(rm *room, name string, peers []*peer, dones []chan struct{}, finalized chan struct{}) {
	if finalized != nil {
		defer func() {
			s.rmu.Lock()
			delete(s.roomCloseDones, rm)
			close(finalized)
			s.rmu.Unlock()
		}()
	}
	for _, p := range peers {
		p.closeConn()
	}
	if rm.persistDone != nil {
		<-rm.persistDone
	}
	// Release the retirement barrier before waiting for a late peer whose
	// hook may be trying to load the replacement room.
	s.retireDone(name, rm)
	_ = waitClosePeers(context.Background(), dones)
	// The path that removed the room owns these cleanup actions.
	rm.awareness.Destroy()
	s.teardownRelayRoom(rm, name)
	if hook := s.OnUnloadDocument; hook != nil {
		s.safeHook("OnUnloadDocument", func() {
			hook(context.Background(), name)
		})
	}
}

// closeAdmission is admitClose's verdict: the room and its peers to close, a
// load to wait for before trying again, or the error the close returns.
type closeAdmission struct {
	rm      *room
	peers   []*peer
	dones   []chan struct{}
	loading <-chan struct{}
	err     error
}

// admitClose looks up the room a close means and admits the close, holding
// s.rmu and the room's lock, which it releases by defer, so a panic under them
// leaves the server usable. A room still loading is returned as loading, to be
// waited for without the locks.
func (s *Server) admitClose(ctx context.Context, name string, force bool, within *crdt.Doc, only *room) closeAdmission {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	if err := ctx.Err(); err != nil {
		return closeAdmission{err: err}
	}
	rm, ok := s.rooms[name]
	if !ok {
		return closeAdmission{err: ErrRoomNotFound}
	}
	select {
	case <-rm.ready:
	default:
		return closeAdmission{loading: rm.ready}
	}

	rm.mu.Lock()
	defer rm.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return closeAdmission{err: err}
	}
	if (within != nil && rm.doc != within) || (only != nil && rm != only) {
		// The name holds another room instance than the one the caller means.
		return closeAdmission{err: ErrRoomNotFound}
	}
	// Refuse before closing any peer; closePass checks again because both
	// locks are released in between.
	if err := rm.closeInUseErr(within, force); err != nil {
		return closeAdmission{err: err}
	}
	if len(rm.peers) > 0 && !force {
		return closeAdmission{err: ErrRoomHasPeers}
	}
	peers, dones := peerHandles(rm)
	return closeAdmission{rm: rm, peers: peers, dones: dones}
}

// currentEpoch is rm.epoch, read under rm.mu.
func (rm *room) currentEpoch() uint64 {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	return rm.epoch
}

// closeStep is what one pass of a close decided.
type closeStep int

const (
	closeDeleted    closeStep = iota // the room left s.rooms; peers are the late ones
	closeGone                        // name no longer holds rm
	closeRefused                     // the close returns err
	closeApplyWait                   // close peers, wait for them to leave, and pass again
	closeEpochMoved                  // a commit landed since the flush; epoch is the new one
)

// closePassResult is closePass's decision and what it carries.
type closePassResult struct {
	step      closeStep
	err       error
	epoch     uint64
	peers     []*peer
	dones     []chan struct{}
	finalized chan struct{}
}

// closePass decides, after a flush, whether the close deletes rm: it holds
// s.rmu and rm.mu, released by defer, so a panic under them leaves the server
// usable. Pointer identity guards against deleting a REPLACEMENT room created
// at the same key: handleDisconnect may have deleted the original, or a later
// Apply or peer upgrade inserted a new one; the close's work is then done.
func (s *Server) closePass(waitCtx context.Context, rm *room, name string, within *crdt.Doc, force bool, epoch uint64, mayWaitApply, flushFailed bool) closePassResult {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	if s.rooms[name] != rm {
		return closePassResult{step: closeGone}
	}
	// A peer or caller may have entered during the wait or flush, since rm
	// stayed in s.rooms. Without force, a peer keeps the room; with force, rm
	// leaves s.rooms under s.rmu, so these are the last peers. A caller keeps
	// the room either way, as evictIdleRoom does.
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if err := waitCtx.Err(); err != nil {
		return closePassResult{step: closeRefused, err: err}
	}
	if err := rm.closeInUseErr(within, force); err != nil {
		return closePassResult{step: closeRefused, err: err}
	}
	if !force && len(rm.peers) > 0 {
		return closePassResult{step: closeRefused, err: ErrRoomHasPeers}
	}
	// An update still being applied may miss the flush, so close the peers
	// (only they apply) and wait for them to leave with the room resident,
	// where an observer of the apply can still Apply it.
	if rm.applying > 0 && mayWaitApply {
		stop, _ := peerHandles(rm)
		return closePassResult{step: closeApplyWait, peers: stop}
	}
	if rm.epoch != epoch || rm.applying != 0 {
		return closePassResult{step: closeEpochMoved, epoch: rm.epoch}
	}
	if s.CancelRoomCloseWaits && s.shuttingDown() {
		return closePassResult{step: closeRefused, err: ErrServerShutdown}
	}
	latePeers, lateDones := peerHandles(rm)
	if err := waitCtx.Err(); err != nil {
		return closePassResult{step: closeRefused, err: err}
	}
	delete(s.rooms, name)
	rm.closed = true
	var finalized chan struct{}
	if s.CancelRoomCloseWaits {
		finalized = make(chan struct{})
		if s.roomCloseDones == nil {
			s.roomCloseDones = make(map[*room]chan struct{})
		}
		s.roomCloseDones[rm] = finalized
	}
	// The late peers' updates and a failed flush's batch reach the store only
	// in the worker's exit flush, so a reload waits for the worker.
	if len(latePeers) > 0 || flushFailed {
		s.retireLocked(name, rm)
	}
	if rm.persistStop != nil {
		select {
		case <-rm.persistStop:
			// already closed by handleDisconnect
		default:
			close(rm.persistStop)
		}
	}
	return closePassResult{step: closeDeleted, peers: latePeers, dones: lateDones, finalized: finalized}
}

// peerHandles returns each peer in rm and its done channel; rm.mu must be held.
func peerHandles(rm *room) ([]*peer, []chan struct{}) {
	if len(rm.peers) == 0 {
		return nil, nil
	}
	peers := make([]*peer, 0, len(rm.peers))
	dones := make([]chan struct{}, 0, len(rm.peers))
	for p := range rm.peers {
		peers = append(peers, p)
		dones = append(dones, p.done)
	}
	return peers, dones
}

func waitClosePeers(ctx context.Context, dones []chan struct{}) error {
	for _, done := range dones {
		if err := waitCloseSignal(ctx, done); err != nil {
			return err
		}
	}
	return nil
}

func waitCloseSignal(ctx context.Context, done <-chan struct{}) error {
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		select {
		case <-done:
			return nil
		default:
			return ctx.Err()
		}
	}
}
