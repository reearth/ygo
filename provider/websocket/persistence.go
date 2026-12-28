package websocket

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"sync"
	"time"

	"github.com/reearth/ygo/crdt"
)

// persistItem is one commit handed to a room's persistence worker: its
// sequence number (crdt.CommittedUpdate.Seq), set only under StoredAck, and its
// update.
type persistItem struct {
	seq    uint64
	update []byte
}

// ErrStorePermanent, wrapped by an error a PersistenceAdapter's StoreUpdate,
// StoreUpdateContext or Compact (or a ResidentAdapter's StoreResident or
// CompactResident) returns, says that storing the room will never succeed, for
// instance because the document it belongs to no longer exists.
// The server then drops the room's unstored batch, sends no SyncStatus 1 for
// anything in it (StoredAck), stores nothing more of that room instance, and
// closes it: every peer with the *PeerClose the error also wraps, if any and
// sendable, else with 4205 "Reset Connection". Any other store error is taken
// as transient: the batch is kept and stored again (RetainedRetryFirst). An
// answer 1 sent before a permanent error from Compact is not taken back.
//
// A panic in a room's persistence worker outside the merge ends that room
// instance in the same way, with no adapter error (see startPersistenceWorker).
var ErrStorePermanent = errors.New("ygo/websocket: store failed permanently")

// flushOutcome is what one flush did with its batch.
type flushOutcome int

const (
	flushStored  flushOutcome = iota // every update of the batch is stored
	flushFailed                      // keep the batch and store it again
	flushDropped                     // permanent failure: the batch is gone, unacknowledged
)

// Defaults of Server.RetainedRetryFirst and Server.RetainedRetryMax.
const (
	defaultRetainedRetryFirst = 500 * time.Millisecond
	defaultRetainedRetryMax   = 30 * time.Second
)

// retainedRetry reports whether a retained batch is stored again on its own
// timer, and with which backoff. Without StoredAck or RetainedRetryFirst, a
// retained batch is re-flushed by the room's next update, a last-peer flush or
// the worker's exit, as before the timer existed.
func (s *Server) retainedRetry() (enabled bool, first, maxWait time.Duration) {
	first, maxWait = s.RetainedRetryFirst, s.RetainedRetryMax
	if first <= 0 {
		if !s.storedAck() {
			return false, 0, 0
		}
		first = defaultRetainedRetryFirst
	}
	if maxWait <= 0 {
		maxWait = defaultRetainedRetryMax
	}
	return true, first, max(first, maxWait)
}

// shutdownContext is Shutdown's ctx once Shutdown has begun, else Background.
func (s *Server) shutdownContext() context.Context {
	if p := s.shutdownCtx.Load(); p != nil {
		return *p
	}
	return context.Background()
}

// persistStranded is the durable destination for updates a room's persistence
// worker can no longer take (#229). It is called from the persistence observer
// registered in loadRoom, on the two paths where the worker has begun retiring:
// an update that could not be enqueued at all (passed as extra), and updates
// that were enqueued but may have missed the worker's final drain.
//
// It first waits for the worker to be completely gone (persistDone). That wait
// is what lets it call the adapter without a lock the worker also holds: the
// adapter contract promises calls for one room are serialised, and after
// persistDone the worker is issuing none. The wait cannot deadlock — the worker
// never waits on a producer, and Shutdown/eviction wait on persistDone too, not
// on this function.
//
// A stranded write never releases a SyncStatus under StoredAck: the room is
// retiring, and its peers resend what was not answered.
//
// Anything still stranded in persistCh is stored FIRST, then extra, so a single
// stranded call writes in commit order. That is best-effort ordering WITHIN one
// call only: two committing goroutines can be in the observer at once (see
// room.persistFallbackMu), so across concurrent stranded calls the adapter may
// see the room's updates out of commit order. Harmless for a CRDT log — updates
// merge order-independently — but do not read it as a stronger promise than it
// is. Errors are logged, not returned: the observer has no caller to report to.
// An error wrapping ErrStorePermanent also fails the instance as the worker's
// does (failPermanently), so later commits to its document are dropped without
// a call to the adapter.
// Auto-versioning and compaction are deliberately NOT re-run here — the worker
// already performed its final maybeVersion/maybeCompact, and a stranded update
// is by definition a late straggler, not a new steady state.
//
// Callers pay for this synchronously, on the committing goroutine. That is the
// intended trade: it happens only during and after room retirement, and the
// alternative — the pre-#229 behaviour — was silent data loss. It does stretch the "no blocking
// I/O on the commit path" convention further than the rest of the package
// does. It writes for a room name the server may already consider gone, and
// can do so indefinitely if a caller retains the *crdt.Doc. See
// CompactableAdapter's godoc for what that means for adapters.
func (s *Server) persistStranded(r *room, name string, extra *persistItem) {
	<-r.persistDone

	r.persistFallbackMu.Lock()
	defer r.persistFallbackMu.Unlock()

	store := func(update []byte) {
		if r.permanent.Load() {
			return
		}
		defer func() {
			if rv := recover(); rv != nil {
				log.Printf("ygo/websocket: StoreUpdate panic for retired room %q: %v", name, rv)
			}
		}()
		// context.Background, never the worker's ctx: that ctx is cancelled by
		// the very signal (shutdown / stop) that retired the worker, so using it
		// would make every ctx-aware adapter discard exactly the writes this
		// function exists to save.
		if err := s.storeUpdate(context.Background(), name, r.doc, update); err != nil {
			log.Printf("ygo/websocket: StoreUpdate for retired room %q: %v", name, err)
			if errors.Is(err, ErrStorePermanent) {
				s.failPermanently(r, name, err)
			}
		}
	}

	for {
		select {
		case item := <-r.persistCh:
			store(item.update)
		default:
			if extra != nil {
				store(extra.update)
			}
			return
		}
	}
}

// startPersistenceWorker spawns the goroutine that drains r.persistCh and
// forwards each update to the PersistenceAdapter. It must be called with
// r.persistCh, r.persistStop, r.persistRetire, and r.persistDone already
// initialised.
//
// The worker exits when either r.persistStop or s.shutdownCh is closed,
// draining any buffered updates before returning so that no committed
// transaction is silently lost.
//
// That guarantee needs a handshake with the producer, not just a final drain
// (#229). A drain is one-shot: producers — peer read loops above all — keep
// committing throughout Shutdown, and Shutdown closes shutdownCh long before it
// closes the peer connections. So the FIRST act of every exit path is to close
// r.persistRetire, publishing "I am leaving" before the final drain rather than
// after it. loadRoom's persistence observer reads that latch and either relies
// on the final drain (its send completed while the latch was open, so the drain
// necessarily follows it) or performs the write itself via persistStranded.
// Without the latch, everything committed after the drain landed in an unread
// 256-slot buffer and vanished.
//
// When coalescing is enabled (see resolveCoalesceConfig / Server.PersistCoalesceWindow),
// bursts of updates are debounced into a single merged write: each new update
// restarts the window timer, and a per-batch maxWait timer bounds staleness.
// When disabled (window < 0), each update is stored individually.
//
// If s.persistence implements PersistenceAdapterContext, store calls are made
// via StoreUpdateContext with a ctx that is cancelled when shutdown or stop
// fires — that cancellation exists so a blocking adapter cannot wedge Shutdown
// indefinitely. Every FINAL flush is the exception, on both paths: it uses
// context.Background() so the last write is not aborted by the very signal that
// triggers it (#229 — the strict path used to pass the cancellable ctx here,
// which made ctx-aware adapters discard the whole tail). Otherwise falls back
// to StoreUpdate (existing behaviour).
//
// If s.persistence implements ResidentAdapter, every store and compaction goes
// to it instead, naming r.doc, under the same ctx rules.
//
// When s.persistence also implements CompactableAdapter, Compact is invoked
// on room unload (including server shutdown) and, when s.CompactEvery > 0,
// after every N persistence flushes on the coalescing path.
//
// When s.persistence also implements VersionableAdapter and s.AutoVersionEvery
// > 0, SaveVersion is invoked at most once per AutoVersionEvery per room, and
// only when the room changed since its last version, plus once on room unload if
// it changed after that. The hook lives in store() rather than in either select
// loop, so both the coalescing and the strict per-update paths get it.
//
// A coalesced batch whose store fails is retained and re-flushed. With
// StoredAck or RetainedRetryFirst set (Server.retainedRetry), it is stored again
// on its own backoff timer, new updates join it without arming the coalescing
// timers meanwhile, the strict path likewise keeps a failed update and those
// behind it in order, and Shutdown's final flush retries until Shutdown's ctx
// ends. Without them, as before, a retained batch is re-flushed by the next
// update, an on-demand flush or the exit, and the strict path keeps only a
// store that ctx cancellation aborted. OnRetainedBatch follows the retained
// state. An error wrapping ErrStorePermanent drops the batch and closes the room
// (failPermanently).
//
// A merge that panics is a failed merge: the batch is stored update by update,
// and the first such panic of a residency is logged with its stack. The rows
// it stores are the updates themselves, so an adapter that merges them with
// the same function on the next load may fail that load (a load that panics
// is a load error) until the merge is fixed. Any other panic in the worker ends
// that room instance as ErrStorePermanent does, with 4205 "Reset Connection"
// for its peers, and answers an on-demand flush it was serving; the process
// and the other rooms go on. It is logged with its stack. A panic in that
// ending is logged too, and leaves the instance failed.
//
// Under StoredAck the worker also keeps the room's stored prefix: the highest
// commit number at or below which every commit is stored (room.storedSeq), and
// after each stored flush sends the SyncStatus answers it now covers
// (releaseAcks) before any compaction that flush triggers.
func (s *Server) startPersistenceWorker(r *room, name string) {
	clock := s.clock
	if clock == nil {
		clock = realClock{}
	}
	mergeFn := s.mergeFn
	if mergeFn == nil {
		mergeFn = crdt.MergeUpdatesV1
	}
	enabled, window, maxWait := resolveCoalesceConfig(s.PersistCoalesceWindow, s.PersistCoalesceMaxWait)

	// Auto-versioning setup, resolved BEFORE the goroutine starts. versioner is
	// left nil when the feature is off or unsupported, which makes maybeVersion a
	// cheap no-op on the hot path.
	versioner, _ := s.persistence.(VersionableAdapter)
	autoVersionEvery := s.AutoVersionEvery
	if autoVersionEvery <= 0 {
		versioner = nil
	}
	// lastVersion is stamped here, not inside the goroutine, so the interval is
	// measured from when the worker was CREATED rather than from whenever its
	// goroutine happened to be scheduled.
	lastVersion := clock.now()

	retryOn, retryFirst, retryMax := s.retainedRetry()
	storedAck := s.storedAck()

	go func() {
		defer close(r.persistDone)

		// retire publishes "this worker is leaving" to the persistence observer
		// (#229). Ordering is load-bearing in two directions:
		//
		//   - it must run BEFORE the final drain, so a send that completed while
		//     the latch was open is guaranteed to be picked up by that drain;
		//   - it must run BEFORE close(r.persistDone), so a producer that sees
		//     the latch and blocks on persistDone is released only once the
		//     worker really is finished with the adapter.
		//
		// The defer is the backstop for an exit no explicit call covers (a panic
		// escaping the loop): deferred calls run LIFO, so this fires before the
		// close(r.persistDone) registered above it. sync.Once keeps the explicit
		// exit-path calls and this backstop from double-closing.
		var retireOnce sync.Once
		retire := func() { retireOnce.Do(func() { close(r.persistRetire) }) }
		defer retire()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Cancel the adapter ctx when shutdown or stop fires.
		go func() {
			select {
			case <-s.shutdownCh:
			case <-r.persistStop:
			}
			cancel()
		}()

		compact := s.compactor()
		compactEvery := s.CompactEvery
		flushCount := 0

		// dirtySinceVersion, like lastVersion above, is mutated only from
		// store()/maybeVersion on THIS goroutine, so it needs no synchronisation.
		dirtySinceVersion := false

		// The stored prefix, kept under StoredAck: every commit numbered at or
		// below prefix is stored, and stored holds the stored numbers above it.
		// Observers can hand commits over out of order, so a number not yet
		// received holds the prefix back, as its update is not stored either.
		prefix := r.persistBase
		stored := map[uint64]struct{}{}
		markStored := func(items []persistItem) {
			if !storedAck {
				return
			}
			for _, it := range items {
				if it.seq > prefix {
					stored[it.seq] = struct{}{}
				}
			}
			for {
				if _, ok := stored[prefix+1]; !ok {
					break
				}
				delete(stored, prefix+1)
				prefix++
			}
			r.storedSeq.Store(prefix)
			s.releaseAcks(r)
		}

		// retained mirrors what OnRetainedBatch was last told for this residency.
		retained := false
		setRetained := func(on bool) {
			if retained == on {
				return
			}
			retained = on
			if hook := s.OnRetainedBatch; hook != nil {
				s.safeHook("OnRetainedBatch", func() { hook(name, r.doc, on) })
			}
		}

		// pendingAck is the on-demand flush being served, answered by the
		// backstop below if the worker panics before it answers.
		var pendingAck chan bool
		// A panic anywhere else in this worker ends this room instance as a
		// permanent store failure does (failPermanently): its unstored batch is
		// dropped unanswered, nothing more of it is stored, and its peers are
		// closed, so their clients resend what was not answered. The process
		// and every other room go on. It runs before retire(), so a commit that
		// meets the retired worker finds the instance failed and is dropped.
		// The instance is marked failed and a waiting flush answered first; the
		// report and OnRetainedBatch run after, under a recover of their own, so
		// a second panic there is logged and the instance stays failed. A
		// standard logger whose writer panics still ends the process.
		defer func() {
			rv := recover()
			if rv == nil {
				return
			}
			stack := debug.Stack()
			s.failPermanently(r, name, fmt.Errorf("persistence worker panicked: %v: %w", rv, ErrStorePermanent))
			if pendingAck != nil {
				pendingAck <- true // a dropped batch reports success, as flushDropped does
			}
			recoverLogged("PersistenceWorkerCleanup", name, func() {
				log.Printf("ygo/websocket: PersistenceWorker panic for room %q: %v\n%s", name, rv, stack)
				setRetained(false)
			})
		}()

		// maybeVersion asks the adapter for a labelled version, but only when the
		// room actually changed since the last one (dirtySinceVersion) and either
		// the interval has elapsed or force is set (room unload). That pairing is
		// the anti-churn guarantee: a quiet room is never versioned, and an active
		// room yields at most one version per AutoVersionEvery.
		//
		// Contained by recover; errors and panics are logged and never fatal.
		// On failure lastVersion is still advanced so a permanently failing adapter
		// is retried once per interval rather than on every flush, while
		// dirtySinceVersion stays set so the change is not forgotten.
		maybeVersion := func(force bool) {
			if versioner == nil || !dirtySinceVersion {
				return
			}
			if !force && clock.now().Sub(lastVersion) < autoVersionEvery {
				return
			}
			defer func() {
				if rv := recover(); rv != nil {
					lastVersion = clock.now()
					log.Printf("ygo/websocket: SaveVersion panic for room %q: %v", name, rv)
				}
			}()
			_, err := versioner.SaveVersion(context.Background(), name, AutoVersionLabel)
			lastVersion = clock.now()
			if err != nil {
				log.Printf("ygo/websocket: SaveVersion for room %q: %v", name, err)
				return
			}
			dirtySinceVersion = false
		}

		// maybeCompact calls the adapter's Compact (if any) with a background
		// ctx, contained by recover; errors/panics are logged, never fatal. An
		// error wrapping ErrStorePermanent closes the room as a store's does.
		maybeCompact := func() {
			if compact == nil || r.permanent.Load() {
				return
			}
			defer func() {
				if rv := recover(); rv != nil {
					log.Printf("ygo/websocket: Compact panic for room %q: %v", name, rv)
				}
			}()
			if err := compact(context.Background(), name, r.doc); err != nil {
				log.Printf("ygo/websocket: Compact for room %q: %v", name, err)
				if errors.Is(err, ErrStorePermanent) {
					s.failPermanently(r, name, err)
				}
			}
		}

		// onFlushed records a non-empty flush and triggers count-based compaction.
		onFlushed := func(wrote bool) {
			if !wrote || compactEvery <= 0 || compact == nil {
				return
			}
			flushCount++
			if flushCount >= compactEvery {
				flushCount = 0
				maybeCompact()
			}
		}

		// store issues one backing-store write for a single update using the
		// given ctx and returns its error. Panics are contained and reported as
		// a non-nil error; errors are logged (no retry here).
		store := func(ctx context.Context, update []byte) (err error) {
			defer func() {
				if rv := recover(); rv != nil {
					log.Printf("ygo/websocket: StoreUpdate panic for room %q: %v", name, rv)
					err = fmt.Errorf("StoreUpdate panic for room %q: %v", name, rv)
				}
			}()
			if err = s.storeUpdate(ctx, name, r.doc, update); err != nil {
				log.Printf("ygo/websocket: StoreUpdate for room %q: %v", name, err)
				return err
			}
			// A durable write is the one signal that the room changed, and it is
			// common to BOTH the coalescing and the strict per-update paths, so
			// auto-versioning hooks in here rather than in either select loop.
			dirtySinceVersion = true
			maybeVersion(false)
			return nil
		}

		// mergePanicked is set once a merge of this residency panicked: the
		// panic's stack is logged the first time only, as a merge that panics
		// on a batch usually panics on every later batch that holds it.
		mergePanicked := false

		// flush merges batch into one update and stores it. On merge failure or
		// panic it stores each update individually so a bad merge never drops
		// data. Only flushStored makes the batch safe to discard; flushFailed (e.g. ctx
		// cancelled at shutdown, or a transient store error) means the caller
		// must RETAIN the batch so it can be re-flushed — otherwise a batch could
		// be lost if a timer flush races with shutdown cancelling the worker ctx.
		// flushDropped means a store failed permanently: the room is being
		// closed, and nothing of it is stored any more.
		flush := func(ctx context.Context, batch []persistItem) flushOutcome {
			if r.permanent.Load() {
				return flushDropped
			}
			updates := make([][]byte, 0, len(batch))
			for _, it := range batch {
				updates = append(updates, it.update)
			}
			var err error
			switch len(updates) {
			case 0:
				return flushStored
			case 1:
				err = store(ctx, updates[0])
			default:
				merged, mergeErr := mergeUpdates(mergeFn, name, updates, &mergePanicked)
				if mergeErr != nil {
					log.Printf("ygo/websocket: merge of %d updates for room %q failed (%v); storing individually", len(updates), name, mergeErr)
					for _, u := range updates {
						if e := store(ctx, u); e != nil {
							err = e
							if errors.Is(e, ErrStorePermanent) {
								break
							}
						}
					}
				} else {
					err = store(ctx, merged)
				}
			}
			switch {
			case err == nil:
				return flushStored
			case errors.Is(err, ErrStorePermanent):
				s.failPermanently(r, name, err)
				return flushDropped
			default:
				return flushFailed
			}
		}

		// finalFlush flushes batch as the worker exits, under a background ctx so
		// the last write survives the signal that triggered the exit. On
		// Shutdown with the retained-batch retry on, a transient failure is
		// retried with the same backoff until Shutdown's ctx ends.
		finalFlush := func(batch []persistItem, shutdown bool) flushOutcome {
			wait := retryFirst
			for {
				out := flush(context.Background(), batch)
				if out != flushFailed || !shutdown || !retryOn {
					return out
				}
				sctx := s.shutdownContext()
				t := clock.newTimer(wait)
				select {
				case <-t.ch():
				case <-sctx.Done():
					t.stop()
					log.Printf("ygo/websocket: final store for room %q failed until Shutdown's context ended", name)
					return out
				}
				wait = min(2*wait, retryMax)
			}
		}

		// A retained batch's retry timer and its current wait, shared by both
		// paths. armRetry backs off from the previous wait; stopRetry resets it.
		var retryT wsTimer
		var retryWait time.Duration
		armRetry := func() {
			if retryT != nil {
				retryT.stop()
				retryT = nil
			}
			if !retryOn {
				return
			}
			if retryWait == 0 {
				retryWait = retryFirst
			} else {
				retryWait = min(2*retryWait, retryMax)
			}
			retryT = clock.newTimer(retryWait)
		}
		stopRetry := func() {
			if retryT != nil {
				retryT.stop()
				retryT = nil
			}
			retryWait = 0
		}
		retryCh := func() <-chan time.Time {
			if retryT == nil {
				return nil
			}
			return retryT.ch()
		}
		// recovered runs once a retained batch has been stored: a room whose
		// last-peer flush failed stayed resident and not idle, so it is made
		// idle (or handed to the eager reap) now.
		recovered := func(wasRetained bool) {
			if wasRetained {
				s.idleAfterRecovery(r, name)
			}
		}

		// Strict per-update path (coalescing disabled): one store per update,
		// in commit order. retainedQ holds, in order, updates that were not
		// stored: one whose store was ABORTED by ctx cancellation (a shutdown or
		// stop signal, not a verdict on the data) or failed transiently, and
		// every update received behind it while a retry is pending. Mutated only
		// from this goroutine.
		if !enabled {
			var retainedQ []persistItem

			// storeQueued stores retainedQ from its head until a store fails,
			// marking each stored update, and reports whether the queue emptied.
			storeQueued := func(c context.Context) bool {
				for len(retainedQ) > 0 {
					it := retainedQ[0]
					switch flush(c, retainedQ[:1]) {
					case flushFailed:
						return false
					case flushDropped:
						retainedQ = nil
						return true
					}
					retainedQ[0] = persistItem{} // the array outlives it
					retainedQ = retainedQ[1:]
					markStored([]persistItem{it})
				}
				return true
			}
			// settleQueue acts on storeQueued's result.
			settleQueue := func(emptied bool) {
				if emptied {
					wasRetained := retained
					stopRetry()
					setRetained(false)
					recovered(wasRetained)
					return
				}
				armRetry()
				setRetained(true)
			}
			// storeOne is the path without the retry timer: an update whose store
			// was aborted by ctx cancellation is retained for the exit, and any
			// other failure is logged and not stored again.
			storeOne := func(c context.Context, it persistItem) bool {
				switch flush(c, []persistItem{it}) {
				case flushStored:
					markStored([]persistItem{it})
					return true
				case flushDropped:
					return true
				}
				if c.Err() != nil {
					retainedQ = append(retainedQ, it)
				}
				return false
			}
			take := func(c context.Context, it persistItem) {
				if !retryOn {
					storeOne(c, it)
					return
				}
				retainedQ = append(retainedQ, it)
				if retryT != nil {
					return // the retry timer drives the queue
				}
				settleQueue(storeQueued(c))
			}
			// drain stores everything currently buffered and reports whether
			// every store succeeded, so an on-demand flush can act as a
			// durability barrier.
			drain := func(c context.Context) bool {
				ok := true
			buffered:
				for {
					select {
					case it := <-r.persistCh:
						if !retryOn {
							ok = storeOne(c, it) && ok
							continue
						}
						retainedQ = append(retainedQ, it)
					default:
						break buffered
					}
				}
				if !retryOn {
					return ok
				}
				emptied := storeQueued(c)
				settleQueue(emptied)
				return emptied
			}
			// exit runs the shared retire-then-drain sequence for both exit
			// triggers. retire() FIRST (see the retire comment above), then the
			// retained updates and the final drain under a BACKGROUND ctx so a
			// ctx-aware adapter is not handed the context that shutdown itself
			// just cancelled (#229 — this path used to pass the cancellable one).
			exit := func(shutdown bool) {
				retire()
			buffered:
				for {
					select {
					case it := <-r.persistCh:
						retainedQ = append(retainedQ, it)
					default:
						break buffered
					}
				}
				stopRetry()
				for len(retainedQ) > 0 {
					it := retainedQ[0]
					out := finalFlush(retainedQ[:1], shutdown)
					retainedQ = retainedQ[1:]
					if out == flushStored {
						markStored([]persistItem{it})
					}
				}
				setRetained(false)
				maybeVersion(true)
				maybeCompact()
			}
			for {
				select {
				case it := <-r.persistCh:
					take(ctx, it)
				case <-retryCh():
					retryT = nil
					settleQueue(storeQueued(ctx))
				case ack := <-r.flushReq:
					pendingAck = ack
					ok := drain(ctx)
					pendingAck = nil
					ack <- ok
				case <-r.persistStop:
					exit(false)
					return
				case <-s.shutdownCh:
					exit(true)
					return
				}
			}
		}

		// Coalescing path.
		var batch []persistItem
		var windowT, maxT wsTimer

		clearTimers := func() {
			if windowT != nil {
				windowT.stop()
				windowT = nil
			}
			if maxT != nil {
				maxT.stop()
				maxT = nil
			}
		}
		// drainBuffered pulls everything currently queued into batch without
		// blocking. Used on stop/shutdown before the final flush.
		drainBuffered := func() {
			for {
				select {
				case it := <-r.persistCh:
					batch = append(batch, it)
				default:
					return
				}
			}
		}
		// settle acts on a flush's outcome. Timers are cleared regardless. A
		// stored batch releases its answers, resets the retry and may trigger a
		// compaction; a failed one is retained and, with the retry on, stored
		// again on its own timer, else re-flushed by the next update or at exit.
		settle := func(out flushOutcome) {
			clearTimers()
			switch out {
			case flushStored:
				wrote := len(batch) > 0
				markStored(batch)
				batch = nil
				wasRetained := retained
				stopRetry()
				setRetained(false)
				recovered(wasRetained)
				onFlushed(wrote)
			case flushDropped:
				batch = nil
				stopRetry()
				setRetained(false)
			case flushFailed:
				armRetry()
				setRetained(true)
			}
		}
		// exit runs the shared retire-then-drain-then-flush sequence for both
		// exit triggers. retire() must come FIRST so the persistence observer
		// can never hand an update to a channel this worker has already swept
		// for the last time (#229). Whatever the final flush does, the batch
		// leaves with the room, so the room no longer counts as retained.
		exit := func(shutdown bool) {
			retire()
			drainBuffered()
			clearTimers()
			stopRetry()
			if finalFlush(batch, shutdown) == flushStored {
				markStored(batch) // peers still connected get their answers
			}
			batch = nil
			setRetained(false)
			maybeVersion(true)
			maybeCompact()
		}

		for {
			var windowC, maxC <-chan time.Time
			if windowT != nil {
				windowC = windowT.ch()
			}
			if maxT != nil {
				maxC = maxT.ch()
			}
			select {
			case it := <-r.persistCh:
				batch = append(batch, it)
				if retryT != nil {
					break // the retry timer drives the flush
				}
				if windowT == nil {
					// First update of a new batch: arm both timers.
					windowT = clock.newTimer(window)
					maxT = clock.newTimer(maxWait)
				} else {
					// Debounce: restart the window timer; leave maxWait (it is
					// measured from the batch's first update). Create-new avoids
					// any Reset/drain hazard.
					windowT.stop()
					windowT = clock.newTimer(window)
				}
			case <-windowC:
				settle(flush(ctx, batch))
			case <-maxC:
				settle(flush(ctx, batch))
			case <-retryCh():
				retryT = nil
				settle(flush(ctx, batch))
			case ack := <-r.flushReq:
				// The just-arrived edit may still be in persistCh, not yet in
				// batch — drain first so an on-demand flush never misses it.
				pendingAck = ack
				drainBuffered()
				out := flush(context.Background(), batch)
				settle(out)
				pendingAck = nil
				// Report success so teardown can gate eviction on real durability.
				// On failure the batch is retained (not niled) for a later retry;
				// a dropped batch reports success, as nothing is left to keep.
				// ack is buffered (cap 1) by every caller, so this never blocks.
				ack <- out != flushFailed
			case <-r.persistStop:
				exit(false)
				return
			case <-s.shutdownCh:
				exit(true)
				return
			}
		}
	}()
}

// mergeUpdates is mergeFn(updates...), with a panic returned as an error, so
// that a merge that panics falls back, as a failed one does, to storing each
// update by itself. The first panic of a residency (*panicked false) is logged
// with its stack; every one is reported by the fallback's own line.
func mergeUpdates(mergeFn func(...[]byte) ([]byte, error), name string, updates [][]byte, panicked *bool) (merged []byte, err error) {
	defer func() {
		if rv := recover(); rv != nil {
			if !*panicked {
				*panicked = true
				log.Printf("ygo/websocket: MergeUpdates panic for room %q: %v\n%s", name, rv, debug.Stack())
			}
			merged, err = nil, fmt.Errorf("merge panicked: %v", rv)
		}
	}()
	return mergeFn(updates...)
}

// recoverLogged runs fn, logging a panic in it as op's for room name instead
// of letting it end the process.
func recoverLogged(op, name string, fn func()) {
	defer func() {
		if rv := recover(); rv != nil {
			log.Printf("ygo/websocket: %s panic for room %q: %v\n%s", op, name, rv, debug.Stack())
		}
	}()
	fn()
}

// idleAfterRecovery makes a room without peers idle once its retained batch is
// stored, since a failed last-peer flush left it resident and unstamped. The eager
// reap needs this persistence goroutine free, so it runs on its own.
func (s *Server) idleAfterRecovery(r *room, name string) {
	if s.RoomIdleTimeout > 0 {
		r.mu.Lock()
		if len(r.peers) == 0 && r.idleSince.IsZero() {
			r.idleSince = time.Now()
		}
		r.mu.Unlock()
		return
	}
	s.deferEagerReap(name, r)
}

// Waits between attempts to close a permanently failed room that a caller is
// still inside (dropRoomPermanent).
const (
	permanentCloseRetryFirst = 50 * time.Millisecond
	permanentCloseRetryMax   = time.Second
)

// failPermanently stops every further store and answer of r, records the close its
// peers get, and closes it on another goroutine, since the close waits for the
// worker calling this. Only the first call acts; calls are serialised by the
// worker or persistFallbackMu.
func (s *Server) failPermanently(r *room, name string, err error) {
	if r.permanent.Load() {
		return
	}
	r.permanentClose = PeerClose{Code: wsCodeResetConnection, Reason: wsReasonResetConnection}
	var pc *PeerClose
	if errors.As(err, &pc) && pc != nil {
		if code, reason, ok := sendableClose(pc.Code, pc.Reason); ok {
			r.permanentClose = PeerClose{Code: code, Reason: reason}
		}
	}
	r.permanent.Store(true)
	go s.dropRoomPermanent(r, name)
}

// dropRoomPermanent closes r's peers with r.permanentClose, then r itself, by
// identity so a later instance of the name survives. A caller inside the room
// refuses the close, so it is retried until r is gone or the server shuts down.
func (s *Server) dropRoomPermanent(r *room, name string) {
	// It runs on its own goroutine: a panic in the close is logged, and the
	// instance stays failed (r.permanent), so a peer that joins it is still
	// closed (closeIfPermanent) and nothing more of it is stored.
	defer func() {
		if rv := recover(); rv != nil {
			log.Printf("ygo/websocket: ClosePermanent panic for room %q: %v\n%s", name, rv, debug.Stack())
		}
	}()
	r.mu.Lock()
	peers := make([]*peer, 0, len(r.peers))
	for p := range r.peers {
		peers = append(peers, p)
	}
	r.mu.Unlock()
	for _, p := range peers {
		p.closeWith(r.permanentClose.Code, r.permanentClose.Reason)
	}
	wait := permanentCloseRetryFirst
	for {
		err := s.closeRoom(context.Background(), name, true, nil, r)
		switch {
		case err == nil, errors.Is(err, ErrRoomNotFound), errors.Is(err, ErrServerShutdown):
			return
		case !errors.Is(err, ErrRoomInUse) && !errors.Is(err, ErrRoomHasPeers):
			log.Printf("ygo/websocket: closing room %q after a permanent store failure: %v", name, err)
			return
		}
		select {
		case <-time.After(wait):
		case <-s.shutdownCh:
			return
		}
		wait = min(2*wait, permanentCloseRetryMax)
	}
}

// closeIfPermanent closes p, and reports so, when its room failed permanently
// before p joined; dropRoomPermanent closes peers that joined earlier.
func (p *peer) closeIfPermanent() bool {
	r := p.room
	if !r.permanent.Load() {
		return false
	}
	p.closeWith(r.permanentClose.Code, r.permanentClose.Reason)
	return true
}
