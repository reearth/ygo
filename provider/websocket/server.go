package websocket

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"path"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gws "github.com/gorilla/websocket"
	"golang.org/x/sync/semaphore"
	"golang.org/x/time/rate"

	"github.com/reearth/ygo/awareness"
	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/encoding"
	"github.com/reearth/ygo/internal/relaylane"
	"github.com/reearth/ygo/internal/roomname"
	"github.com/reearth/ygo/persistence"
	ygsync "github.com/reearth/ygo/sync"
)

// safeHook invokes fn under a deferred recover so a panicking user hook
// cannot crash the calling goroutine. The panic is logged with the stack
// at Error level and the recovered value attached to the log entry; the
// caller continues as if the hook completed normally. Use for every
// user-supplied callback the server invokes (lifecycle hooks, stateless,
// inject, etc.) so an embedding application bug never takes down a
// connection-handling or room-disposal goroutine.
func (s *Server) safeHook(name string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			s.log().Error("hook panicked; recovered",
				"hook", name,
				"panic", r,
				"stack", string(debug.Stack()))
		}
	}()
	fn()
}

// defaultPeerWriteTimeout is the deadline on one WebSocket write when
// Server.PeerWriteTimeout is not set. A peer that stops reading is detected
// and disconnected within this window, so a slow reader cannot block the
// broadcast loop for every other peer.
const defaultPeerWriteTimeout = 10 * time.Second

// closeFrameTimeout bounds the close frame sent for a cancel cause. A peer that
// cannot take a control frame this quickly is not reading anyway.
const closeFrameTimeout = time.Second

// maxCloseReasonBytes is the largest reason a close frame can carry: a control
// frame payload is at most 125 bytes, two of them the code.
const maxCloseReasonBytes = 123

// causeClose returns the close code and reason a cancel cause asks for; ok is
// false when the cause names no sendable close code.
func causeClose(cause error) (code int, reason string, ok bool) {
	var cc interface{ CloseCode() (int, string) }
	if !errors.As(cause, &cc) {
		return 0, "", false
	}
	return sendableClose(cc.CloseCode())
}

// sendableClose returns the code and reason a close frame carries for code
// and reason: ok is false for a code other than 1000 or 3000–4999 (the rest
// are reserved for the WebSocket protocol and its implementations, or out of
// range); the reason loses invalid UTF-8 and is cut to maxCloseReasonBytes.
func sendableClose(code int, reason string) (int, string, bool) {
	if code != gws.CloseNormalClosure && (code < 3000 || code > 4999) {
		return 0, "", false
	}
	reason = strings.ToValidUTF8(reason, "")
	if len(reason) > maxCloseReasonBytes {
		// Re-validate to drop a character split by the cut.
		reason = strings.ToValidUTF8(reason[:maxCloseReasonBytes], "")
	}
	return code, reason, true
}

// Outer message type codes. Tags 0-3 are the y-protocols / y-websocket
// core; tags 4-10 are the Hocuspocus protocol extensions ygo accepts
// from clients (#55). See the StatelessHook godoc for the application-
// level contract on Stateless and BroadcastStateless.
//
// NOTE: Hocuspocus's framing prepends a VarString(docName) to every
// frame so a single WebSocket connection can multiplex multiple
// documents. ygo's framing is the y-websocket layout (tag + payload),
// one document per connection. So ygo accepts the Hocuspocus message
// TYPES on the existing y-websocket framing but does not implement
// multi-document multiplexing.
const (
	msgSync           = uint64(0)
	msgAwareness      = uint64(1)
	msgAuth           = uint64(2) // y-websocket auth; silently ignored
	msgQueryAwareness = uint64(3)

	// Hocuspocus extensions, accepted on the y-websocket framing.
	msgSyncReply          = uint64(4)  // a sync message whose SyncStep1 asks for no SyncStep1 back
	msgStateless          = uint64(5)  // arbitrary VarString payload, surfaced via Server.OnStateless
	msgBroadcastStateless = uint64(6)  // VarString payload, fanned out to other peers as msgStateless
	msgClose              = uint64(7)  // peer-requested graceful close (optional VarString reason)
	msgSyncStatus         = uint64(8)  // server→client ack of each SyncStep2/Update, sent with HocuspocusFraming; a client's is consumed
	msgPing               = uint64(9)  // liveness check; replies with msgPong
	msgPong               = uint64(10) // liveness reply to a server-sent Ping; no-op
)

// Hocuspocus in-band Auth (tag 2) sub-protocol types (see #104).
const (
	authTypeToken            = uint64(0)
	authTypePermissionDenied = uint64(1)
	authTypeAuthenticated    = uint64(2)

	// wsCodeUnauthorized is Hocuspocus's WS close code for failed auth.
	wsCodeUnauthorized = 4401

	// wsReasonUnauthorized is the WS close-frame reason for a denied
	// connection. It is a short constant because a WS close control frame's
	// payload is capped at 125 bytes (2-byte code + reason); a long
	// hook-supplied error would overflow it and drop the close frame, so the
	// full error text is carried only in the PermissionDenied data frame.
	// Matches Hocuspocus's CloseEvents.Unauthorized.reason.
	wsReasonUnauthorized = "Unauthorized"

	// wsCodeResetConnection and wsReasonResetConnection close a peer whose
	// update Server.OnPeerUpdate refused without a sendable *PeerClose.
	// Matches Hocuspocus's CloseEvents.ResetConnection, which
	// @hocuspocus/server closes with on a beforeHandleMessage rejection.
	wsCodeResetConnection   = 4205
	wsReasonResetConnection = "Reset Connection"
)

// maxWSMessageBytes is the maximum size of a single WebSocket frame accepted
// by the server. Frames larger than this are rejected before being buffered,
// preventing OOM from a single crafted large message.
const maxWSMessageBytes int64 = 64 << 20 // 64 MiB

// maxMessageBytes returns the configured per-message cap or the default.
func (s *Server) maxMessageBytes() int64 {
	if s.MaxMessageBytes > 0 {
		return s.MaxMessageBytes
	}
	return maxWSMessageBytes
}

const defaultHandshakeTimeout = 30 * time.Second

// handshakeTimeout returns the configured first-read deadline or the default.
func (s *Server) handshakeTimeout() time.Duration {
	if s.HandshakeTimeout > 0 {
		return s.HandshakeTimeout
	}
	return defaultHandshakeTimeout
}

// log returns the configured logger or slog.Default().
func (s *Server) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// peerWriteQueueSize returns the configured per-peer write queue capacity or
// the default.
func (s *Server) peerWriteQueueSize() int {
	if s.PeerWriteQueueSize > 0 {
		return s.PeerWriteQueueSize
	}
	return defaultPeerWriteQueueSize
}

// peerWriteTimeout returns the configured per-write deadline or the default.
func (s *Server) peerWriteTimeout() time.Duration {
	if s.PeerWriteTimeout > 0 {
		return s.PeerWriteTimeout
	}
	return defaultPeerWriteTimeout
}

// SlowPeerPolicy selects how the server reacts when a peer's broadcast write
// queue overflows.
type SlowPeerPolicy int

const (
	// SlowPeerDisconnect closes the slow peer's connection, forcing a
	// reconnect-and-resync. Default; preserves the original behavior.
	SlowPeerDisconnect SlowPeerPolicy = iota
	// SlowPeerResync keeps the connection open: only the overflowing update is
	// dropped and the peer is flagged. Its existing backlog is left to drain
	// normally; once the write queue is empty the peer is re-synced in place with
	// a full-state SyncStep2 (plus current awareness), which supersedes any stale
	// deltas that were still queued. Avoids reconnect churn for transiently-slow
	// peers while still converging. A peer over Server.PeerWriteQueueBytes is
	// still closed, because it drains only if it reads.
	SlowPeerResync
)

// maxAwarenessClientsPerPeer caps the number of awareness clientIDs one peer
// may claim ownership of. Without this cap an attacker can send an awareness
// update listing 1,000,000 clientIDs and cause an OOM when handleDisconnect
// builds the removal slice (N-H4).
const maxAwarenessClientsPerPeer = 10_000

// defaultMaxAwarenessClientsPerConn is the per-connection introduction cap used
// when MaxAwarenessClientsPerConn is unset. A browser tab speaks for one client
// ID; 64 leaves room for reconnect churn and multi-document clients while still
// containing a flood.
const defaultMaxAwarenessClientsPerConn = 64

// maxAwarenessClientsPerConn returns the configured per-connection
// introduction cap or the default. Negative disables the gate.
func (s *Server) maxAwarenessClientsPerConn() int {
	if s.MaxAwarenessClientsPerConn == 0 {
		return defaultMaxAwarenessClientsPerConn
	}
	return s.MaxAwarenessClientsPerConn
}

// defaultPeerWriteQueueSize is the default capacity of each peer's broadcast
// write channel when PeerWriteQueueSize is not set. 512 gives transiently-slow
// peers more slack before the queue overflows (matching the yrs shared broadcast
// ring), reducing how often the slow-peer path is hit at all.
const defaultPeerWriteQueueSize = 512

// PersistenceAdapter is implemented by storage backends that want to persist
// room state across server restarts. It is called on every committed update so
// implementations should be efficient (e.g. append-only log rather than full
// re-encode on every write).
//
// By default the server coalesces bursts of updates and calls StoreUpdate once
// per debounced batch (a single merged V1 update) rather than once per
// transaction; see Server.PersistCoalesceWindow.
//
// Its methods name a room, not one of the instances a room can have over time;
// an adapter that must tell those apart also implements ResidentAdapter.
type PersistenceAdapter interface {
	// LoadDoc returns the full binary V1 update representing stored state for
	// the room, or (nil, nil) if no state exists yet.
	LoadDoc(room string) ([]byte, error)
	// StoreUpdate is called with each incremental V1 update produced by a
	// transaction in the room. The adapter is responsible for merging or
	// appending updates as appropriate for its storage model. A nil error means
	// the update is stored as durably as the adapter promises, which is what
	// StoredAck then acknowledges to the client.
	StoreUpdate(room string, update []byte) error
}

// PersistenceAdapterContext is an optional extension to PersistenceAdapter.
// Adapters that implement this interface receive a context that is cancelled
// when the server begins shutdown, letting the adapter abort in-flight writes
// (network calls, DB queries, etc.) rather than blocking Shutdown indefinitely.
//
// The persistence worker checks for this interface at runtime via a type
// assertion. Adapters that implement only PersistenceAdapter remain fully
// supported — the worker falls back to StoreUpdate when StoreUpdateContext
// is unavailable.
//
// Pattern mirrors io.WriterTo / http.CloseNotifier and the database/sql/driver
// Queryer / QueryerContext family in the standard library.
type PersistenceAdapterContext interface {
	// StoreUpdateContext is the context-aware variant of StoreUpdate. It is
	// called with a ctx that is cancelled when Server.Shutdown begins. The
	// adapter should respect cancellation (e.g., abort the network call or
	// DB transaction) and return ctx.Err() when ctx is done.
	StoreUpdateContext(ctx context.Context, room string, update []byte) error
}

// PersistenceAdapterLoadContext is an optional extension to PersistenceAdapter.
// When the adapter implements it, the server loads a room with LoadDocContext
// instead of LoadDoc, and passes the context of the call that created the
// room: the request context of a peer's connection (ServeHTTP), or the ctx
// given to Apply or Inject. The adapter sees that caller's values, deadline
// and cancellation, so it can, for example, bound a wait in the load by the
// caller's deadline. Adapters that implement only PersistenceAdapter are
// loaded with LoadDoc, as before. An adapter that also implements
// ResidentAdapter is loaded with LoadResident instead.
//
// One load serves every caller that waits for the room. An error the adapter
// returns, ctx.Err() included, fails the load for all of them, and the next
// call for the room loads it again.
type PersistenceAdapterLoadContext interface {
	// LoadDocContext is LoadDoc with the context of the call that created
	// the room. ctx is never nil: a nil context loads with
	// context.Background().
	LoadDocContext(ctx context.Context, room string) ([]byte, error)
}

// CompactableAdapter is an optional extension to PersistenceAdapter. When the
// adapter implements it, the server calls Compact to signal a good time to
// collapse stored updates for a room into a compact form (e.g. merge the update
// log into a snapshot, prune old versions) — on room unload, and, when
// Server.CompactEvery > 0, after every N persistence flushes on the
// coalescing path (see Server.CompactEvery's own field doc and
// startPersistenceWorker's doc for why: onFlushed, the call site that counts
// those N flushes, is only reachable from there — the strict
// (coalescing-disabled) path never calls it, so those deployments get
// on-unload compaction only).
//
// Compact is invoked from the room's persistence worker goroutine, serialised
// with StoreUpdate for that room INSTANCE, so implementations need no extra
// locking against that worker's own writes. It is best-effort: a returned
// error (or panic) is logged and does not abort persistence. Retention policy
// (how much history to keep) is the adapter's concern.
//
// That serialisation is per room INSTANCE, not per room NAME — read this if
// your Compact mutates shared state keyed by name. Two sources of overlap:
//
//   - Teardown followed by re-creation. A room's worker can still be in its
//     exit-path Compact while a client reconnects and a brand-new room of the
//     same name starts writing. This window predates #229 (see
//     handleDisconnect's flush-then-evict sequence in peer.go).
//   - A retained *crdt.Doc. Nothing calls doc.Destroy on teardown, so a caller
//     holding the doc — from GetDoc, or from an OnLoadDocument hook — keeps its
//     persistence observer alive, and every later commit is written directly by
//     the committing goroutine (#229; before #229 those commits were silently
//     dropped instead). Those writes are serialised among themselves, but not
//     against a successor room of the same name, and they are unbounded in time.
//
// If your adapter's Compact is not safe against a concurrent StoreUpdate for
// the same room name, serialise inside the adapter. Every store this repo ships
// behind persistence.LegacyAdapter already does, each serialising its writers
// under a single mutex: persistence.MemoryPersistence and
// persistence.FilePersistence do so for every operation, reads included;
// persistence/sqlite's reads (Load, ListVersions, GetUpdate, MaterializeAt)
// are deliberately lock-free instead and consistent by other means (see that
// package's methods.go) — but its Compact and AppendUpdate are both writers
// serialised under its own mutex, which is the property this section
// actually depends on.
//
// On room unload, Compact runs synchronously in the worker's exit path.
// Compact is invoked with context.Background() (it is not cancelled by
// Server.Shutdown), so a slow or hanging Compact delays that room's teardown
// and its worker goroutine can outlive Shutdown's return (Shutdown stops
// waiting when its caller's ctx fires, but the worker keeps running until
// Compact returns).
type CompactableAdapter interface {
	Compact(ctx context.Context, room string) error
}

// VersionableAdapter is an optional extension to PersistenceAdapter. When the
// adapter implements it AND Server.AutoVersionEvery > 0, the server asks it to
// capture a labelled point-in-time version of a room's state, so an application
// gets a user-facing version history without driving one itself.
//
// The distinction from CompactableAdapter matters: Compact collapses the update
// log (a durability/space concern), while SaveVersion records a version a human
// would want to browse and restore. An adapter typically implements this over
// persistence.SnapshotStore.
//
// Cadence and the anti-churn guarantee: SaveVersion is called from the room's
// persistence worker, at most once per AutoVersionEvery per room, and ONLY when
// the room actually changed since the last version. A quiet room is never
// versioned. This is deliberate: versioning per update is what makes a history
// panel unusable. One final version is also captured on room unload if there
// were changes after the last one, so a session's end state is not lost.
//
// Like Compact, SaveVersion is invoked from the room's persistence worker
// goroutine, serialised with StoreUpdate for that room, so implementations need
// no extra locking against concurrent writes to the same room. It is
// best-effort: a returned error (or panic) is logged and never aborts
// persistence. Retention (how many versions to keep) is the adapter's concern.
//
// It is invoked with context.Background() (not cancelled by Server.Shutdown),
// so a slow SaveVersion delays that room's teardown, exactly as Compact does.
type VersionableAdapter interface {
	SaveVersion(ctx context.Context, room, label string) (int64, error)
}

// AutoVersionLabel is the label the server passes to
// VersionableAdapter.SaveVersion for versions it creates on its own, so they can
// be told apart from versions a user explicitly named.
const AutoVersionLabel = "auto"

// defaultMemoryCompactEvery is how many appended updates a room accumulates
// before MemoryPersistence folds them back into one blob. It matches
// provider/client's own compaction default so the two in-memory-ish stores
// behave alike.
const defaultMemoryCompactEvery = 500

// MemoryPersistence is a thread-safe in-memory PersistenceAdapter. It APPENDS
// each incremental update and periodically folds a room's backlog into a
// single blob, rather than re-merging the whole document on every write.
//
// The distinction is the point of #186: merging on every write costs
// O(document) per flush and O(document²) over a session, which is exactly what
// PersistenceAdapter's own doc warns adapters not to do. Appending costs
// O(update); the O(document) fold is still paid, but only once per
// CompactEvery writes rather than on every one — the O(document) cost is
// divided by CompactEvery, not eliminated.
//
// It compacts ITSELF rather than waiting for Server.CompactEvery, which is off
// by default (see that field's doc) — an adapter that only appended and waited
// to be told would grow without bound for anyone who had not opted in.
//
// Trade, stated plainly: LoadDoc is no longer O(1). It folds whatever records a
// room still holds — bounded by CompactEvery — and persists that fold, so
// subsequent loads are cheap again. Writes are continuous and loads are once
// per room residency, so this is the right direction, but it is not free.
//
// Still primarily for tests and single-process deployments; a multi-process
// deployment wants persistence/sqlite or another VersionedPersistence.
//
// Must be constructed with NewMemoryPersistence. The zero value has a nil
// internal adapter; every method reports that with a plain error rather than
// panicking, but there is no working zero value — always use the constructor.
type MemoryPersistence struct {
	adapter *persistence.LegacyAdapter

	// CompactEvery bounds how many appended updates a room accumulates before
	// this adapter folds them into one. 0 or less means the default (500).
	// Set before serving; read without synchronisation.
	CompactEvery int

	mu    sync.Mutex
	rooms map[string]*compactLedger // room → append/fold bookkeeping
}

// compactLedger is MemoryPersistence's per-room compaction bookkeeping. The
// two counters are MONOTONE and are never reset in place, which is what makes
// concurrent compactions safe: appended only ever rises, and folded only ever
// rises to a mark that was read BEFORE the fold that reports it began. The
// outstanding (un-folded) count is the difference.
//
// The obvious alternative — one "writes since last compaction" counter that
// each Compact snapshots and then subtracts from — is not safe under
// concurrent compaction, because a snapshot taken by one Compact can be
// consumed by another after a write that neither fold included (PR #230
// review, second round). Two Compact calls can overlap for one room even
// inside a plain Server: LoadDoc compacts before materialising, and since
// v1.39 room loading runs off the global room-map lock, so a load can overlap
// the previous residency's on-unload compaction for the same room. Direct use
// of this exported, documented-thread-safe type can overlap them freely.
type compactLedger struct {
	// appended counts every update ever appended for this room.
	appended int64
	// folded is the appended-count that the most recent successful fold is
	// known to have included. It advances only forward (max), so a fold that
	// finishes late can never retract a later fold's progress.
	folded int64
	// inflight counts Compact calls currently folding this room. The entry
	// must not be dropped while any of them still holds a mark to apply —
	// dropping it would reset appended to 0 under them, and their folded mark
	// would then read as a huge outstanding debt.
	inflight int
	// failures counts CONSECUTIVE failed folds, capped at
	// maxCompactBackoffSteps. Reset to zero by the first success. It selects
	// the backoff gap; see retryAt.
	failures int
	// retryAt is the appended-count at or after which StoreUpdate may next
	// attempt an automatic fold. Zero means "no backoff pending".
	//
	// Backing off by raising the outstanding() THRESHOLD would not work: once
	// outstanding passed even a heavily inflated threshold it would stay past
	// it, and every subsequent write would re-fire again. Only a mark that
	// advances past the current appended-count actually spaces the attempts
	// out. Like folded, it only ever moves forward, so a fold that finishes
	// late cannot pull the next attempt earlier than a later one already set.
	retryAt int64
}

// maxCompactBackoffSteps bounds the automatic-fold backoff at
// CompactEvery << (maxCompactBackoffSteps-1) writes between attempts — 64x the
// base cadence. The cap is not decoration: a fold that never runs is a log that
// never shrinks, so the backoff has to keep retrying a store that may yet come
// back, and has to bound how many un-folded records accumulate while it is
// down. Unbounded geometric backoff trades a retry storm for unbounded growth.
const maxCompactBackoffSteps = 7

// outstanding reports the un-folded write count.
func (l *compactLedger) outstanding() int64 { return l.appended - l.folded }

// ledgerLocked returns room's ledger, creating it if absent. Caller holds m.mu.
func (m *MemoryPersistence) ledgerLocked(room string) *compactLedger {
	l := m.rooms[room]
	if l == nil {
		l = &compactLedger{}
		m.rooms[room] = l
	}
	return l
}

// dropIfIdleLocked deletes room's ledger once nothing is outstanding and no
// compaction is still in flight for it. Rooms come and go (idle eviction), so
// a map keyed by room name that is only ever zeroed grows with churn.
// Caller holds m.mu.
func (m *MemoryPersistence) dropIfIdleLocked(room string, l *compactLedger) {
	if l.inflight == 0 && l.outstanding() <= 0 {
		delete(m.rooms, room)
	}
}

// errMemoryPersistenceNotConstructed is returned by every MemoryPersistence
// method when called on the zero value (e.g. &MemoryPersistence{CompactEvery:
// 2000}) instead of a value from NewMemoryPersistence. The zero value's
// adapter field is nil; without this guard every method would nil-dereference,
// and the persistence worker recovers panics from StoreUpdate, so an unguarded
// panic here would present as total silent write loss with nothing but a log
// line rather than an error that names the actual cause.
var errMemoryPersistenceNotConstructed = errors.New("websocket: MemoryPersistence must be constructed with NewMemoryPersistence, not used as a zero value")

// NewMemoryPersistence returns an empty MemoryPersistence.
func NewMemoryPersistence() *MemoryPersistence {
	ad := persistence.NewLegacyAdapter(persistence.NewMemoryPersistence())
	// MUST be explicit: KeepVersions defaults to 0, which means "keep all
	// history" and makes Compact a silent no-op (persistence/adapter.go). 1
	// folds a room down to a single record, preserving the one-blob-per-room
	// memory shape this type has always had.
	ad.KeepVersions = 1
	return &MemoryPersistence{adapter: ad, rooms: make(map[string]*compactLedger)}
}

func (m *MemoryPersistence) compactEvery() int {
	if m.CompactEvery > 0 {
		return m.CompactEvery
	}
	return defaultMemoryCompactEvery
}

// LoadDoc returns the room's state as one V1 update, folding any outstanding
// appended records first so later loads are cheap again. Compaction failure is
// not fatal here: the adapter can still materialise the room from its records.
func (m *MemoryPersistence) LoadDoc(room string) ([]byte, error) {
	if m.adapter == nil {
		return nil, errMemoryPersistenceNotConstructed
	}
	_ = m.Compact(context.Background(), room)
	return m.adapter.LoadDoc(room)
}

// StoreUpdate appends update, then folds the room once it has accumulated
// CompactEvery writes.
//
// It returns ONLY the append error. A failed fold is swallowed deliberately:
// the write itself succeeded, the server reports StoreUpdate errors as
// persistence failures, and returning a compaction error would misreport a
// successful write. This mirrors CompactableAdapter's own best-effort
// contract. Callers who need the error can call Compact directly.
//
// This type deliberately does NOT implement PersistenceAdapterContext. An
// in-memory append has nothing to abort, so a StoreUpdateContext forwarding to
// the wrapped adapter would buy nothing and would newly satisfy
// PersistenceAdapterContext, switching the server's persistence worker onto
// its ctx-aware path purely to gain a cancellation this adapter cannot act on
// — persistence.MemoryPersistence.AppendUpdate simply returns ctx.Err() at
// entry, discarding the write.
//
// When this was briefly implemented during #186, that cost 51-151 of 200
// concurrent writes across trials during a concurrent Shutdown, because the
// shutdown drain then reused a ctx a separate goroutine cancels concurrently.
// #229 has since fixed the worker side of that — every final flush now uses a
// background ctx, and a store aborted by cancellation is retained and
// re-stored rather than dropped, so a ctx-aware adapter no longer loses the
// tail. The reason to stay off that path is now the plain one: cancellation
// is a lever for adapters with something to abort, and this one has nothing.
func (m *MemoryPersistence) StoreUpdate(room string, update []byte) error {
	if m.adapter == nil {
		return errMemoryPersistenceNotConstructed
	}
	if err := m.adapter.StoreUpdate(room, update); err != nil {
		return err
	}

	// Decide under the lock, compact outside it: MergeUpdatesV1 on a large
	// room must never block another room's counter update.
	m.mu.Lock()
	l := m.ledgerLocked(room)
	l.appended++
	due := l.outstanding() >= int64(m.compactEvery()) && l.appended >= l.retryAt
	m.mu.Unlock()
	if due {
		_ = m.Compact(context.Background(), room) // best-effort; see this method's doc
	}
	return nil
}

// Compact folds the room's appended records into one, satisfying the optional
// CompactableAdapter interface so the server's on-unload and CompactEvery
// compaction work too (both are additive to this type's own threshold).
//
// MergeUpdatesV1 (invoked by the wrapped adapter, below) runs OUTSIDE m.mu, by
// design: a large room's fold must never block another room's counter update.
// That window is what makes the bookkeeping delicate — a concurrent
// StoreUpdate can append while this call is folding, and a concurrent Compact
// can fold and report while this one is still in flight.
//
// The bookkeeping is therefore MONOTONE rather than snapshot-and-subtract.
// This call reads the room's appended-count as its mark BEFORE folding, and on
// success advances the room's folded-count to that mark only if it moves it
// forward. Two properties follow, and both are needed:
//
//   - A write appended after this fold began is never forgiven by it, because
//     the mark was read before it. Erasing such a write's contribution is what
//     let the un-folded record count exceed CompactEvery indefinitely once
//     writes stopped — the first round of this bug (PR #230 review), reported
//     against a line that deleted the room's entry unconditionally.
//   - A compaction that finishes late can never retract a later one's
//     progress, because folded only moves forward. Subtracting a snapshot
//     instead reintroduced the same erasure between two overlapping Compact
//     calls — the second round of the same review.
//
// It can still under-forgive in the harmless direction: a write that lands
// late enough to actually be swept into this fold is nonetheless counted
// toward the next one, so the next compaction fires at most one write early.
// That is bounded, and bounded-early is the correct way to be wrong here.
//
// On failure the fold's progress mark is left untouched — the records it could
// not fold are still outstanding — but the automatic trigger BACKS OFF: each
// consecutive failure doubles the number of writes before the next attempt, up
// to 64x the base cadence, and the first success resets it (#239).
//
// Without that, outstanding() stays over the threshold and every subsequent
// write retries the fold, each retry paying a full merge over a log the failed
// retry could not shrink — quadratic total work for a permanently failing
// fold, which is the realistic case here (a record MergeUpdatesV1 cannot fold
// fails identically every time).
//
// The backoff governs only the AUTOMATIC trigger in StoreUpdate. This method
// is the explicit "fold now" API — a direct call, LoadDoc, or the server's
// CompactableAdapter path always attempts the fold, and Server.CompactEvery
// has its own damping (onFlushed zeroes its counter before the attempt).
func (m *MemoryPersistence) Compact(ctx context.Context, room string) error {
	if m.adapter == nil {
		return errMemoryPersistenceNotConstructed
	}

	m.mu.Lock()
	l := m.ledgerLocked(room)
	mark := l.appended
	l.inflight++
	m.mu.Unlock()

	err := m.adapter.Compact(ctx, room)

	m.mu.Lock()
	l.inflight--
	if err == nil {
		if mark > l.folded {
			l.folded = mark
		}
		// A success clears the backoff: one blip must not permanently degrade
		// an otherwise healthy room's fold cadence.
		l.failures = 0
		l.retryAt = 0
	} else {
		if l.failures < maxCompactBackoffSteps {
			l.failures++
		}
		// Gap doubles per consecutive failure: N, 2N, 4N ... 64N. Measured from
		// the CURRENT appended-count, so the wait is in units of writes — a
		// quiet room does not spin, and a recovered store is retried on its
		// next writes rather than after a wall-clock sleep unrelated to load.
		//
		// CompactEvery is a public field, so the shift is clamped: an absurd
		// value would otherwise wrap to a negative gap, which compares below
		// retryAt and would silently disable the backoff altogether. Leaving
		// such a value unshifted is already a gap no room will reach.
		gap := int64(m.compactEvery())
		if shift := l.failures - 1; shift > 0 && gap < math.MaxInt64>>shift {
			gap <<= shift
		}
		if next := l.appended + gap; next > l.retryAt {
			l.retryAt = next
		}
	}
	m.dropIfIdleLocked(room, l)
	m.mu.Unlock()
	return err
}

// room holds the shared document and awareness state for one named room.
type room struct {
	mu        sync.Mutex
	doc       *crdt.Doc
	awareness *awareness.Awareness
	peers     map[*peer]struct{}
	answers   stateAnswers

	// persistLocalOnly is Server.PersistLocalOnly as it stood when the room
	// loaded, set before ready closes.
	persistLocalOnly bool
	// relayed is the relayed update being applied, if any, so the relay and
	// persistence observers can tell a commit made only of relayed content
	// (neither published nor, under persistLocalOnly, stored) from one that
	// also integrated content this server alone holds.
	relayed atomic.Pointer[delivery]

	// ready is closed exactly once, by the goroutine that created the room, when
	// the off-lock load (LoadDoc + decode + OnLoadDocument) has finished — whether
	// it succeeded or failed. It is the barrier that lets room load run OFF the
	// global rooms lock (s.rmu): the placeholder room is published into s.rooms
	// under s.rmu (an O(1) map write), s.rmu is released, and the actual load runs
	// unlocked. Every consumer that touches r.doc must first receive on ready.
	// #182 (G3).
	ready chan struct{}

	// retired is closed once the room, removed from s.rooms, stores nothing
	// more; after is its predecessor's, which the load waits on, so a reload
	// reads every update the previous instance stored.
	retired chan struct{}
	after   chan struct{}

	// loadErr holds the load failure, if any. Written exactly once by the creating
	// goroutine BEFORE close(ready), and read only AFTER a receive on ready — the
	// channel close is the happens-before that publishes it, so no mutex is
	// needed. When non-nil the placeholder has already been removed from s.rooms
	// and r.doc must NOT be used.
	loadErr error

	// peerSem enforces MaxPeersPerRoom as a hard cap. Initialised at room
	// creation time. nil when MaxPeersPerRoom == 0 (unlimited).
	peerSem *semaphore.Weighted

	// Persistence write queue. nil when no PersistenceAdapter is configured.
	persistCh   chan persistItem // buffered channel for serialised writes
	persistStop chan struct{}    // closed to signal goroutine to drain and exit
	persistDone chan struct{}    // closed when persistence goroutine exits

	// persistRetire is closed by the persistence worker ITSELF as the first act
	// of every exit path — before its final drain of persistCh, whatever
	// triggered the exit (persistStop, or the server-wide shutdownCh). That
	// ordering is the whole point, and it is what makes the handoff in
	// loadRoom's persistence observer race-free (#229):
	//
	//	if a producer's send into persistCh completed while persistRetire was
	//	still open, the worker's final drain — which strictly follows
	//	close(persistRetire) — is guaranteed to see the buffered element;
	//	otherwise the producer sees persistRetire closed and takes over the
	//	write itself via persistStranded.
	//
	// Before #229 the worker exited on shutdownCh with no such latch, so every
	// transaction committed after the one-shot drain landed in the 256-slot
	// buffer with no reader and was lost without a trace — the exact opposite
	// of the guarantee the package documents.
	persistRetire chan struct{}

	// persistFallbackMu serialises the post-retirement direct writes performed
	// by persistStranded. Document observers fire OUTSIDE the doc lock
	// (crdt.buildPhase2), so two committing goroutines can be inside the
	// observer at once; the adapter contract only promises serialised calls per
	// room, so the fallback must provide that serialisation itself.
	persistFallbackMu sync.Mutex

	// flushReq asks the worker to attempt buffered writes without stopping.
	// A true acknowledgement means all writes covered by the flush succeeded.
	// The acknowledgement channel must have a buffer of one so the worker can
	// reply even if the caller stops waiting. Nil without a persistence adapter.
	flushReq chan chan bool

	// persistBase is the document's commit number (crdt.Doc.CommitSeq) when
	// persistence attached: everything up to it was loaded from the store.
	// storedSeq is the stored prefix under StoredAck: every commit numbered at
	// or below it is stored. Set before ready closes; storedSeq is then written
	// by the persistence worker only.
	persistBase uint64
	storedSeq   atomic.Uint64
	// parkedBytes counts the bytes of parked Update frames the answer queues of
	// the room's peers keep (Server.MaxParkedAckBytes).
	parkedBytes atomic.Int64
	// permanent is set once a store of this room instance failed permanently
	// (ErrStorePermanent): nothing more of it is stored or acknowledged.
	// permanentClose, set before permanent, is the close its peers get,
	// including peers that join it afterwards.
	permanent      atomic.Bool
	permanentClose PeerClose

	// relayUnsub holds the doc.OnUpdate / awareness.OnChange unsubscribe
	// functions registered when a Relay is attached. nil when no relay. Called
	// once when the room is evicted so the relay observers don't leak. Guarded
	// by the room's mu via registerRelayObservers / unregisterRelayObservers.
	relayUnsub []func()

	// relayLane is the specific *relayRoomLane THIS room instance created via
	// ensureRelayLane (nil when no relay is attached). Room eviction is a
	// two-step process (see peer.go's handleDisconnect / idle_sweep.go's
	// evictIdleRoom): the room is removed from s.rooms first, and
	// teardownRelayRoom — which retires this lane — only runs later, after a
	// possibly-slow persistence flush. A client can reconnect and create a
	// BRAND NEW room instance for the same name in that window, and that new
	// instance's own registerRelayObservers/ensureRelayLane call would see
	// this (predecessor) instance's lane still sitting in Server.relayLanes
	// keyed by the same room name. Remembering exactly which lane THIS
	// instance owns lets stopRelayLane retire the correct one by identity
	// (s.relayLanes[name] == this pointer) rather than by name alone — by
	// name alone it could either wrongly reuse a predecessor's already-stale
	// lane, or wrongly delete/close a successor's live one. Guarded by the
	// room's mu, set once by registerRelayObservers alongside relayUnsub.
	relayLane *relayRoomLane

	// relayState owns this room's relay observers and activation, including the
	// echo sentinel they use. Both fields are guarded by mu.
	relayState     *relayState
	relayActivated bool // activation issued or queued in relayState.pending

	// idleSince records when this room last went empty while
	// Server.RoomIdleTimeout > 0 (#183). Zero value means "not idle" — either
	// the room has peers, or RoomIdleTimeout is 0 (eager-evict mode, in which
	// case an empty room is deleted from s.rooms rather than stamped). Set by
	// handleDisconnect's teardown path when the room goes empty and the
	// durable flush succeeds, and by markIdleIfEmpty when an immediate-mutation
	// caller (relay Inject, admin Apply) returns to a room with no peers;
	// cleared at peer REGISTRATION (ServeHTTP) — not at room lookup — so it
	// tracks true occupancy, and by those immediate-mutation callers via
	// clearIdle while they run. Guarded by mu. Rooms stamped idle here
	// are reclaimed by the background sweeper (idle_sweep.go, started lazily via
	// ensureIdleSweeper when RoomIdleTimeout > 0): it evicts any room idle longer
	// than RoomIdleTimeout and, when MaxResidentRooms > 0, the least-recently-idle
	// rooms in excess of that bound (LRU). This field only records the stamp; the
	// sweeper acts on it.
	idleSince time.Time

	// inflight counts callers that have obtained this room via getOrCreateRoom
	// but have not yet either registered a peer (ServeHTTP join path) or
	// finished their synchronous use of the room (relay Inject / admin Apply).
	// Guarded by mu. Incremented under s.rmu in createRoomPlaceholder — atomic
	// with the room lookup/publish, so an eviction that holds s.rmu cannot
	// interleave between a caller's lookup and its increment (#193 review).
	// evictIdleRoom refuses to evict while inflight > 0: this closes the race
	// where a lone creator's pre-registration failure reaps a room a
	// concurrent joiner is still in the process of joining. CloseRoom refuses
	// on it too (see closeInUseErr).
	inflight int
	// evictPending, guarded by mu, asks in eager-evict mode that the room be
	// evicted once it is empty, by the last caller out; a peer's join clears it.
	evictPending bool
	// applying counts peer updates being applied, and closed refuses them once
	// CloseRoom removed the room; both guarded by mu.
	applying int
	closed   bool
	// reaping, guarded by mu, is set while a reap goroutine owns the room, so
	// callers leaving meanwhile do not start more.
	reaping bool
	// lastPeerHooks, guarded by mu, counts last-peer leaves whose OnLastPeer
	// has not returned, during which no eviction runs.
	lastPeerHooks int
	// joining, guarded by mu, counts the inflight callers that are WS joins,
	// which a force close closes rather than waits for.
	joining int
	// epoch counts caller exits and peer leaves, guarded by mu, so an eviction
	// can tell that someone committed during its flush and is gone.
	epoch uint64
}

// clearIdle marks the room as non-idle. Used by the immediate-mutation callers
// (relay Inject, admin Apply) that make the room active without registering a
// peer, so there is no lookup→registration window to worry about; each pairs it
// with a deferred markIdleIfEmpty. Takes rm.mu itself; must NOT be called while
// already holding rm.mu. The WS join path does NOT use this — it clears
// idleSince inside the same rm.mu section that adds the peer (see ServeHTTP) so
// the clear is ordered against handleDisconnect's stamp.
func (r *room) clearIdle() {
	r.mu.Lock()
	r.idleSince = time.Time{}
	r.mu.Unlock()
}

// markIdleIfEmpty stamps the room idle when RoomIdleTimeout > 0 and no peer is
// connected. Apply and Inject defer it after clearIdle so rooms only they touch
// are still swept; it runs before releaseInflightAsync, so the room is not
// evicted mid-call.
func (s *Server) markIdleIfEmpty(r *room) {
	if s.RoomIdleTimeout <= 0 {
		return
	}
	r.mu.Lock()
	if len(r.peers) == 0 {
		r.idleSince = time.Now()
	}
	r.mu.Unlock()
}

// ConnectionConfig describes an accepted WebSocket connection. It is returned by
// Server.Authorize (issue #59). Additional per-connection settings can be added
// here in a backward-compatible way.
type ConnectionConfig struct {
	// ReadOnly makes the peer receive broadcasts while its sync updates
	// neither change the room nor reach other peers. Unless
	// AwarenessWhileReadOnly is set, its awareness updates do not either, and
	// each awareness update it sends gets an empty response.
	ReadOnly bool

	// AwarenessWhileReadOnly applies only while ReadOnly is set. It applies
	// and relays the peer's awareness updates as a read-write peer's are,
	// under the same caps, and removes the peer's clients when it leaves, so
	// a viewer's presence and cursor reach the room while its sync updates are
	// still dropped and answered as ReadOnly says. Like a read-write peer, the
	// viewer can then also update or remove the awareness state of another
	// connection's clients. @hocuspocus/server shares a read-only
	// connection's awareness the same way. The zero value keeps ReadOnly's
	// behaviour. The ConnectionConfig that OnTokenAuth or OnTokenAuthContext
	// returns replaces the connection's, so a token answer without it turns it
	// off.
	AwarenessWhileReadOnly bool

	// Identity is whatever the embedder uses to name who opened the
	// connection: a user ID, a session, a claims struct. ygo never reads it;
	// it hands it back as PeerUpdateInfo.Identity with each update the
	// connection sends, so an OnPeerUpdate hook can tell which authenticated
	// connection sent it. Nil (the default) attaches nothing.
	//
	// It identifies the sender of an update, not the author of the items in
	// it: see PeerUpdateInfo.Identity.
	Identity any
}

// Server is a net/http-compatible WebSocket handler.
// Each distinct room name maps to an independent Yjs document.
type Server struct {
	upgrader    gws.Upgrader
	rmu         sync.RWMutex
	rooms       map[string]*room
	retiring    map[string]*room // removed from rooms, still storing; guarded by rmu
	persistence PersistenceAdapter

	// relayAttach, when non-nil, holds the attached relay plus the echo
	// sentinel and the delivery context (see relayState in cluster.go). It
	// is one atomic value rather than four fields because every relay path
	// reads it off-lock while AttachRelay writes it; its context is
	// cancelled at the END of Shutdown, after the outbound lanes have been
	// retired, drained and joined (#202 — see Shutdown's step comment).
	//
	// relayMu serialises AttachRelay against itself. It commits the state
	// BEFORE relay.Start, so a relay delivering from inside Start finds a
	// wired server, and undoes the commit if Start fails, leaving the server
	// unattached and the call retryable (no sync.Once latching a partial
	// attach). Outbound delivery (#187) is one lane + worker PER ROOM rather
	// than one shared queue, so a relay that is slow for one room cannot
	// stall Publish for any other room. relayLanesMu guards relayLanes;
	// enqueueRelayOutbound (the CRDT commit path) only ever takes its read
	// side — lane creation (ensureRelayLane, room-creation time) and teardown
	// (stopRelayLane, room-eviction time) take the write side. See cluster.go.
	relayMu      sync.Mutex
	relayAttach  atomic.Pointer[relayState]
	relayLanesMu sync.RWMutex
	relayLanes   map[string]*relayRoomLane
	relayDropped atomic.Uint64

	// relayWG counts live lane-worker goroutines (one per relayLaneWorker,
	// Add under relayLanesMu in ensureRelayLane, Done when the worker
	// returns) so Shutdown can JOIN them: without the join, a relay.Publish
	// call could still be in flight after Shutdown returned, making the
	// documented "the caller must Close() the relay once every attached
	// server is done with it" rule unsafe for relays that free resources in
	// Close (#202). The Add-vs-Wait ordering is safe because every Add
	// happens under relayLanesMu while relayLanes is non-nil, and Shutdown's
	// waits only start after retireRelayLanes has set relayLanes to nil under
	// that same mutex — after which no Add can ever happen again.
	relayWG sync.WaitGroup

	// relayRetired accumulates the Coalesced/AwarenessSuperseded/HardDrops of
	// every outbound lane this server has ever retired, folded in (under
	// relayLanesMu, already held for the delete/replace) at retirement time —
	// mirrors cluster/redis's Relay.retired field for the identical reason:
	// without this, a room's counters would simply vanish from RelayStats()
	// the moment its lane is retired, letting the running totals go
	// backwards. There are TWO retirement sites, both folding into this same
	// field: stopRelayLane (ordinary teardown — idle eviction, last peer
	// disconnects) and ensureRelayLane's predecessor-displacement handoff
	// (the reconnect-during-teardown race — see ensureRelayLane's doc). See
	// RelayStats' doc in cluster.go for the monotonic-not-exact guarantee
	// this buys.
	relayRetired relaylane.Stats

	shutdownOnce sync.Once
	shutdownCh   chan struct{} // closed by Shutdown
	// shutdownCtx is Shutdown's ctx, stored before shutdownCh closes: a
	// persistence worker's final flush retries a failed store until it ends.
	shutdownCtx atomic.Pointer[context.Context]

	// pendingAcks counts the answers waiting under StoredAck in every peer's
	// queue (PendingAcks); parkedRechecks counts the re-checks of parked
	// answers, which decode their update (tests).
	pendingAcks    atomic.Int64
	parkedRechecks atomic.Uint64

	// stranded counts committing goroutines that are anywhere inside
	// loadRoom's persistence observer — EVERY commit, not only the ones that
	// end up on the retirement branch and perform the adapter write themselves
	// (#229). Shutdown waits for it to reach zero so it does not return while
	// such a write is still on its way to the adapter; without that wait the fix
	// would only NARROW the loss window, since the standard
	// `srv.Shutdown(ctx); return` shape would let the process exit mid-write.
	//
	// Counting every commit is not laziness, it is the requirement: the
	// increment must happen BEFORE the observer's outer select, because an
	// increment placed after the retirement branch is chosen leaves a gap in
	// which Shutdown observes zero and returns while a committer has already
	// decided to write. The cost is two atomic adds on every committed
	// transaction, which is deliberate — correctness of the shutdown join over a
	// few nanoseconds on a path that already encodes an update and takes a
	// channel.
	//
	// The consequence of that breadth is worth stating, because it surfaces as a
	// confusing error: a SUSTAINED producer — code holding a retained *crdt.Doc
	// and committing in a loop — can keep this above zero indefinitely, so
	// Shutdown burns its whole deadline and returns context.DeadlineExceeded
	// with no wedged adapter anywhere. Callers who need Shutdown to return early
	// must stop their writers, not only their connections.
	stranded inFlight

	// serving counts ServeHTTP calls in progress, teardown included, and the
	// reaps releaseInflightAsync starts; Shutdown joins it.
	serving inFlight

	// Explicit closes register here under rmu when they remove a room.
	// Shutdown closes shutdownCh before taking rmu to snapshot these finalizers.
	roomCloseDones map[*room]chan struct{}

	// AuthFunc, if non-nil, is called before upgrading each incoming WebSocket
	// connection. Return false to reject the connection; the server responds
	// with 401 Unauthorized. Use this hook for token validation, session checks,
	// or IP allow-lists. If nil, all connections are accepted.
	//
	// AuthFunc grants read-write access. To grant read-only access, use Authorize
	// instead — when Authorize is set it takes precedence and AuthFunc is ignored.
	AuthFunc func(r *http.Request) bool

	// HocuspocusFraming, when true, makes this server read and write the
	// Hocuspocus docName-prefixed framing: every frame is
	// VarString(docName) + <y-websocket frame>. Enables real @hocuspocus/provider
	// interop. One room per connection is still enforced (no multi-document
	// multiplexing); the inbound docName is read and used only for logging.
	// Such a connection is also answered one SyncStatus (tag 8) frame for every
	// SyncStep2 or Update it sends, in order, and closed with 1002 when it sends
	// a sync frame that does not decode (see the package documentation for the
	// answers).
	// Leave false (default) for native y-websocket clients — the two framings
	// cannot be auto-detected on one endpoint.
	HocuspocusFraming bool

	// Authorize, if non-nil, takes precedence over AuthFunc and accepts or
	// rejects the connection (false → 401) while returning its ConnectionConfig,
	// such as whether it is read-only. A read-only peer still gets its SyncStep1
	// answered and can query awareness, and read-only does not gate stateless
	// signals. The returned Identity reaches OnPeerUpdate with each update the
	// connection sends.
	Authorize func(r *http.Request) (ConnectionConfig, bool)

	// AllowedOrigins is the list of origins permitted to open WebSocket
	// connections (C2 — CORS). Each entry is a full origin string, e.g.
	// "https://example.com". An entry may contain "*" wildcards, each matching
	// any run of characters: "https://*.example.com" matches any subdomain and
	// "https://pr-*---web-*.run.app" matches preview hosts. A bare "*" allows any
	// origin. Matching is case-insensitive.
	//
	// If the slice is empty the server falls back to a same-origin check:
	// the request Origin header must match the HTTP Host header. Non-browser
	// clients that omit the Origin header are always permitted.
	//
	// Security warning: setting AllowedOrigins to "*" disables same-origin
	// protection and enables Cross-Site WebSocket Hijacking (CSWSH) — a
	// malicious page that the user visits can open a WebSocket to this
	// server and act as that user if authentication is carried by a session
	// cookie. Use "*" only when AuthFunc validates tokens carried explicitly
	// (bearer tokens in the WebSocket subprotocol or a query parameter), not
	// when relying on cookie-based auth. See SECURITY.md.
	AllowedOrigins []string

	// MaxConnections is the server-wide cap on simultaneous WebSocket peers.
	// Upgrade requests that would exceed this limit are rejected with 503.
	// Zero (the default) means unlimited (N-H5).
	MaxConnections int

	// MaxPeersPerRoom is the per-room cap on simultaneous WebSocket peers.
	// Upgrade requests that would exceed this limit are rejected with 503.
	// Zero (the default) means unlimited (N-H5).
	MaxPeersPerRoom int

	// OnInject, if non-nil, is called before every server-side write
	// (BroadcastUpdate or Apply). Return a non-nil error to refuse the
	// operation; the error is wrapped and returned to the caller.
	// For BroadcastUpdate, InjectInfo.UpdateSize is len(update); for
	// Apply it is 0 (the delta has not yet been produced).
	OnInject InjectHook

	// OnStateless, if non-nil, is called when a peer sends a Hocuspocus
	// Stateless (tag 5) or BroadcastStateless (tag 6) message. The hook
	// is purely informational — for BroadcastStateless the server has
	// already fanned the payload out to other peers in the room by the
	// time the hook fires. Use this to surface out-of-band signals
	// (Tiptap comments, custom presence metadata, application heartbeats)
	// to the embedding application.
	OnStateless StatelessHook

	// OnPeerUpdate, if non-nil, runs in place of the room's own apply of a
	// SyncStep2 or Update a read-write peer sent, under Sync (tag 0) or
	// SyncReply (tag 4), so the embedder can refuse it before it reaches the
	// room or any other peer, or hold a lock of its own across the apply.
	// apply applies the update exactly as the room does without a hook, and
	// must be called before the hook returns. An update apply did not apply
	// is not broadcast and is answered SyncStatus(0) on a Hocuspocus-framed
	// connection; when the hook refused it, the peer is then closed, with the
	// code of a *PeerClose the hook's error is or wraps and with 4205 "Reset
	// Connection" otherwise. An update apply applied is broadcast and answered
	// SyncStatus(1) whatever the hook returns. A read-only peer's update never
	// reaches the hook. Nil keeps the behaviour without a hook. See
	// PeerUpdateHook.
	OnPeerUpdate PeerUpdateHook

	// OnPeerSend, if non-nil, is asked about each message about to be queued for
	// one peer, the connect frames excepted, and may hold it until a wait it
	// returns closes. A server that sets it refuses SlowPeerResync. See
	// PeerSendHook.
	OnPeerSend PeerSendHook

	// OnTokenAuth, if non-nil, validates the token from a Hocuspocus in-band
	// Auth message (tag 2). A nil error accepts the connection and replies
	// Authenticated (scope from the returned ConnectionConfig.ReadOnly); a
	// non-nil error replies PermissionDenied(err) and closes with WS 4401.
	// When OnTokenAuth and OnTokenAuthContext are both nil, tag-2 frames are
	// silently ignored (unchanged legacy behavior).
	// An accepted token replaces the connection's ConnectionConfig whole, as
	// Authorize set it: its ReadOnly, its AwarenessWhileReadOnly and its
	// Identity, a nil Identity included, so the hook returns the identity the
	// token names. A hook that returns only an Identity therefore clears
	// ReadOnly, making a read-only connection read-write; return both. One
	// that returns ReadOnly without AwarenessWhileReadOnly turns
	// AwarenessWhileReadOnly off.
	//
	// OnTokenAuth complements the HTTP-boundary AuthFunc/Authorize; it does not
	// replace them. IMPORTANT: it is NOT a document-confidentiality gate — a
	// SyncStep1 that arrives before the Auth message is answered with the
	// room's state, so deployments that must withhold document contents from
	// unauthenticated clients must reject them at the boundary via
	// AuthFunc/Authorize. When OnTokenAuthContext is set, it is called instead
	// and OnTokenAuth is ignored.
	OnTokenAuth func(room, token string) (ConnectionConfig, error)

	// OnTokenAuthContext is OnTokenAuth with the context of the request
	// ServeHTTP served the connection on (r.Context(), with the values the
	// embedder put on it). Nothing on ctx names the connection unless the
	// embedder puts it there: to tell apart two connections to one room that
	// send the same token, put a connection key on r.Context() before
	// ServeHTTP, and keep any per-connection state under that key. It has
	// OnTokenAuth's contract, and takes precedence over it when both are set.
	// The hook runs on the connection's read loop, before ServeHTTP returns.
	// ctx is cancelled when the server closes the connection (Shutdown, a
	// forced CloseRoom, a failed write) or ServeHTTP returns. A client that
	// disconnects while the hook runs is seen only once it returns, so bound
	// any other wait in the hook.
	OnTokenAuthContext func(ctx context.Context, room, token string) (ConnectionConfig, error)

	// OnLoadDocument, if non-nil, is called once per room immediately
	// after the document has been bootstrapped from the PersistenceAdapter
	// (or freshly constructed when no adapter is configured) but before
	// any peer can interact with it. Returning a non-nil error fails room
	// creation: peer upgrades / Apply / BroadcastUpdate against the room
	// receive that error wrapped as a room-load failure. Use this to wire
	// in a custom resolver, decrypt-at-rest, schema-migration check, or
	// any other one-time per-room setup. (#60)
	//
	// As of #182 the hook runs OFF the global room-map lock (s.rmu): the
	// room is published as a not-yet-ready placeholder under s.rmu, then
	// LoadDoc + decode + this hook run with s.rmu released. A slow hook
	// therefore no longer stalls create / lookup / evict for other rooms —
	// it only delays callers waiting on THIS room's ready barrier. The doc
	// passed in is owned by the server — retaining a reference past the hook
	// return is safe as long as the caller serialises access through Transact
	// / public APIs.
	OnLoadDocument func(ctx context.Context, room string, doc *crdt.Doc) error

	// OnUnloadDocument, if non-nil, runs once for each evicted room instance
	// after its persistence worker has stopped. A replacement with the same
	// name may already be resident when this notification runs.
	OnUnloadDocument func(ctx context.Context, room string)

	// OnFirstPeer, if non-nil, fires when a room transitions from 0 to 1
	// peers — i.e. the first peer just joined this active session of the
	// document. Useful for warm-up tasks (preloading caches, opening
	// downstream connections). Fires after the peer has been registered
	// with the room and after all server locks have been released. ctx is
	// the WebSocket request context; it is cancelled when the peer's HTTP
	// request is cancelled. (#60)
	//
	// Note: under heavy churn the (OnFirstPeer / OnLastPeer) pair for the
	// same room may interleave out of strict time order — implementations
	// must be idempotent against repeated transitions.
	OnFirstPeer func(ctx context.Context, room string)

	// OnPeerJoin, if non-nil, fires once for each peer the server adds to a
	// room, with no server lock held. It does not fire for a request refused
	// before that. A peer is added on connect, before any in-band token, so
	// with OnTokenAuth it also fires for a peer whose token is then rejected.
	//
	// The hook runs on its own goroutine, after OnFirstPeer returns if this
	// connection triggered it, and beside the connection's handshake and read
	// loop. The peer may exchange messages, and leave the room, before the hook
	// returns. OnPeerLeave and the rest of the connection's teardown wait for
	// it, and so does Shutdown.
	//
	// ctx derives from the request context and is also cancelled once the
	// connection ends, so the hook may wait on it. A hook that ends its own
	// connection thereby cancels ctx: it may call CloseRoom(room, true), but
	// should pass CloseRoomContext a context.WithoutCancel(ctx).
	OnPeerJoin func(ctx context.Context, info PeerInfo)

	// OnPeerLeave, if non-nil, fires once for each peer OnPeerJoin describes,
	// after the server has removed it from the room and its OnPeerJoin has
	// returned, with no server lock held. It fires however the connection
	// ends, a forced CloseRoom and Shutdown included.
	//
	// ctx is the request context, which the end of the connection does not
	// cancel but the embedder may have. Blocking here delays the release of the
	// connection's MaxConnections and MaxPeersPerRoom slots, the last-peer
	// flush and this connection's OnLastPeer. Hooks of different connections
	// run concurrently, so OnLastPeer, OnUnloadDocument or a new OnFirstPeer
	// for the room can run before another peer's OnPeerLeave.
	OnPeerLeave func(ctx context.Context, info PeerInfo)

	// OnLastPeer, if non-nil, fires when a room transitions from 1 to 0
	// peers — i.e. the last peer just disconnected. Useful for cool-down
	// tasks (releasing caches, closing downstream connections, scheduling
	// the eventual OnUnloadDocument). Fires before OnUnloadDocument when
	// both apply, except under CloseRoom(force): it closes each peer and
	// waits only for that peer's read loop, so a peer's disconnect handler,
	// and this hook with it, can run after CloseRoom has removed the room
	// and fired OnUnloadDocument. ctx is context.Background() — the WS
	// request that owned the peer has already terminated by this point.
	OnLastPeer func(ctx context.Context, room string)

	// MaxUpdateBytes is the maximum size of a single V1 update that
	// BroadcastUpdate will fan out, or that Apply will produce and
	// fan out. Zero means use the same 64 MiB default applied to
	// WebSocket peer frames (maxWSMessageBytes).
	MaxUpdateBytes int

	// MaxRooms caps the total number of rooms the server will hold at
	// once, across both peer-upgrade-created and Apply-created rooms.
	// Zero means unlimited. Enforcement applies uniformly: peer upgrades
	// past the cap receive HTTP 503; Apply past the cap returns
	// ErrTooManyRooms.
	MaxRooms int

	// MaxMessageBytes is the per-message size cap on the WebSocket read path.
	// Frames larger than this are rejected by the underlying gorilla/websocket
	// library (which closes the connection with code 1009). Zero (the default)
	// uses the package default of 64 MiB, which matches Rust yrs-warp's underlying
	// warp default. Yjs JS's y-websocket inherits ws library's 100 MiB default.
	//
	// Lower this for stricter limits in untrusted multi-tenant deployments;
	// raise it for unusual bulk-sync workloads.
	MaxMessageBytes int64

	// MessageRateLimit caps the sustained inbound-message rate (messages per
	// second) for each peer. Zero (the default) means unlimited, preserving
	// existing behaviour. When set, every peer gets its own token-bucket limiter;
	// a peer that exceeds it is disconnected (issue #51). Disconnect — rather than
	// dropping the offending message — is deliberate: silently discarding a CRDT
	// update would leave that peer permanently diverged.
	MessageRateLimit rate.Limit

	// MessageRateBurst is the token-bucket burst size paired with
	// MessageRateLimit (how many messages may arrive back-to-back before the
	// sustained rate applies). Ignored when MessageRateLimit is zero. Zero or
	// negative with a non-zero MessageRateLimit defaults to defaultRateBurst.
	MessageRateBurst int

	// Logger receives structured log entries for connection lifecycle, write
	// failures, slow-peer disconnects, and persistence errors. nil falls back
	// to slog.Default(). Most operators want to wire this to their app logger
	// rather than rely on the default.
	Logger *slog.Logger

	// PeerWriteQueueSize is the buffer capacity of each peer's broadcast
	// write queue. When the queue fills (slow peer / dead connection), the
	// peer is disconnected — forcing them to reconnect and re-sync via the
	// CRDT's pending-structs machinery. Matches yrs-warp's bounded-broadcast
	// pattern.
	//
	// Zero (the default) uses 512, sized for typical sync workloads. Messages
	// OnPeerSend holds for the peer count against it.
	PeerWriteQueueSize int

	// PeerWriteQueueBytes bounds the bytes queued for one peer beyond its
	// handshake, closing the peer when reached, because PeerWriteQueueSize
	// alone lets one peer pin many full-state frames; zero or negative
	// disables it. Messages OnPeerSend holds for the peer count against it.
	PeerWriteQueueBytes int64

	// PeerWriteTimeout is how long one message to a peer may take to send.
	// Past it the connection is closed without a close frame, so the peer sees
	// code 1006, and the peer leaves its room. Zero (the default) or a negative
	// value uses 10 s.
	//
	// It covers the whole message, so a peer that reads steadily is also dropped
	// when its link needs longer than this for the room's state, and again on
	// every reconnect. For slow links, set it to the time the slowest one needs
	// for the largest room state. A close frame sent after queued messages has
	// the same limit, and one sent ahead of them keeps its own of one second.
	//
	// A higher value has costs: a peer that stops reading stays in its room, and
	// its queue in memory, for up to this long. Broadcasts queue while the
	// message is sent, so PeerWriteQueueSize and PeerWriteQueueBytes must hold
	// them, or SlowPeerPolicy applies. Set before serving.
	PeerWriteTimeout time.Duration

	// SlowPeerPolicy selects the reaction when a peer's broadcast write queue
	// overflows: SlowPeerDisconnect (default) closes the connection; SlowPeerResync
	// keeps it open and re-syncs the peer in place. See SlowPeerPolicy. Like the
	// other config fields, set it before serving; it is read without
	// synchronisation and must not be mutated while the server is handling
	// connections.
	SlowPeerPolicy SlowPeerPolicy

	// CancelRoomCloseWaits lets CloseRoomContext and CloseRoomWithinContext
	// stop waiting for peers, persistence, or finalization when their context
	// ends. A removed room finishes finalizing and Shutdown waits for it,
	// including its unload hook. The default is false. Set before serving.
	CancelRoomCloseWaits bool

	// RoomIdleTimeout, when > 0, switches room eviction from eager to lazy
	// (#183): when the last peer leaves a room, the v1.37.0 durable
	// flush-before-evict still runs (so pending writes are never lost), but
	// the room is NOT deleted from the server map — it is stamped idle
	// (its idleSince timestamp is set) and stays resident, worker and
	// in-memory doc alive. A rejoin before eviction reuses the warm doc with
	// no LoadDoc / reload. Actually evicting rooms whose idle time exceeds
	// this timeout is done by a separate background sweeper; setting this
	// field alone only stops eager eviction and marks rooms idle — without a
	// sweeper an idle room simply stays resident indefinitely, which is safe
	// (just extra memory) but never reclaims it on its own. A room that Apply
	// or a relay delivery (Inject) touched is stamped idle when that call
	// returns if no peer is connected, so rooms only server-side writers touch
	// are reclaimed the same way.
	//
	// Zero (the default) preserves the original eager-evict behaviour: the
	// room is deleted from the server map and OnUnloadDocument fires the
	// instant the last peer disconnects. Like the other config fields, set
	// this before serving; it is read without synchronisation and must not be
	// mutated while the server is handling connections.
	RoomIdleTimeout time.Duration

	// MaxResidentRooms, when > 0, bounds how many IDLE-resident rooms the
	// server keeps warm at once (#183, G4). When RoomIdleTimeout > 0 an empty
	// room is not evicted immediately but stamped idle and left resident so a
	// rejoin reuses the warm doc; without a bound, a workload that touches many
	// distinct rooms would accumulate them until each individually ages past
	// RoomIdleTimeout. This cap makes the idle set an LRU: whenever the count of
	// idle-resident rooms exceeds MaxResidentRooms, the background sweeper evicts
	// the least-recently-idle rooms first (smallest idleSince) — durably flushing
	// each before eviction — until the count is back within the bound, even for
	// rooms that have not yet reached RoomIdleTimeout. Active rooms (with peers)
	// are never counted or evicted.
	//
	// Only meaningful together with RoomIdleTimeout > 0 (only then are rooms
	// stamped idle and a sweeper started); it is ignored in eager-evict mode.
	// Zero (the default) means unlimited idle residency. Like the other config
	// fields, set it before serving; it is read without synchronisation and must
	// not be mutated while the server is handling connections.
	MaxResidentRooms int

	// PersistCoalesceWindow controls debounced coalescing of persistence
	// writes. Buffered updates are merged into a single StoreUpdate rather than
	// written one-per-update. The window is a debounce: each new update resets
	// it; see PersistCoalesceMaxWait for the hard ceiling.
	//
	//   0  — default (2s): coalescing ON (matches Hocuspocus).
	//   <0 — disabled: strict one StoreUpdate per update (pre-v1.36 behaviour).
	//   >0 — debounce window of this duration.
	//
	// Only affects servers with a PersistenceAdapter configured. Like the other
	// config fields, set it before serving; it is read without synchronisation
	// and must not be mutated while the server is handling connections.
	//
	// When disabled (<0), the strict per-update path — like the pre-v1.36
	// behaviour — uses the cancellable worker context for its shutdown drain,
	// so a context-respecting adapter may abort the final buffered writes on
	// shutdown; the default coalescing path flushes the final batch with a
	// background context and is more durable at shutdown.
	PersistCoalesceWindow time.Duration

	// PersistCoalesceMaxWait bounds how long a buffered update waits before it is
	// flushed, measured from the batch's first update (Hocuspocus maxDebounce).
	// Under sustained editing the debounce window keeps resetting, so flushes
	// occur every PersistCoalesceMaxWait. It schedules the flush and does not
	// bound durable state, which lags further when a write is slow or fails.
	// 0 uses the default (10s). The effective value is
	// clamped to be at least the effective PersistCoalesceWindow, so any value
	// below the window — including a negative one — resolves to the window
	// rather than the 10s default (a negative maxWait is NOT a disable switch;
	// only a negative PersistCoalesceWindow disables coalescing). Ignored when
	// coalescing is disabled.
	PersistCoalesceMaxWait time.Duration

	// PersistLocalOnly stops the server storing what an attached relay
	// delivers, for servers that share one persistence store. Without it every
	// server holding a room stores each edit, so N servers append it N times.
	// The server the edit arrived on stores it.
	//
	// A relayed apply that also integrates content only this server holds, such
	// as a peer's update parked until the relayed one supplied what it depends
	// on, is still stored (and published), so an edit is stored once in the
	// common case rather than once always. Leave it false when each server has a store of its own,
	// since that store needs every edit. Every relay-attached server sharing
	// the store needs persistence configured: one without it stores nothing
	// itself, and its peers no longer store what it publishes.
	//
	// It trades write redundancy for write volume. Until the arriving server's
	// write lands the edit is held only in memory, and the batch holding it
	// flushes PersistCoalesceWindow (two seconds by default) after the last
	// edit or PersistCoalesceMaxWait (ten seconds by default) after the first,
	// whichever comes first, so a steady stream of edits holds the earliest for
	// up to PersistCoalesceMaxWait. Those two schedule the flush, not the write:
	// a slow store takes as long as it takes, and a batch whose flush failed has
	// no retry timer of its own unless RetainedRetryFirst is set, waiting for the
	// next update, an on-demand flush such as the last peer leaving, or the room
	// stopping. A write lost in that
	// window costs more than the edits in it: the log is incremental,
	// so every later edit that depends on them is unreadable when the room is
	// next loaded. Shorten the schedule with PersistCoalesceMaxWait, or set
	// PersistCoalesceWindow to -1 to write every update, and watch the store
	// for failed writes.
	//
	// Telling a relayed commit from one that drained local content costs a
	// decode of both, skipped when their bytes are the same, as an ordinary
	// edit's are. Read when a room loads; ignored without persistence or a relay, and under
	// StoredAck, whose answers may rest only on what this server stored itself.
	PersistLocalOnly bool

	// CompactEvery, when > 0, asks a CompactableAdapter to Compact a room after
	// every N successful (non-empty) persistence flushes, bounding version
	// growth for long-lived, always-connected documents. 0 (default) compacts
	// only on room unload. Ignored when the adapter implements neither
	// CompactableAdapter nor ResidentAdapter (whose CompactResident is called
	// instead), and on the disabled (PersistCoalesceWindow < 0) path
	// (which has no flush cycle — those deployments get on-unload compaction
	// only). Like the other config fields, set it before serving; it is read
	// without synchronisation.
	CompactEvery int

	// StoredAck makes SyncStatus mean "stored" instead of "applied". With it,
	// the SyncStatus 1 answering a peer's SyncStep2 or Update is sent only once
	// the persistence adapter has stored everything of that update the sender
	// could lose; a client that keeps an edit until it is answered 1 then holds
	// every edit no store holds yet. Answers to one peer keep the order of its
	// frames, so an answer 0 waits behind the answers 1 queued before it.
	//
	// The number an answer waits for is taken under the document's lock (see
	// crdt.ApplyUpdateV1Seq), and the persistence worker tracks the longest
	// prefix of the room's commits that is stored. An Update that leaves
	// anything parked on a missing predecessor is answered once the room holds
	// all of it and that is stored. A SyncStep2's parked remainder does not hold
	// its answer: a client's SyncStep2 carries its own pending structs, which
	// nobody may ever complete, while every edit it made integrates (see
	// AckStep2ParkedRemainder). A read-only peer's SyncStep2 that the room holds
	// is answered 1 once the room's state holding it is stored.
	//
	// StoredAck needs a PersistenceAdapter and applies to connections using
	// HocuspocusFraming; it is ignored otherwise. Under it OnLoadDocument must not
	// change the document: nothing stores what that hook writes, so a load whose
	// hook changed it fails. MaxPendingAcks, MaxAckDelay and MaxParkedAckBytes
	// bound what a peer may have waiting. Set before serving.
	StoredAck bool

	// MaxPendingAcks, when > 0, closes a peer with AckLimitClose once it has more
	// than this many answers waiting under StoredAck. Due answers use at most
	// half the peer's write queue at a time, so a large backlog is released as
	// the peer reads.
	MaxPendingAcks int

	// MaxAckDelay, when > 0, closes a peer with AckLimitClose once its oldest
	// answer waiting under StoredAck has waited this long. An answer's wait
	// starts when it is queued, after the update applied. The client resends
	// whatever was not answered 1 when it reconnects.
	MaxAckDelay time.Duration

	// MaxParkedAckBytes, when > 0, bounds per room the bytes of parked Update
	// frames kept so that their answers can be released once the room holds
	// them; an Update that would pass it closes its peer with AckLimitClose.
	// Each release re-checks the kept frames at the head of their peers' queues,
	// so this also bounds what one release decodes.
	MaxParkedAckBytes int

	// AckLimitClose is the close MaxPendingAcks, MaxAckDelay and
	// MaxParkedAckBytes send. Its code must be 1000 or 3000-4999; otherwise, and
	// when it is unset, the peer is closed with 4205 "Reset Connection".
	AckLimitClose PeerClose

	// RetainedRetryFirst and RetainedRetryMax set the backoff of a retained
	// batch: a batch whose store failed (other than with ErrStorePermanent) is
	// kept and stored again RetainedRetryFirst later, then after doubling waits
	// up to RetainedRetryMax, until a store succeeds. While a retry is pending,
	// new updates join the batch without arming the coalescing timers, so an
	// outage costs one store per room per wait, and Shutdown's final flush is
	// retried the same way until Shutdown's ctx ends. The timer is on when
	// StoredAck is set or RetainedRetryFirst > 0; a zero RetainedRetryFirst then
	// means 500 ms and a zero RetainedRetryMax 30 s. When it is off, a retained
	// batch is re-flushed by the room's next update, a last-peer flush or the
	// worker's exit, and a strict-path update whose store failed is not stored
	// again unless its store was cancelled.
	RetainedRetryFirst time.Duration
	RetainedRetryMax   time.Duration

	// OnRetainedBatch, when set, is told on the room's persistence goroutine
	// when a room starts (true) or stops (false) holding a batch whose store
	// failed. doc identifies the room's residency: a room reloaded under the
	// same name has another. Every residency that was told true is told false
	// when its worker exits, whether its batch was stored or dropped.
	OnRetainedBatch func(room string, doc *crdt.Doc, retained bool)

	// OnAckEvent, when set, is told about answers under StoredAck (see
	// AckKind). It runs synchronously on the goroutine that caused the event,
	// with locks of the peer held, so it must be fast and must not call back
	// into the Server.
	OnAckEvent func(AckEvent)

	// AutoVersionEvery, when > 0, asks a VersionableAdapter to capture a labelled
	// version of a room at most this often, and only when the room changed since
	// the last version, giving a user-facing history that does not grow one entry
	// per edit. A room with no activity is never versioned; a room that changed
	// after its last version is versioned once more on unload so the session's
	// end state survives.
	//
	// The interval is measured from the previous version (or from worker start),
	// and is evaluated on persistence flushes rather than on a timer, so it is
	// checked only when there is something to version. That means the actual gap
	// between versions is AutoVersionEvery rounded up to the next flush.
	//
	// 0 (default) disables auto-versioning entirely. Ignored when the adapter does
	// not implement VersionableAdapter. Set before serving; read without
	// synchronisation.
	AutoVersionEvery time.Duration

	// clock creates timers for the persistence worker. nil in production
	// (resolves to realClock). Tests inject a fake for deterministic debounce.
	clock wsClock
	// ackClock is the answer queues' time source (ack.go); nil means real time.
	ackClock ackClock

	// mergeFn merges a batch of V1 updates. nil in production (resolves to
	// crdt.MergeUpdatesV1). Tests inject a failing merge to exercise fallback.
	mergeFn func(...[]byte) ([]byte, error)

	// MaxPendingItems caps each document's parked items and, separately, parked
	// delete ranges (crdt.WithMaxPendingItems).
	MaxPendingItems int

	// MaxIntegrateScan bounds each peer update's conflict scans
	// (crdt.ApplyOptions.MaxIntegrateScan) so one peer cannot hold a room's
	// lock for seconds; relayed and stored updates stay unbounded so every
	// node keeps the same part, and they drain the peer's parked items with no
	// bound. A peer whose update passes it, once part of the update landed, is
	// sent a SyncStep1 for the rest.
	// Zero or negative sets no bound.
	MaxIntegrateScan int

	// HandshakeTimeout caps how long a peer may stay connected without sending
	// any message after the WebSocket upgrade completes. This is the first-line
	// defense against slow-loris-style attacks where an attacker completes the
	// handshake on many connections and then sends nothing, holding goroutines
	// and buffers indefinitely. After the first successful ReadMessage the
	// deadline is cleared. Zero or negative uses the default (30 seconds).
	// See #47.
	HandshakeTimeout time.Duration

	// MaxAwarenessBytesPerRoom caps the cumulative byte size of awareness
	// state held in one room across all remote clients. Without this cap a
	// single peer can claim up to maxAwarenessClientsPerPeer (10,000)
	// clientIDs each holding the maximum per-state size (1 MiB) — up to
	// ~10 GiB of awareness state in one room. Incoming entries that would
	// push the total past this cap are silently dropped (matching the
	// existing oversized-state handling). Zero (the default) disables the
	// cap. Suggested production value: 100 MiB. See issue #48 vector B.
	MaxAwarenessBytesPerRoom int64

	// MaxAwarenessClientsPerRoom caps the number of DISTINCT awareness client
	// entries tracked in one room (live presence plus retained removal
	// tombstones). Without it a peer can invent unbounded client IDs — including
	// null-state entries, which bypass MaxAwarenessBytesPerRoom — to exhaust
	// memory. Previously-unseen client IDs past this cap are dropped. Zero (the
	// default) disables the cap. Suggested production value: 10,000.
	MaxAwarenessClientsPerRoom int

	// MaxForeignAwarenessClients caps the live awareness entries admitted into
	// one room from presence injected over the cluster relay, so a presence
	// flood on one node cannot take the room budget from clients connected to
	// this one. It is a threshold on all live entries in the room, local and
	// relayed alike: relayed presence is refused once the room holds this many,
	// while local presence is admitted up to MaxAwarenessClientsPerRoom. Zero
	// (the default) disables the sub-cap and relayed presence shares the whole
	// room budget. A value at or above a non-zero MaxAwarenessClientsPerRoom
	// has no effect, and the sub-cap is honoured when that room cap is
	// unlimited. In an N-node cluster legitimate foreign presence is about
	// (N-1)/N of a room, so size this as a large fraction of
	// MaxAwarenessClientsPerRoom, not a minority quota.
	MaxForeignAwarenessClients int

	// MaxAwarenessClientsPerConn caps how many awareness client IDs one
	// connection may hold live in its room at once, containing a flood of
	// presence at the connection that sends it. An entry that would introduce
	// one more is refused — not applied, and not forwarded to other peers or
	// the relay — while the rest of its frame still applies. Zero (the
	// default) selects 64; a negative value disables the gate and keeps the
	// previous 10,000-ID tracking ceiling on the disconnect removal slice,
	// tracking every ID named by entries the room applied. Note the inverted
	// convention: unlike the caps above, zero does not disable this one.
	//
	// Only IDs this connection introduced and that are still live count, so
	// removals and a full-state echo of IDs the room holds are free, while
	// reviving an ID that has left spends a slot again. The cap bounds
	// concurrent presence, not how many IDs a connection creates over time:
	// each one it introduces and retires leaves a tombstone, which
	// MaxAwarenessClientsPerRoom bounds and AwarenessExpiry reclaims; set both
	// if untrusted peers can reach this server. A browser tab needs one ID; a
	// trusted bridge fanning many users through one socket needs as many as it
	// carries, and since the setting is server-wide, raising it for the bridge
	// raises it for everyone. A positive value is also the ceiling on the IDs a
	// connection is tracked as owning, so disable the gate with a negative
	// value, not a huge positive one.
	//
	// With the gate on, peers cannot assert state for client ID 0, the room's
	// own awareness client, which no removal from the wire could retire. A
	// connection's departure removes the IDs it introduced and has not itself
	// removed; presence it only updated stays with whoever introduced it. If
	// one of its IDs stops being live without it (another connection's null,
	// expiry, the relay) and another connection introduces it again, both
	// answer for it, and the first to leave removes it.
	MaxAwarenessClientsPerConn int

	// AwarenessExpiry, when > 0, starts a per-room background sweep that marks a
	// remote client's presence as removed if no update for it arrives within this
	// duration. It reclaims "ghost" presence from peers that died silently
	// (mobile sleep, NAT timeout, half-open TCP) without a clean disconnect.
	// Zero (the default) disables auto-expiry. The sweep goroutine is stopped
	// when the room is evicted.
	//
	// Set this comfortably ABOVE the clients' presence keep-alive interval, or a
	// still-connected client will be expired between its keep-alives. Yjs clients
	// re-announce local presence roughly every 15s (half the y-protocols 30s
	// outdated-timeout), and that re-announce — including for a peer attached to
	// another cluster node, since awareness is relayed — refreshes the entry's
	// last-update time here. The default suggested value 30s leaves ample margin;
	// values at or below ~15s risk flapping live peers offline.
	AwarenessExpiry time.Duration

	// connSem enforces MaxConnections as a hard cap. Lazily initialised on
	// first ServeHTTP. nil when MaxConnections == 0 (unlimited).
	connSem     *semaphore.Weighted
	connSemOnce sync.Once

	// Idle-room sweeper (#183, G4). A single background goroutine per Server,
	// started lazily by ensureIdleSweeper the first time a room is created while
	// RoomIdleTimeout > 0, that periodically evicts rooms idle longer than
	// RoomIdleTimeout and enforces the MaxResidentRooms LRU bound. sweeperDone is
	// closed when the loop exits (on Shutdown), letting tests observe a clean
	// stop. sweeperStarted records whether the loop was ever launched.
	// idleSweepInterval overrides the poll cadence in tests; production derives
	// it from RoomIdleTimeout.
	sweeperOnce       sync.Once
	sweeperStarted    atomic.Bool
	sweeperDone       chan struct{}
	idleSweepInterval time.Duration
}

// connSemaphore lazily initialises and returns the server-wide connection
// semaphore. Returns nil when MaxConnections == 0 (unlimited).
func (s *Server) connSemaphore() *semaphore.Weighted {
	s.connSemOnce.Do(func() {
		if s.MaxConnections > 0 {
			s.connSem = semaphore.NewWeighted(int64(s.MaxConnections))
		}
	})
	return s.connSem
}

// checkOrigin validates the WebSocket upgrade request's Origin header.
// When AllowedOrigins is empty, a same-origin check is performed (Origin host
// must equal the HTTP Host header). Non-browser clients that omit Origin are
// always allowed. Use AllowedOrigins = []string{"*"} to allow any origin.
func (s *Server) checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		// Non-browser clients (curl, native apps) don't send Origin; permit them.
		return true
	}
	if len(s.AllowedOrigins) == 0 {
		// Same-origin fallback: compare the origin's host to the HTTP Host header.
		u, err := url.Parse(origin)
		if err != nil {
			return false
		}
		return strings.EqualFold(u.Host, r.Host)
	}
	for _, allowed := range s.AllowedOrigins {
		if originMatches(allowed, origin) {
			return true
		}
	}
	return false
}

// originMatches reports whether origin matches an AllowedOrigins entry,
// case-insensitively. An entry without "*" must equal origin exactly. An entry
// may contain one or more "*" wildcards, each matching any (possibly empty) run
// of characters, so "https://*.example.com" matches "https://app.example.com"
// and "https://pr-*---web-*.run.app" matches "https://pr-12---web-abc.run.app".
// A bare "*" matches any origin. The first and last literal segments are
// anchored to the start and end of origin, so a wildcard cannot be used to spoof
// a different host (e.g. "https://*.example.com" does not match
// "https://x.example.com.evil"). A trailing "*" is restricted to an optional
// ":<port>": "https://app.example.com*" matches "https://app.example.com" and
// "https://app.example.com:8443" but not "https://app.example.com.evil".
func originMatches(pattern, origin string) bool {
	if !strings.Contains(pattern, "*") {
		return strings.EqualFold(pattern, origin)
	}
	p := strings.ToLower(pattern)
	o := strings.ToLower(origin)
	// A trailing "*" (other than the bare "*" allow-all) must NOT act as an
	// unanchored suffix — otherwise "https://app.example.com*" would also match
	// "https://app.example.com.evil", a CORS allow-list bypass (#129 review).
	// Restrict it to an optional ":<port>" so it only covers the "host with
	// optional port" case it is intended for.
	trailingStar := p != "*" && strings.HasSuffix(p, "*")
	segs := strings.Split(p, "*")
	// First literal segment must be a prefix.
	if !strings.HasPrefix(o, segs[0]) {
		return false
	}
	o = o[len(segs[0]):]
	// Last literal segment must be a suffix.
	last := segs[len(segs)-1]
	if !strings.HasSuffix(o, last) {
		return false
	}
	o = o[:len(o)-len(last)]
	// Middle literal segments must occur in order.
	for _, mid := range segs[1 : len(segs)-1] {
		i := strings.Index(o, mid)
		if i < 0 {
			return false
		}
		o = o[i+len(mid):]
	}
	if trailingStar {
		// Whatever remains is what the trailing "*" matched; allow only an
		// optional ":<port>" so it cannot extend onto a different host.
		return isOptionalPort(o)
	}
	return true
}

// isOptionalPort reports whether s is empty or a ":<digits>" port suffix. It
// bounds what a trailing "*" in an AllowedOrigins pattern may match so the
// wildcard cannot be abused to match a different host.
func isOptionalPort(s string) bool {
	if s == "" {
		return true
	}
	if len(s) < 2 || s[0] != ':' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isValidRoomName reports whether name is a safe, non-empty room identifier.
// The rule is centralised in internal/roomname so the HTTP provider enforces
// identical limits (issue #50).
func isValidRoomName(name string) bool {
	return roomname.Valid(name)
}

// defaultRateBurst is the token-bucket burst used when MessageRateLimit is set
// but MessageRateBurst is not — enough slack to absorb a client's initial
// sync handshake batch without tripping the sustained-rate limit.
const defaultRateBurst = 32

// newPeerLimiter returns a per-peer inbound-message limiter, or nil when rate
// limiting is disabled (MessageRateLimit == 0).
func (s *Server) newPeerLimiter() *rate.Limiter {
	if s.MessageRateLimit <= 0 {
		return nil
	}
	burst := s.MessageRateBurst
	if burst <= 0 {
		burst = defaultRateBurst
	}
	return rate.NewLimiter(s.MessageRateLimit, burst)
}

// NewServer returns a new Server with an empty room store and no persistence.
func NewServer() *Server {
	s := &Server{
		rooms:       make(map[string]*room),
		shutdownCh:  make(chan struct{}),
		sweeperDone: make(chan struct{}),
		stranded:    newInFlight(),
		serving:     newInFlight(),
	}
	s.upgrader = gws.Upgrader{CheckOrigin: s.checkOrigin}
	return s
}

// Shutdown closes all peer connections, dropping input their read loops have
// not handled, and waits for their goroutines to exit or for ctx to expire.
//
// It waits for every ServeHTTP call in progress to return, so no hook that
// ServeHTTP calls (Authorize or AuthFunc, OnLoadDocument, OnFirstPeer,
// OnPeerJoin, OnTokenAuth, OnPeerUpdate, OnStateless, OnPeerLeave, OnLastPeer,
// OnUnloadDocument) is still running when it returns nil. A ServeHTTP call that
// begins after that wait is not covered, so stop accepting connections first. A
// hook that never returns holds Shutdown until ctx expires, and Shutdown then returns
// ctx.Err(). So does a relay RoomActivated or RoomDeactivated call that a
// connection started before Shutdown began and that waits on the relay
// context, which Shutdown cancels only after this wait. A hook that calls
// Shutdown waits for its own connection, so it must pass a ctx that expires.
//
// With CancelRoomCloseWaits, Shutdown also joins finalization of rooms
// removed by explicit closes, including an unload hook or a RoomDeactivated
// call already in progress. An unload hook that calls Shutdown waits for
// itself, so it must pass a context that expires.
//
// With StoredAck set or RetainedRetryFirst > 0, each room's final store is
// retried, with the retained-batch backoff, until it succeeds or ctx ends, so
// a store that keeps failing holds Shutdown until ctx expires: pass a ctx with
// a deadline. Without them the final store is attempted once.
func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownOnce.Do(func() {
		s.shutdownCtx.Store(&ctx)
		close(s.shutdownCh)
	})

	// Join the idle-room sweeper (#183, G4) before doing anything else. Closing
	// shutdownCh above only asks idleSweepLoop to exit on its next select; a
	// sweep pass already in flight (including an evictIdleRoom flush) keeps
	// running and can still fire OnUnloadDocument after Shutdown would
	// otherwise have returned, which a caller reasonably assumes means "no more
	// hooks will fire". Waiting here also keeps the sweeper from concurrently
	// mutating s.rooms while Shutdown enumerates it below. Only wait if the
	// sweeper was ever started (RoomIdleTimeout > 0 at some point); bounded by
	// ctx, like the persistDone wait further down, so a stuck sweep can't hang
	// Shutdown forever.
	if s.sweeperStarted.Load() {
		select {
		case <-s.sweeperDone:
		case <-ctx.Done():
		}
	}

	// The relay context is cancelled at the end, not here, because read loops
	// can still commit while connections close and their updates must reach a
	// live room lane.

	// Snapshot resident rooms and explicit closes that already removed theirs.
	s.rmu.RLock()
	var peers []*peer
	var roomDones []chan struct{}
	for _, done := range s.roomCloseDones {
		roomDones = append(roomDones, done)
	}
	for _, r := range s.rooms {
		r.mu.Lock()
		for p := range r.peers {
			peers = append(peers, p)
		}
		r.mu.Unlock()
		// Stop this room's awareness auto-expiry sweep (if AwarenessExpiry>0
		// started one). Pre-#183, every empty room was evicted on last-peer-leave,
		// which already called awareness.Destroy(); with idle-resident rooms
		// (RoomIdleTimeout>0) a room can now sit in s.rooms with no peers and
		// never get evicted before Shutdown, leaking its sweep goroutine forever.
		// Safe to call unconditionally here: awareness is allocated synchronously
		// in createRoomPlaceholder (even for a still-loading room), and Destroy is
		// idempotent/concurrency-safe, so this cannot double-stop or race the
		// eviction/CloseRoom/handleDisconnect paths that may also call it.
		r.awareness.Destroy()
		// Only read the persistence fields once the room's load has completed:
		// loadRoom sets r.persistDone off-lock, then closes r.ready, so observing
		// a closed ready is the happens-before that publishes the write (#182). A
		// still-loading room has no peers and no worker yet — nothing to drain.
		select {
		case <-r.ready:
			if r.persistDone != nil {
				roomDones = append(roomDones, r.persistDone)
			}
		default:
		}
	}
	s.rmu.RUnlock()

	// Close each connection; each read loop drops unhandled input and runs
	// handleDisconnect.
	for _, p := range peers {
		p.closeConn()
	}

	// Join the connections. The count also covers a connection in teardown,
	// which is no longer in r.peers. Once Shutdown has begun, teardown and room
	// creation skip the relay calls, which may wait on the relay context that
	// Shutdown cancels below (see teardownRelayRoom). A call a connection
	// started before can still hold this join until it returns or ctx expires.
	s.serving.wait(ctx)

	// Join the persistence workers and the finalizers of explicitly removed rooms.
	for _, done := range roomDones {
		if waitCloseSignal(ctx, done) != nil {
			break
		}
	}

	// Join the stranded writers, since a read loop can still commit while its
	// connection closes and its adapter write must finish before Shutdown
	// returns.
	//
	// Placed HERE deliberately: after the persistence join (a stranded writer
	// cannot even start until its worker has exited) and before the relay steps
	// below, so #202's retire→drain→join→cancel ordering is untouched. Bounded
	// by ctx like every other wait in this function, so a wedged adapter costs
	// the caller its deadline and shows up as ctx.Err() rather than as a hang.
	//
	// This bounds what Shutdown can see; it is not a claim of losslessness.
	// Three limits, all real:
	//
	//   - A commit that begins after the counter reads zero is not covered, and
	//     cannot be: any holder of a *crdt.Doc is a producer the server has no
	//     way to join. (The connection join above covers peer read loops that
	//     began before it saw zero.)
	//   - Neither is a room this function never enumerated. The snapshot above
	//     is taken once and skips rooms still mid-load, and ServeHTTP has no
	//     shutdownCh gate, so a connection accepted while Shutdown runs can
	//     create a room — or finish loading one — afterwards. Nothing waits on
	//     that room's persistDone, so a commit into it can return from Transact
	//     with the update merely buffered. Callers who need the documented
	//     guarantee must stop accepting connections BEFORE calling Shutdown
	//     (see docs/PERSISTENCE.md). Pre-existing; recorded here because the
	//     join above would otherwise read as covering it.
	//   - Conversely the counter covers EVERY commit, not only the stranded
	//     ones (that breadth is required — see Server.stranded), so a
	//     sustained writer can hold this wait open until ctx expires even
	//     though nothing is stuck.
	s.stranded.wait(ctx)

	// Wind down outbound relay delivery (#202), in three ordered steps. The
	// peers are gone and the persistence drain is over, so nothing can feed
	// the lanes anymore (Apply/BroadcastUpdate/Inject have been refusing
	// since shutdownCh closed); whatever the lanes still hold is the final
	// outbound tail.
	//
	// 1. Retire every remaining lane (rooms evicted during the connection
	//    closes above already retired theirs via stopRelayLane; this catches
	//    idle-resident and Apply-created rooms). Each worker sees its done
	//    channel close and performs its usual final drain — under the relay
	//    context, which is STILL LIVE, so the tail is actually published.
	// 2. Join the workers, bounded by ctx: Shutdown does not return while a
	//    relay.Publish is in flight unless the caller's deadline forces it.
	// 3. Cancel the relay context. This stops the relay's per-node inbound
	//    delivery goroutine and unwedges any Publish still blocked past the
	//    caller's deadline — a conforming Relay returns on ctx cancellation,
	//    and every payload a cancelled Publish abandons is counted in
	//    RelayStats().Dropped by publishRelay, so a Shutdown that could not
	//    deliver never reads as lossless. The second join then reaps the
	//    unwedged workers; with ctx already expired it returns immediately,
	//    in which case ctx.Err() below tells the caller the join is
	//    incomplete.
	//
	// It does NOT Close the relay — the caller owns the relay lifetime and
	// must Close() it once every attached server is done, because a single
	// relay is commonly shared across multiple in-process Servers (the
	// MemRelay pattern) and Closing it would stop delivery for all of them
	// (FIX C). No-op when no relay is attached.
	st := s.relayAttach.Load()
	if st != nil {
		select {
		case <-st.attached:
		default:
			// The attach never finished. Its lanes are parked on a gate only
			// AttachRelay can close, and a relay whose Start runs until its
			// context dies is waiting for the very cancel below — so joining
			// those workers first would wait on both forever. Cancelling now
			// unwedges them; they count their undeliverable backlog, as any
			// cancelled publish does.
			st.cancel()
		}
	}
	s.retireRelayLanes(false)
	s.waitRelayWorkers(ctx)
	if st != nil {
		st.cancel()
	}
	s.waitRelayWorkers(ctx)

	return ctx.Err()
}

// shuttingDown reports whether Shutdown has begun. False on a zero-value
// Server, whose shutdownCh is nil.
func (s *Server) shuttingDown() bool {
	select {
	case <-s.shutdownCh:
		return true
	default:
		return false
	}
}

// waitRelayWorkers blocks until every lane worker has returned or ctx
// expires, whichever comes first. The helper goroutine holds no lock and
// exits as soon as the WaitGroup drains, so an expired-ctx return leaks it
// only for as long as the workers themselves keep running.
func (s *Server) waitRelayWorkers(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		s.relayWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// NewServerWithPersistence returns a Server that loads and stores room state
// via the given PersistenceAdapter on every room creation and transaction.
func NewServerWithPersistence(p PersistenceAdapter) *Server {
	s := NewServer()
	s.persistence = p
	return s
}

// GetDoc returns the document for the given room, or nil if no peer has
// connected to that room yet.
//
// A room that is still loading (its off-lock LoadDoc + decode + OnLoadDocument
// has not finished; #182) is reported as not-yet-present — GetDoc returns nil
// rather than block or expose a doc that is being mutated by the loader. This
// matches the documented "no room yet" contract: the result is an
// immediately-stale snapshot. Once the load completes, GetDoc returns the doc;
// if the load failed, the room was removed and GetDoc returns nil.
func (s *Server) GetDoc(name string) *crdt.Doc {
	s.rmu.RLock()
	r, ok := s.rooms[name]
	s.rmu.RUnlock()
	if !ok {
		return nil
	}
	select {
	case <-r.ready:
		if r.loadErr != nil {
			return nil
		}
		return r.doc
	default:
		return nil // still loading; do not expose a doc under construction
	}
}

// getOrCreateRoom returns the room for name, creating it on first use.
//
// Room load — LoadDoc (I/O), full-state decode, and the OnLoadDocument hook —
// runs OFF the global rooms lock (#182, G3). s.rmu is held only for the O(1)
// map operations of createRoomPlaceholder; the load itself happens in loadRoom
// with s.rmu released, so one slow or large load never stalls create / lookup /
// evict for every other room process-wide.
//
// The load runs under ctx, the context of the caller that creates the room:
// the OnLoadDocument hook receives it, and so does an adapter that implements
// PersistenceAdapterLoadContext. A nil ctx is context.Background().
//
// The creating goroutine (created==true) performs the load and closes r.ready;
// every other caller — including a caller for the same still-loading room —
// waits on r.ready rather than on s.rmu. On load failure the placeholder has
// already been removed from s.rooms and r.loadErr is returned to all waiters.
//
// When a new room is loaded and a relay is attached, the relay's RoomActivated
// callback fires AFTER r.ready is closed (#133): RoomActivated may synchronously
// replay stream history via Sink.Inject, which re-enters getOrCreateRoom. By
// that point the placeholder is published AND ready is closed, so the re-entrant
// call finds the room and returns off an already-closed barrier instead of
// self-deadlocking on the non-reentrant s.rmu.
func (s *Server) getOrCreateRoom(ctx context.Context, name string) (*room, bool, error) {
	return s.getOrCreateRoomFor(ctx, name, false)
}

// getOrCreateRoomFor is getOrCreateRoom that counts a WS join in rm.joining.
func (s *Server) getOrCreateRoomFor(ctx context.Context, name string, join bool) (*room, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r, created, err := s.createRoomPlaceholder(name, join)
	if err != nil {
		return nil, false, err
	}
	if created {
		// This goroutine owns the load. It runs with s.rmu released; other
		// callers (same or different room) never block on it via s.rmu.
		s.loadRoom(ctx, r, name)
		if r.loadErr == nil {
			s.activateRelayRoom(r, name)
		}
	} else {
		// Cancelling one waiter must not cancel the shared load.
		select {
		case <-r.ready:
		case <-ctx.Done():
		}
		if err := ctx.Err(); err != nil {
			if s.release(r, join) {
				s.reapAsync(name, r)
			}
			return nil, false, err
		}
	}
	if r.loadErr != nil {
		return nil, false, r.loadErr
	}

	// #183 (G4): start the idle-room sweeper lazily on first room creation when
	// RoomIdleTimeout > 0. getOrCreateRoom is the single funnel for every room
	// creation (peer upgrade, Apply, BroadcastUpdate, relay Inject), so this
	// covers all of them; the sync.Once makes it a cheap no-op afterwards and a
	// no-op entirely in eager-evict mode (RoomIdleTimeout == 0).
	s.ensureIdleSweeper()

	// NOTE (#183): idleSince is deliberately NOT cleared here. Looking a room up
	// is not the same causal event as a peer becoming present: for the WS join
	// path (ServeHTTP) there is a wide window — a semaphore acquire plus the full
	// Upgrade handshake — between this return and the peer actually registering
	// in rm.peers. Clearing at lookup time desynced idleSince from true room
	// occupancy two ways:
	//   1. peer A (sole occupant) leaves inside that window: handleDisconnect saw
	//      len(peers)==0 (the joining peer B not yet registered), stamped idle,
	//      and B then registered onto an occupied room whose stale stamp nothing
	//      cleared — a room with a LIVE peer eligible for idle eviction; and
	//   2. the request failing after this lookup (semaphore denial / Upgrade
	//      error) left a genuinely-empty, previously-idle room with its stamp
	//      wiped and no disconnect to re-stamp it — never reaped.
	// So the JOIN path clears idleSince in the SAME rm.mu section that mutates
	// rm.peers (see ServeHTTP), tying "not idle" to "a peer is present." The
	// immediate-mutation callers (relay Inject, admin Apply) that mutate the doc
	// with no registration delay clear it themselves right after this returns,
	// and restamp it on return when no peer is present (markIdleIfEmpty).
	return r, created, nil
}

// createRoomPlaceholder returns the room for name. If it already exists the
// existing room is returned with created=false; otherwise a PLACEHOLDER room —
// doc/awareness/peer map allocated but NOT yet bootstrapped from persistence — is
// published into s.rooms with an open ready barrier and returned with
// created=true so the caller performs the off-lock load. s.rmu is held only for
// the duration of these O(1) allocations and the single map write; no I/O and no
// O(doc) work happens under the lock (#182).
func (s *Server) createRoomPlaceholder(name string, join bool) (*room, bool, error) {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	if r, ok := s.rooms[name]; ok {
		// Increment inflight under s.rmu (which we still hold) so a concurrent
		// evictIdleRoom — which also takes s.rmu — cannot interleave between this
		// lookup and the increment (#193 review). Balanced by exactly one
		// releaseInflight (or the ServeHTTP peer-registration inflight--).
		r.mu.Lock()
		r.enter(join)
		r.mu.Unlock()
		return r, false, nil
	}
	if s.MaxRooms > 0 && len(s.rooms) >= s.MaxRooms {
		return nil, false, ErrTooManyRooms
	}
	// The pending cap stays lifted until loadRoom has loaded the stored state.
	docOpts := []crdt.DocOption{crdt.WithMaxPendingItems(math.MaxInt)}
	aw := awareness.New(0)
	if s.MaxAwarenessBytesPerRoom > 0 {
		aw.SetMaxBytes(s.MaxAwarenessBytesPerRoom)
	}
	if s.MaxAwarenessClientsPerRoom > 0 {
		aw.SetMaxClients(s.MaxAwarenessClientsPerRoom)
	}
	if s.MaxForeignAwarenessClients > 0 {
		aw.SetMaxForeignClients(s.MaxForeignAwarenessClients)
	}
	if s.AwarenessExpiry > 0 {
		// Background sweep; stopped via aw.Destroy() when the room is evicted, or
		// when the off-lock load fails (loadRoom removes the placeholder).
		aw.StartAutoExpiry(s.AwarenessExpiry)
	}
	r := &room{
		doc:       crdt.New(docOpts...),
		awareness: aw,
		peers:     make(map[*peer]struct{}),
		ready:     make(chan struct{}),
	}
	if s.MaxPeersPerRoom > 0 {
		r.peerSem = semaphore.NewWeighted(int64(s.MaxPeersPerRoom))
	}
	if old := s.retiring[name]; old != nil {
		r.after = old.retired
	}
	// Increment inflight before publishing, under s.rmu (uniform with the
	// existing-room path above, even though no other caller can hold a
	// reference to r yet). Balanced by exactly one releaseInflight (or the
	// ServeHTTP peer-registration inflight--).
	r.mu.Lock()
	r.enter(join)
	r.mu.Unlock()
	s.rooms[name] = r
	return r, true, nil
}

// releaseInflight drops a room's inflight-join count. Every successful
// getOrCreateRoom must be balanced by exactly one releaseInflight (or, for the
// WS join path, one inflight-- at peer registration). It reports whether the
// room's last peer left while callers were inside it, in eager-evict mode, and
// this was the last of those callers: the eviction handleDisconnect skipped
// is now the caller's to do.
func (s *Server) releaseInflight(rm *room) (reap bool) {
	return s.release(rm, false)
}

// releaseJoin is releaseInflight for a WS join that registers no peer.
func (s *Server) releaseJoin(rm *room) (reap bool) {
	return s.release(rm, true)
}

func (s *Server) release(rm *room, join bool) (reap bool) {
	rm.mu.Lock()
	rm.inflight--
	if join {
		rm.joining--
	}
	rm.epoch++
	reap = rm.inflight == 0 && rm.evictPending
	rm.mu.Unlock()
	return reap
}

// enter counts a caller into the room; rm.mu must be held.
func (rm *room) enter(join bool) {
	rm.inflight++
	if join {
		rm.joining++
	}
}

// releaseInflightAsync is releaseInflight for Apply and relay Inject, which
// reap on a goroutine Shutdown joins: an eviction tears the room's relay down,
// which must not run inside a relay delivery.
func (s *Server) releaseInflightAsync(name string, rm *room) {
	if s.releaseInflight(rm) {
		s.reapAsync(name, rm)
	}
}

// reapAsync evicts rm on a goroutine Shutdown joins, unless Shutdown has begun.
// A room has one reap at a time; a request during it makes that reap go again.
func (s *Server) reapAsync(name string, rm *room) {
	rm.mu.Lock()
	if rm.reaping {
		rm.evictPending = true
		rm.mu.Unlock()
		return
	}
	rm.reaping = true
	rm.mu.Unlock()
	// Counted in before the check: Shutdown closes shutdownCh before it waits.
	s.serving.enter()
	if s.shuttingDown() {
		s.serving.leave()
		s.endReap(rm, true)
		return
	}
	go func() {
		defer s.serving.leave()
		for {
			rm.mu.Lock()
			rm.evictPending = false
			rm.mu.Unlock()
			evicted := s.evictIdleRoom(name, rm, time.Time{})
			if !s.endReap(rm, evicted || s.shuttingDown()) {
				return
			}
		}
	}()
}

// endReap releases rm's reap unless done is false and a request came in for an
// empty room meanwhile, in which case it reports that the reap should go again.
func (s *Server) endReap(rm *room, done bool) (again bool) {
	rm.mu.Lock()
	again = !done && rm.evictPending && rm.inflight == 0 && len(rm.peers) == 0 &&
		rm.lastPeerHooks == 0
	rm.reaping = again
	rm.mu.Unlock()
	return again
}

// retireLocked holds back loads of name until retireDone, for rm just removed
// from s.rooms with updates its worker stores only on exit (other evictions
// keep a room their flush failed for); s.rmu must be held.
func (s *Server) retireLocked(name string, rm *room) {
	if rm.persistDone == nil {
		return
	}
	if s.retiring == nil {
		s.retiring = make(map[string]*room)
	}
	rm.retired = make(chan struct{})
	s.retiring[name] = rm
}

// retireDone releases the loads retireLocked held back, once rm's worker has
// exited.
func (s *Server) retireDone(name string, rm *room) {
	if rm.retired == nil {
		return
	}
	s.rmu.Lock()
	if s.retiring[name] == rm {
		delete(s.retiring, name)
	}
	s.rmu.Unlock()
	close(rm.retired)
}

// loadRoom performs the off-lock room load for a freshly created placeholder:
// LoadDoc + full-state decode + the OnLoadDocument hook. s.rmu is NOT held here.
//
// On success it wires the persistence worker and relay observers (AFTER the
// bootstrap decode, so the loaded state is not re-persisted or re-relayed —
// preserving the pre-#182 registration timing) and closes r.ready. Because no
// other goroutine may touch r.doc until ready closes (all consumers gate on it),
// registering observers just before close(ready) still misses no update.
//
// On failure it records r.loadErr, removes the placeholder from s.rooms
// (re-acquiring s.rmu for the O(1) delete) and stops the awareness sweep, then
// closes r.ready to wake every waiter with the error. r.ready is always closed
// exactly once, on both paths.
//
// A panic raised by the adapter's LoadDoc or by the state decode (a buggy or
// malicious adapter, or malformed persisted bytes) is recovered by
// loadRoomDoc and funneled into loadErr rather than propagating: without this,
// the placeholder is already published in s.rooms but r.ready is never
// closed, so every future getOrCreateRoom/BroadcastUpdate/CloseRoom for this
// room parks on <-r.ready forever — a permanent goroutine/connection/MaxRooms
// leak that administrative CloseRoom cannot even clear (#182 follow-up).
func (s *Server) loadRoom(ctx context.Context, r *room, name string) {
	if r.after != nil {
		<-r.after // the old worker's exit; no peer's apply is in flight by then
	}
	loadErr := s.loadRoomDoc(ctx, r, name)
	loadedSeq := r.doc.CommitSeq()
	// #60 — fire OnLoadDocument AFTER persistence bootstrap but BEFORE the
	// persistence worker starts, so a hook returning an error fails room creation
	// cleanly. Runs off-lock now (#182), so a slow hook no longer stalls other
	// rooms. A panic in the hook is recovered (logged at Error with the stack)
	// and treated as a hook-failure error.
	if loadErr == nil {
		if hook := s.OnLoadDocument; hook != nil {
			var hookErr error
			s.safeHook("OnLoadDocument", func() {
				hookErr = hook(ctx, name, r.doc)
			})
			if hookErr != nil {
				loadErr = fmt.Errorf("OnLoadDocument for room %q: %w", name, hookErr)
			} else if s.storedAck() && r.doc.CommitSeq() != loadedSeq {
				// Nothing stores what the hook writes, yet persistBase would count
				// it as stored and a SyncStatus 1 could rest on it.
				loadErr = fmt.Errorf("OnLoadDocument for room %q changed the document, which StoredAck does not allow", name)
			}
		}
	}
	// Cap only once the stored state is in, from the store or from
	// OnLoadDocument, since it can hold more than the cap.
	r.doc.SetMaxPendingItems(s.MaxPendingItems)

	if loadErr != nil {
		s.failRoomLoad(r, name, loadErr)
		return
	}

	if s.persistence != nil {
		// Serialise persistence writes through a buffered channel so that a
		// slow storage backend does not block the Transact caller (N-H7) and
		// writes arrive in order. Registered AFTER the bootstrap decode so the
		// loaded state is not re-persisted.
		r.persistCh = make(chan persistItem, 256)
		r.persistStop = make(chan struct{})
		r.persistDone = make(chan struct{})
		r.persistRetire = make(chan struct{})
		r.flushReq = make(chan chan bool)
		// persistBase counts every commit up to it as stored, so it is the
		// number the load ended at. A goroutine an OnLoadDocument hook left
		// behind could commit since; under StoredAck the check after the
		// registration then fails the load.
		r.persistBase = loadedSeq
		r.storedSeq.Store(r.persistBase)
		storedAck := s.storedAck()
		// Another server's store cannot be waited for, so under StoredAck this
		// one stores relayed content too.
		r.persistLocalOnly = s.PersistLocalOnly && !storedAck
		persist := func(update persistItem) {
			// #229 — handing the update to persistCh is only safe while the
			// worker is still reading it. The worker publishes its retirement
			// by closing persistRetire BEFORE its final drain, which gives this
			// observer two airtight cases and no third one:
			//
			//   1. persistRetire is still open when the send completes. Then
			//      close(persistRetire) — and therefore the final drain that
			//      follows it — happens after the send, so the buffered element
			//      is still there to be drained. Nothing to do.
			//   2. persistRetire is already closed. A select whose case is a
			//      closed channel is always ready, so the check below sees it
			//      with certainty (no scheduling window), and this goroutine
			//      takes over the write itself.
			//
			// The escape hatch must stay: without it a producer would block
			// forever on a full 256-slot buffer once the worker has gone. What
			// #229 changes is that the escape hatch now has a durable
			// destination instead of dropping the update on the floor.
			//
			// The enter/leave pair brackets the WHOLE observer, including the
			// latch reads, so Shutdown can see this goroutine from before it
			// decides whether it must write. Registering only inside the
			// retirement branches would leave a gap in which Shutdown observes
			// zero and returns while this goroutine is already committed to a
			// write it has not started (see Server.stranded).
			s.stranded.enter()
			defer s.stranded.leave()

			select {
			case r.persistCh <- update:
				// Case 1 unless retirement began in between; re-check, since
				// select picks uniformly among ready cases and may have taken
				// the send even with persistRetire already closed.
				select {
				case <-r.persistRetire:
					s.persistStranded(r, name, nil)
				default:
				}
			case <-r.persistRetire:
				s.persistStranded(r, name, &update)
			}
		}
		// StoredAck needs commit numbers, which only OnCommit gives. Otherwise
		// persistence stays an OnUpdate observer, ahead of those added after the
		// load, so a slow one of theirs cannot hide a commit from Shutdown.
		var unsubscribe func()
		if storedAck {
			unsubscribe = r.doc.OnCommit(func(c crdt.CommittedUpdate) {
				persist(persistItem{seq: c.Seq, update: c.Update})
			})
		} else {
			unsubscribe = r.doc.OnUpdate(func(update []byte, origin any) {
				if r.persistLocalOnly && r.onlyRelayed(update, origin) {
					return // the server the content arrived on stores it
				}
				persist(persistItem{update: update})
			})
		}
		if storedAck && r.doc.CommitSeq() != r.persistBase {
			unsubscribe()
			s.failRoomLoad(r, name, fmt.Errorf("room %q changed while its persistence attached, which StoredAck does not allow", name))
			return
		}
		s.startPersistenceWorker(r, name)
	}
	// Registered after the persistence observer, which onlyRelayed relies on.
	// Wire relay observers (doc.OnUpdate + awareness.OnUpdate) so local changes
	// are published to other nodes. Registered AFTER the bootstrap decode (so the
	// loaded state is not re-relayed) but BEFORE close(ready) — since no consumer
	// may mutate r.doc until ready closes, no local change is missed. No-op when
	// no relay is attached. RoomActivated is fired by getOrCreateRoom off-lock
	// after ready closes (#133).
	if st := s.relayAttach.Load(); st != nil {
		s.registerRelayObservers(r, name, st)
	}
	close(r.ready)
}

// loadRoomDoc performs the persistence LoadDoc call and, if data was returned,
// the full-state V1 decode into r.doc. A panic raised by either — a
// buggy/malicious PersistenceAdapter, or a decode panic on malformed/corrupt
// persisted bytes — is recovered and converted into the returned error rather
// than propagating up through loadRoom. This must NOT re-panic: the caller
// (the goroutine that published the placeholder into s.rooms) has to reach
// failRoomLoad/close(r.ready) so waiters wake with an error instead of
// parking on r.ready forever (#182 follow-up).
func (s *Server) loadRoomDoc(ctx context.Context, r *room, name string) (loadErr error) {
	if s.persistence == nil {
		return nil
	}
	defer func() {
		if rv := recover(); rv != nil {
			method := "LoadDoc"
			switch s.persistence.(type) {
			case ResidentAdapter:
				method = "LoadResident"
			case PersistenceAdapterLoadContext:
				method = "LoadDocContext"
			}
			loadErr = fmt.Errorf("%s panic for room %q: %v", method, name, rv)
		}
	}()
	data, err := s.loadStored(ctx, name, r.doc)
	switch {
	case err != nil:
		return fmt.Errorf("loading room %q: %w", name, err)
	case s.storedAck() && r.doc.CommitSeq() != 0:
		// Only a ResidentAdapter holds the document here. As with
		// OnLoadDocument, nothing stores what it writes, yet persistBase would
		// count it as stored.
		return fmt.Errorf("LoadResident for room %q changed the document, which StoredAck does not allow", name)
	case len(data) > 0:
		if err := crdt.ApplyUpdateV1(r.doc, data, nil); err != nil {
			return fmt.Errorf("bootstrapping room %q: %w", name, err)
		}
	}
	return nil
}

// failRoomLoad is the single failure path shared by every loadRoom failure
// mode (LoadDoc error, decode error, OnLoadDocument hook error, or a
// recovered LoadDoc/decode panic via loadRoomDoc): remove the placeholder
// from s.rooms under s.rmu (O(1) delete, guarded by pointer identity in case
// it was already replaced), stop the awareness auto-expiry sweep, record
// loadErr, then close r.ready so every waiter — including the caller that
// created the placeholder — wakes with the error instead of blocking.
func (s *Server) failRoomLoad(r *room, name string, loadErr error) {
	s.rmu.Lock()
	if cur, ok := s.rooms[name]; ok && cur == r {
		delete(s.rooms, name)
	}
	s.rmu.Unlock()
	r.awareness.Destroy()
	r.loadErr = loadErr
	close(r.ready)
}

// ServeHTTP upgrades the request to WebSocket and runs the peer sync loop.
// Room name is taken from the {room} path variable (Go 1.22 ServeMux) or
// falls back to the last path segment.
//
// Cancelling the request context ends the connection. If the context was
// cancelled with a cause (context.WithCancelCause) that implements
// CloseCode() (int, string), directly or wrapped, ServeHTTP first sends the
// peer a close frame with that code and reason, so an embedder can end one
// session with an application close code (4000–4999) such as "session
// revoked", and waits up to five seconds for the peer's own close frame
// before it closes the socket (RFC 6455's closing handshake), since a socket
// closed while the peer is still sending is reset and the peer then loses the
// frame. Only 1000 and 3000–4999 are sent; the reason is truncated to 123
// bytes and invalid UTF-8 is dropped from it. The peer's input is ignored from
// the cancel on. Any other cause, or an unsendable code, closes the socket
// without a close frame, as before.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.serving.enter() // Shutdown joins every connection, its teardown included
	defer s.serving.leave()

	// SlowPeerResync writes the room's whole state to a slow peer past its
	// write queue, so past OnPeerSend: a server that sets both serves no one.
	if s.OnPeerSend != nil && s.SlowPeerPolicy == SlowPeerResync {
		s.log().Error("OnPeerSend is set with SlowPeerResync, which writes past it; refusing the connection")
		http.Error(w, "server misconfigured", http.StatusInternalServerError)
		return
	}

	// Authorize (issue #59) takes precedence over AuthFunc when both are set: it
	// both accepts/rejects and reports per-connection config (read-only). AuthFunc
	// grants read-write. Rejecting either way is a 401 before the upgrade.
	var (
		readOnly         bool
		awarenessWhileRO bool
		identity         any
	)
	switch {
	case s.Authorize != nil:
		cfg, ok := s.Authorize(r)
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		readOnly, awarenessWhileRO, identity = cfg.ReadOnly, cfg.AwarenessWhileReadOnly, cfg.Identity
	case s.AuthFunc != nil:
		if !s.AuthFunc(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}

	name := r.PathValue("room")
	if name == "" {
		name = path.Base(r.URL.Path)
	}
	if !isValidRoomName(name) {
		http.Error(w, "invalid room name", http.StatusBadRequest)
		return
	}

	rm, created, err := s.getOrCreateRoomFor(r.Context(), name, true)
	if err != nil {
		if errors.Is(err, ErrTooManyRooms) {
			http.Error(w, "too many rooms", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "room unavailable", http.StatusInternalServerError)
		return
	}

	// Enforce per-room and server-wide connection limits before upgrading so
	// that rejected requests get a clean HTTP 503 rather than an abrupt close
	// after the WebSocket handshake (N-H5).
	// semaphore.Weighted.TryAcquire provides a hard guarantee: never more than
	// the configured cap simultaneously, regardless of burst pattern.
	if rm.peerSem != nil && !rm.peerSem.TryAcquire(1) {
		s.log().Debug("MaxPeersPerRoom cap reached", "room", name)
		http.Error(w, "room full", http.StatusServiceUnavailable)
		// Reap a room this request created, or one whose last peer left
		// while this failed join held it, on the room's one reap goroutine.
		if s.releaseJoin(rm) || created {
			s.reapAsync(name, rm)
		}
		return
	}
	if sem := s.connSemaphore(); sem != nil && !sem.TryAcquire(1) {
		if rm.peerSem != nil {
			rm.peerSem.Release(1) // release per-room ticket we just acquired
		}
		s.log().Debug("MaxConnections cap reached")
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		if s.releaseJoin(rm) || created {
			s.reapAsync(name, rm)
		}
		return
	}

	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		if rm.peerSem != nil {
			rm.peerSem.Release(1)
		}
		if sem := s.connSemaphore(); sem != nil {
			sem.Release(1)
		}
		if s.releaseJoin(rm) || created {
			s.reapAsync(name, rm)
		}
		return
	}
	// Reject frames larger than maxWSMessageBytes before buffering them.
	// Without this, a single 4 GB frame would be fully read into memory before
	// any application-level validation could reject it.
	ws.SetReadLimit(s.maxMessageBytes())

	connCtx, cancelConn := context.WithCancel(r.Context())
	defer cancelConn()
	p := &peer{
		conn:              ws,
		room:              rm,
		roomName:          name,
		server:            s,
		done:              make(chan struct{}),
		left:              make(chan struct{}),
		clientIDs:         make(map[uint64]struct{}),
		writeCh:           make(chan []byte, s.peerWriteQueueSize()),
		writerDone:        make(chan struct{}),
		writeBudget:       s.PeerWriteQueueBytes,
		limiter:           s.newPeerLimiter(),
		readOnly:          readOnly,
		awarenessWhileRO:  awarenessWhileRO,
		identity:          identity,
		hocuspocusFraming: s.HocuspocusFraming,
		ctx:               connCtx,
		cancelCtx:         cancelConn,
	}
	if s.OnPeerSend != nil {
		p.heldKick = make(chan struct{}, 1)
	}

	// Verify the room is still in the server map before adding the peer.
	// Holding rmu.RLock prevents handleDisconnect from deleting the room
	// (it needs rmu.Lock), closing the TOCTOU window between getOrCreateRoom
	// and peer addition.
	s.rmu.RLock()
	if current, ok := s.rooms[name]; !ok || current != rm {
		s.rmu.RUnlock()
		if rm.peerSem != nil {
			rm.peerSem.Release(1)
		}
		if sem := s.connSemaphore(); sem != nil {
			sem.Release(1)
		}
		// This request never registers a peer for rm; release its inflight
		// count so it cannot spuriously block a future eviction (#193 review).
		s.releaseJoin(rm)
		_ = ws.Close() // close errors during teardown are expected; not logged
		return
	}
	rm.mu.Lock()
	rm.peers[p] = struct{}{}
	firstPeer := len(rm.peers) == 1 // #60: 0→1 transition
	// #183: clear idleSince in the SAME rm.mu section that adds the peer, so
	// "not idle" is tied to true occupancy. handleDisconnect stamps idleSince
	// under this same rm.mu (after re-checking len(rm.peers)==0), so a
	// concurrent last-peer-leave / rejoin can only interleave as one of:
	//   - stamp then register: this clear wins, occupied room ends non-idle;
	//   - register then stamp: handleDisconnect sees len(peers)>=1 and does not
	//     stamp at all.
	// Either way an occupied room never keeps a stale idle stamp.
	rm.idleSince = time.Time{}
	rm.evictPending = false
	// This inflight join is now a registered peer: convert it atomically with
	// the peers++ above rather than calling releaseInflight (#193 review).
	rm.inflight--
	rm.joining--
	rm.mu.Unlock()
	s.rmu.RUnlock()

	ctx := r.Context()

	// #60 — OnFirstPeer fires after all server locks are released so the
	// hook is free to do blocking work (warm caches, open connections,
	// emit metrics) without holding up other peers from joining. A panic
	// in the hook is recovered + logged; the peer handshake below
	// continues regardless.
	if firstPeer {
		if hook := s.OnFirstPeer; hook != nil {
			s.safeHook("OnFirstPeer", func() { hook(ctx, name) })
		}
	}

	// Start the per-peer writer ONLY after the peer is registered with the
	// room. From this point handleDisconnect (deferred below) owns the
	// runWriter teardown via close(writeCh) + <-writerDone. Before this
	// point, a TOCTOU loss returned without cleanup, leaking runWriter (#33).
	go p.runWriter()

	// On its own goroutine, so a hook that closes this connection and waits for
	// its read loop, as CloseRoom(name, true) does, can return.
	if hook := s.OnPeerJoin; hook != nil {
		p.joinDone = make(chan struct{})
		info := p.info() // copied before the read loop, which may replace the identity
		go func() {
			defer close(p.joinDone)
			s.safeHook("OnPeerJoin", func() { hook(p.ctx, info) })
		}()
	}

	// answered is whether the read loop ended on the peer's close frame, which
	// completes a closing handshake the server began.
	answered := false
	defer func() {
		close(p.done) // H1: unblock the context-watcher goroutine
		// A lingering socket still counts towards MaxConnections.
		p.holdsConnSlot = p.endReading()
		if p.holdsConnSlot {
			defer func() {
				if sem := s.connSemaphore(); sem != nil {
					sem.Release(1)
				}
			}()
		}
		if !p.holdsConnSlot {
			p.handleDisconnect(ctx)
			_ = ws.Close() // close errors during teardown are expected; not logged
			return
		}
		// Beside the teardown, whose hooks and final store can block.
		socketClosed := make(chan struct{})
		go func() {
			defer close(socketClosed)
			<-p.writerDone // it may still be sending the close frame
			if p.closeSent.Load() && !answered {
				p.lingerClose()
				return
			}
			_ = ws.Close()
		}()
		p.handleDisconnect(ctx)
		<-socketClosed
	}()

	// A room whose store failed permanently stays registered until its close
	// gets through (dropRoomPermanent); a peer joining it meanwhile gets the
	// same close as the peers it had.
	if p.closeIfPermanent() {
		return
	}

	// Close the WebSocket when the embedder cancels the request context, or on
	// Shutdown (shutdownCh). This unblocks the read loop below. net/http does
	// not cancel the context of a hijacked connection before ServeHTTP returns.
	go func() {
		select {
		case <-ctx.Done():
			// A cause naming a close code is sent to the peer before the socket
			// closes.
			if code, reason, ok := causeClose(context.Cause(ctx)); ok {
				p.closeWith(code, reason)
				return
			}
			p.closeConn()
		case <-s.shutdownCh:
			p.closeConn()
		case <-p.done: // H1: read loop exited normally; nothing to do
		}
	}()

	// The room's state goes only in answer to the peer's own step-1, so a
	// joiner receives it once.
	frames := [][]byte{syncFrame(ygsync.EncodeSyncStep1(rm.doc))}
	// Awareness goes only when someone is present, as the reference servers
	// send it.
	if len(rm.awareness.GetStates()) > 0 {
		frames = append(frames, awarenessFrame(rm.awareness.EncodeUpdate(nil)))
	}
	// Queued together, outside PeerWriteQueueBytes (see writeHandshake).
	p.writeHandshake(frames...)

	// Read loop — exits when the connection is closed (by peer, by context
	// cancellation, or by Shutdown).
	//
	// An initial read deadline guards against slow-loris: a peer that completes
	// the WebSocket handshake but never sends a message would otherwise hold
	// the read goroutine, writeCh buffer, and any connection-tracking memory
	// indefinitely. After the first successful ReadMessage we clear the
	// deadline; downstream slow-peer protection is handled by the writeCh
	// disconnect-on-overflow path (see #19) and gorilla/websocket's pong
	// handling. See #47.
	if err := p.setReadDeadline(time.Now().Add(s.handshakeTimeout())); err != nil {
		return
	}
	firstMessage := true
	for {
		_, msg, err := ws.NextReader()
		if err != nil {
			answered = p.readFailed(err)
			break
		}
		if p.inputClosed.Load() {
			// Continue, not break, so the deferred teardown neither drops the
			// queued close frame nor races the one being sent. Discarded in small
			// pieces, so the wait never holds a whole frame.
			if _, err := io.Copy(io.Discard, msg); err != nil {
				answered = p.readFailed(err)
				break
			}
			continue
		}
		data, err := io.ReadAll(msg)
		if err != nil {
			answered = p.readFailed(err)
			break
		}
		if p.inputClosed.Load() {
			continue // closed while the frame was read
		}
		if firstMessage {
			// Clear the handshake deadline; subsequent reads can take as long
			// as the WebSocket protocol's own pong-timeout machinery allows.
			if err := p.setReadDeadline(time.Time{}); err != nil {
				return
			}
			firstMessage = false
		}
		// Per-peer inbound rate limit (#51). On exceed, disconnect rather than
		// drop the message: silently discarding a CRDT update would leave this
		// peer permanently diverged.
		if p.limiter != nil && !p.limiter.Allow() {
			p.server.log().Warn("disconnecting peer: inbound message rate limit exceeded",
				"room", p.roomName)
			break
		}
		p.handleMessage(data)
	}
}

// encodeSyncStep2Msg builds a sync step-2 wire message from a raw update blob.
func encodeSyncStep2Msg(update []byte) []byte {
	enc := encoding.NewEncoder()
	enc.WriteVarUint(ygsync.MsgSyncStep2)
	enc.WriteVarBytes(update)
	return enc.Bytes()
}
