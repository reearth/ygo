// Package crdt implements the Yjs CRDT algorithm in pure Go.
//
// The central concept is the Item: a node in a per-type doubly-linked list
// that carries content and origin pointers enabling conflict-free merging (YATA).
//
// Start with Doc, which is the root of a collaborative document. Inside a
// transaction, resolve root types through the Transaction (the Doc-level
// accessors take the document lock Transact already holds and would
// deadlock; see issue #138):
//
//	doc := crdt.New()
//	doc.Transact(func(txn *crdt.Transaction) {
//	    txn.GetText("content").Insert(txn, 0, "Hello", nil)
//	})
//	update := doc.EncodeStateAsUpdate()
//
// Reference algorithm: https://github.com/yjs/yjs/blob/main/INTERNALS.md
//
// # Quick start
//
//	doc := crdt.New()
//	text := doc.GetText("body")
//	doc.Transact(func(txn *crdt.Transaction) {
//	    text.Insert(txn, 0, "hello", nil)
//	})
//	update := crdt.EncodeStateAsUpdateV1(doc, nil)
//
// See the Example* functions for canonical usage patterns.
//
// # Stability
//
// ygo follows semantic versioning. The v1.x public API is considered
// stable: new functionality lands as minor releases; bug fixes as patch
// releases; breaking changes are deferred to v2.
//
// # Origin Tags
//
// The Origin field on Transaction, ChangeEvent (awareness), and
// UndoManager.trackedOrigins uses type any for user-defined tags.
// Callers must type-assert on read. Origin is used for filtering
// in observers and undo-manager scope.
package crdt

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// ErrSubdocAlreadyIntegrated is raised when a Doc already embedded as a
// subdocument is embedded again. Create a second Doc with the same guid instead.
var ErrSubdocAlreadyIntegrated = errors.New("ygo/crdt: subdocument already integrated; create a second instance with the same guid")

// ErrRootTypeMismatch is raised when a named root is accessed as a different
// shared type than the one already stored in the document.
var ErrRootTypeMismatch = errors.New("crdt: root type mismatch")

// DocOption configures a Doc at creation time.
type DocOption func(*Doc)

// WithClientID sets a fixed ClientID instead of generating a random one.
// Useful in tests and server-side scenarios where the ID must be deterministic.
// id must be at most 2^55-1, the largest client a V2 update can carry; a larger
// one panics here, since the document could not encode its own writes in V2
// and every decoder refuses them. Yjs client IDs fit in 53 bits.
func WithClientID(id ClientID) DocOption {
	if id > maxClient {
		panic(fmt.Sprintf("crdt: WithClientID(%d): a client ID must be at most 2^55-1", id))
	}
	return func(d *Doc) { d.clientID = id }
}

// WithGC controls whether deleted item content is freed at the end of each
// transaction. Default is true. Set to false to preserve history for snapshots.
func WithGC(gc bool) DocOption {
	return func(d *Doc) { d.gc = gc }
}

// WithFormatCleanup controls the local transaction Yjs runs after a remote one
// to delete the format markers it left redundant; the default is true, as in
// Yjs. Turn it off for a copy whose own updates reach no peer, such as a mirror
// that renders its texts, since its cleanup can delete a marker the editors
// keep. A root text the copy never reads runs no cleanup; a nested text does.
func WithFormatCleanup(enabled bool) DocOption {
	return func(d *Doc) { d.noFormatCleanup = !enabled }
}

// SetFormatCleanup is WithFormatCleanup after construction, such as for a
// subdocument from OnSubdocs; it must not be called inside a transaction.
func (d *Doc) SetFormatCleanup(enabled bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.noFormatCleanup = !enabled
}

// WithGUID sets the document's subdocument identifier. When a Doc is embedded
// inside another Doc via ContentDoc, the GUID identifies it across peers.
func WithGUID(guid string) DocOption {
	return func(d *Doc) {
		checkUTF8("WithGUID", "guid", guid)
		d.guid = guid
	}
}

// WithAutoLoad marks a subdocument to be auto-loaded by remote peers. Default false.
func WithAutoLoad(v bool) DocOption { return func(d *Doc) { d.autoLoad = v } }

// WithShouldLoad controls whether a provider should sync this doc now. Default
// true; a decoded subdocument starts with its autoLoad value, as in Yjs.
func WithShouldLoad(v bool) DocOption { return func(d *Doc) { d.shouldLoad = v } }

// WithCollectionID sets an optional subdocument collection identifier.
func WithCollectionID(id string) DocOption {
	return func(d *Doc) {
		checkUTF8("WithCollectionID", "id", id)
		d.collectionID = id
	}
}

// defaultMaxPendingItems is the default cap on parked items and, separately,
// parked delete ranges (see WithMaxPendingItems).
const defaultMaxPendingItems = 100_000

// WithMaxPendingItems caps parked items and, separately, parked delete ranges
// (default 100,000 when n <= 0), refusing with ErrInvalidUpdate, before any
// change, an update that would park past either, so a peer cannot grow them
// without bound. A struct sent again parks without the clocks the queue already
// holds at its start and end, and one the queue holds whole does not count.
func WithMaxPendingItems(n int) DocOption {
	return func(d *Doc) { d.maxPendingItems = n }
}

// SetMaxPendingItems sets the WithMaxPendingItems cap after construction, so
// stored state that exceeds it can load uncapped first.
func (d *Doc) SetMaxPendingItems(n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.maxPendingItems = n
}

// updateSub pairs a unique subscription ID with its callback so that
// unsubscribe closures can find and remove the right entry even when
// callbacks are removed out-of-order.
type updateSub struct {
	id uint64
	fn func([]byte, any)
}

// CommittedUpdate is one committed transaction's update, as OnCommit
// receives it. Seq numbers the document's commits: see OnCommit.
type CommittedUpdate struct {
	// Seq is the commit's sequence number: 1 for the document's first commit
	// that adds or deletes something, then one more for each such commit.
	Seq uint64
	// Update is the transaction's incremental V1 update, the bytes OnUpdate
	// receives. Callbacks must not modify it.
	Update []byte
	// Origin is the origin passed to Transact or ApplyUpdate.
	Origin any
}

// commitSub pairs a unique subscription ID with an OnCommit callback.
type commitSub struct {
	id uint64
	fn func(CommittedUpdate)
}

// transactionSub pairs a unique subscription ID with a post-transaction callback.
type transactionSub struct {
	id uint64
	fn func(*Transaction)
}

// SubdocsEvent reports subdocument lifecycle changes for one transaction. The
// slices are freshly allocated per fire; do not retain or mutate them.
type SubdocsEvent struct {
	Added   []*Doc
	Removed []*Doc
	Loaded  []*Doc
}

// subdocsSub pairs a unique subscription ID with an OnSubdocs callback.
type subdocsSub struct {
	id uint64
	fn func(SubdocsEvent)
}

// Doc is the root of a Yjs collaborative document.
// All shared types (YArray, YMap, YText, …) live inside a Doc.
type Doc struct {
	clientID ClientID
	gc       bool
	guid     string // guid identifies this document (for subdocument embedding). Defaults to a random uuidv4 (see New) unless set with WithGUID.
	// linkMu guards shouldLoad, collectionID, item, parent and detached. It is a leaf lock:
	// no other lock is taken while it is held, so a parent's transaction can
	// take it, also for a document embedded in itself.
	linkMu          sync.Mutex
	shouldLoad      bool
	autoLoad        bool
	collectionID    string
	meta            []byte // encoded meta value from Yjs opts, written back byte for byte
	item            *Item  // set on integrate when this Doc is embedded as a subdocument (#63)
	parent          *Doc   // document that owns item
	detached        bool   // true once an embedded Doc is removed or destroyed
	subdocs         map[string]*Doc
	onSubdocs       []subdocsSub
	maxPendingItems int  // 0 = use defaultMaxPendingItems; see WithMaxPendingItems and #46
	noFormatCleanup bool // see WithFormatCleanup

	store *StructStore
	share map[string]sharedType // named root types

	// mu guards all document state. Transact and observer registration hold the
	// write lock; read-only methods (Get, ToSlice, Keys, etc.) hold the read
	// lock. Read methods must NOT be called from inside a Transact callback —
	// Transact holds the write lock and a nested RLock would deadlock.
	mu sync.RWMutex

	// subIDGen is a monotonically increasing counter used to issue unique IDs
	// to each observer subscription, enabling correct out-of-order unsubscribe.
	subIDGen uint64

	// onUpdate observers fire after each committed transaction that adds or
	// deletes something, with the encoded incremental V1 update bytes and the
	// transaction origin.
	onUpdate []updateSub

	// onCommit observers receive each update with its sequence number;
	// commitSeq is the last number given, counting every commit that adds or
	// deletes something.
	onCommit  []commitSub
	commitSeq uint64

	// onAfterTxn observers fire after each committed transaction with the full
	// Transaction, which carries beforeState, afterState, deleteSet and Local.
	// Used by UndoManager; also available to application code that needs
	// richer change metadata than the binary update alone provides.
	onAfterTxn []transactionSub

	// undoManagerCount tracks how many UndoManagers are currently attached to
	// this doc. While count > 0, transaction-commit auto-GC (#78 H1) is
	// suppressed because UndoManager.applyStackItem must be able to flip
	// Deleted=false on items it captured — which requires their original
	// Content to still be present. Mutated under d.mu.
	undoManagerCount int
}

// ClientID returns the document's client identifier (read-only after creation).
func (d *Doc) ClientID() ClientID {
	return d.clientID
}

// GUID returns the document's identifier. Every Doc has one — a random uuidv4 by default (Yjs parity), or the value passed to WithGUID.
func (d *Doc) GUID() string {
	return d.guid
}

// AutoLoad returns whether this subdocument should be auto-loaded by remote peers.
func (d *Doc) AutoLoad() bool {
	return d.autoLoad
}

// ShouldLoad returns whether a provider should sync this doc now.
func (d *Doc) ShouldLoad() bool {
	d.linkMu.Lock()
	defer d.linkMu.Unlock()
	return d.shouldLoad
}

// CollectionID returns the optional subdocument collection identifier. A
// subdocument without one takes its parent's when it is added, as in Yjs.
func (d *Doc) CollectionID() string {
	d.linkMu.Lock()
	defer d.linkMu.Unlock()
	return d.collectionID
}

// inheritCollectionID gives d the collection ID id when d has none, as Yjs
// cleanupTransactions does for each added subdocument.
func (d *Doc) inheritCollectionID(id string) {
	d.linkMu.Lock()
	defer d.linkMu.Unlock()
	if d.collectionID == "" {
		d.collectionID = id
	}
}

// Load signals that this subdocument's data should be synced. On a subdocument
// it sets shouldLoad=true and emits a subdocs "loaded" event on the parent; on a
// root doc it just sets shouldLoad=true. Safe to call multiple times.
//
// On an embedded subdocument, Load opens a transaction on the PARENT document,
// so it MUST NOT be called from inside the parent's Transact closure
// (re-entrant lock — same footgun as GetText-in-Transact).
func (d *Doc) Load() {
	d.linkMu.Lock()
	if d.shouldLoad {
		d.linkMu.Unlock()
		return
	}
	d.shouldLoad = true
	item, parent := d.item, d.parent
	d.linkMu.Unlock()
	if item == nil {
		return
	}
	parent.Transact(func(txn *Transaction) {
		// item can be deleted after Load copied it under linkMu and before this
		// parent transaction starts. Do not report a loaded event for that
		// removed item. A detached subdocument clears d.item and returns above.
		if item.Deleted {
			return
		}
		txn.addSubdocLoaded(d)
	})
}

// attachSubdoc records the item and parent together under linkMu and returns
// the load request that integration must report.
func (d *Doc) attachSubdoc(item *Item, parent *Doc) bool {
	d.linkMu.Lock()
	defer d.linkMu.Unlock()
	if d.item != nil || d.detached {
		panic(ErrSubdocAlreadyIntegrated)
	}
	d.item, d.parent = item, parent
	return d.shouldLoad
}

// detachSubdoc drops links that would otherwise retain the former parent.
func (d *Doc) detachSubdoc(item *Item) {
	d.linkMu.Lock()
	defer d.linkMu.Unlock()
	if d.item == item {
		d.item, d.parent, d.detached = nil, nil, true
	}
}

// maxPendingItemsLimit returns the effective cap on the pending queue depth.
func (d *Doc) maxPendingItemsLimit() int {
	if d.maxPendingItems <= 0 {
		return defaultMaxPendingItems
	}
	return d.maxPendingItems
}

// uuidV4 returns a random RFC-4122 v4 UUID string. Used as the default document
// guid so every Doc has a stable unique id for subdocument embedding (Yjs
// parity: Yjs defaults guid to uuidv4()). No external dependency.
func uuidV4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Errorf("crypto/rand failed: %w", err))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// NewClientID generates a fresh ClientID via crypto/rand.
//
// The 32-bit space matches Yjs JS upstream (which uses uint32 to stay within
// JavaScript's Number.MAX_SAFE_INTEGER). With uniform random distribution, the
// birthday-bound for collisions is around 65k peers — beyond that, collisions
// become probable. For multi-tenant deployments, callers may want to coordinate
// IDs externally; the random generation here is a collision-avoidance
// heuristic, not an authentication primitive. See SECURITY.md.
func NewClientID() ClientID {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand.Read returning error is unrecoverable — process is broken.
		panic(fmt.Errorf("crypto/rand failed: %w", err))
	}
	return ClientID(binary.BigEndian.Uint32(b[:]))
}

// New creates a new Doc with a randomly generated ClientID.
func New(opts ...DocOption) *Doc {
	d := &Doc{
		clientID:   NewClientID(),
		gc:         true,
		guid:       uuidV4(),
		shouldLoad: true,
		store:      newStructStore(),
		share:      make(map[string]sharedType),
		subdocs:    make(map[string]*Doc),
	}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// newScratchDoc skips New's crypto/rand draws, because a decode-only doc is
// built per no-op apply.
func newScratchDoc() *Doc {
	return &Doc{
		gc:         true,
		shouldLoad: true,
		store:      newStructStore(),
		share:      make(map[string]sharedType),
		subdocs:    make(map[string]*Doc),
	}
}

// rawType is a placeholder sharedType created during update decoding when the
// concrete type (YArray, YMap, YText, …) is not yet known. It is upgraded
// transparently the first time the user calls GetArray/GetMap/GetText/etc.
type rawType struct {
	abstractType
	upgraded sharedType // the wrapper that replaced it, for links upgradeRawType cannot reach
}

func (r *rawType) baseType() *abstractType { return &r.abstractType }
func (r *rawType) prepareFire(_ *Transaction, _ map[string]struct{}) func() {
	return nil // rawType has no observers
}

// getOrCreateType returns the abstractType for a named root type, creating a
// rawType placeholder if none exists yet. Must be called with d.mu already held
// (i.e., from within a Transact callback or another locked helper).
func (d *Doc) getOrCreateType(name string) *abstractType {
	if t, ok := d.share[name]; ok {
		return t.baseType()
	}
	r := &rawType{}
	r.doc = d
	r.itemMap = make(map[string]*Item)
	r.owner = r
	r.name = name
	d.share[name] = r
	return &r.abstractType
}

// upgradeRawType moves raw's state into dst, stores dst in d.share[name], and
// repoints every struct parented to raw: integrated ones all sit on its list,
// and parked ones would otherwise integrate into the discarded placeholder.
// Must be called with d.mu held.
func (d *Doc) upgradeRawType(raw *rawType, dst sharedType, name string) {
	at := dst.baseType()
	*at = raw.abstractType // copy all fields (doc, start, itemMap, length, item, name)
	at.owner = dst
	at.cleanFormatting = false
	for item := at.start; item != nil; item = item.Right {
		item.Parent = at
	}
	if d.store.pending != nil {
		for _, item := range d.store.pending.items {
			if item.Parent == &raw.abstractType {
				item.Parent = at
			}
		}
	}
	raw.upgraded = dst
	d.share[name] = dst
}

// panicRootTypeMismatch keeps a named root's concrete shared type stable. A
// root accessor with a different type must not replace the root and discard
// its contents.
func panicRootTypeMismatch(name string, existing sharedType, requested string) {
	panic(fmt.Errorf("%w: root %q has type %T; cannot access it as %s", ErrRootTypeMismatch, name, existing, requested))
}

// getArrayLocked is the lock-free body of GetArray. Callers must hold d.mu —
// either Doc.GetArray (takes it) or Transaction.GetArray (Transact holds it).
func (d *Doc) getArrayLocked(name string) *YArray {
	if t, ok := d.share[name]; ok {
		if arr, ok := t.(*YArray); ok {
			return arr
		}
		if raw, ok := t.(*rawType); ok {
			arr := &YArray{}
			d.upgradeRawType(raw, arr, name)
			return arr
		}
		panicRootTypeMismatch(name, t, "*crdt.YArray")
	}
	arr := &YArray{}
	arr.doc = d
	arr.itemMap = make(map[string]*Item)
	arr.owner = arr
	arr.name = name
	d.share[name] = arr
	return arr
}

// GetArray returns the named root YArray, creating it if it does not exist.
// It panics if that name already belongs to a different root type.
// It takes the document lock — inside a Transact callback use txn.GetArray
// instead (see Transact and GetText for the locking contract; issue #138).
func (d *Doc) GetArray(name string) *YArray {
	checkUTF8("Doc.GetArray", "name", name)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.getArrayLocked(name)
}

// getMapLocked is the lock-free body of GetMap. Callers must hold d.mu —
// either Doc.GetMap (takes it) or Transaction.GetMap (Transact holds it).
func (d *Doc) getMapLocked(name string) *YMap {
	if t, ok := d.share[name]; ok {
		if m, ok := t.(*YMap); ok {
			return m
		}
		if raw, ok := t.(*rawType); ok {
			m := &YMap{}
			d.upgradeRawType(raw, m, name)
			return m
		}
		panicRootTypeMismatch(name, t, "*crdt.YMap")
	}
	m := &YMap{}
	m.doc = d
	m.itemMap = make(map[string]*Item)
	m.owner = m
	m.name = name
	d.share[name] = m
	return m
}

// GetMap returns the named root YMap, creating it if it does not exist.
// It panics if that name already belongs to a different root type.
// It takes the document lock — inside a Transact callback use txn.GetMap
// instead (see Transact and GetText for the locking contract; issue #138).
func (d *Doc) GetMap(name string) *YMap {
	checkUTF8("Doc.GetMap", "name", name)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.getMapLocked(name)
}

// getTextLocked is the lock-free body of GetText. Callers must hold d.mu —
// either Doc.GetText (takes it) or Transaction.GetText (Transact holds it).
func (d *Doc) getTextLocked(name string) *YText {
	if t, ok := d.share[name]; ok {
		if txt, ok := t.(*YText); ok {
			return txt
		}
		if raw, ok := t.(*rawType); ok {
			txt := &YText{}
			d.upgradeRawType(raw, txt, name)
			return txt
		}
		panicRootTypeMismatch(name, t, "*crdt.YText")
	}
	txt := &YText{}
	txt.doc = d
	txt.itemMap = make(map[string]*Item)
	txt.owner = txt
	txt.name = name
	d.share[name] = txt
	return txt
}

// GetText returns the named root YText, creating it if it does not exist.
// It panics if that name already belongs to a different root type.
//
// GetText takes the document lock and therefore MUST NOT be called from
// inside a Transact callback — that self-deadlocks a non-reentrant lock,
// silently (issue #138). Inside a transaction use txn.GetText, or resolve
// the handle first:
//
//	txt := doc.GetText("t")
//	doc.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "hi", nil) })
func (d *Doc) GetText(name string) *YText {
	checkUTF8("Doc.GetText", "name", name)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.getTextLocked(name)
}

// buildPhase2 runs under d.mu (called from Transact while the lock is held)
// and returns a closure that fires all observers in the correct order.
// The closure must be invoked OUTSIDE d.mu — observers may re-enter Doc
// methods that acquire d.mu, which would deadlock under the lock.
// The closure takes the update collectAndEncodeLocked returned; OnUpdate
// observers run only when it is not nil.
//
// Returns nil only if there is nothing to fire: no observers of any kind, or
// a refused update.
// A type whose event cannot be built is skipped, and the last such panic is
// returned for the caller to re-raise once the other observers have fired.
func buildPhase2(d *Doc, txn *Transaction) (phase2 func(update []byte), panicked any) {
	if txn.refused {
		return nil, nil
	}
	// Snapshot per-type observer closures and deep-observer chains while the
	// write lock is held. prepareFire copies each type's observer slice and
	// builds the event struct, so concurrent Observe/Unobserve calls (which also
	// hold the write lock) cannot race with the fire loop below (N-C1). Walking
	// up from each changed type in order gives Yjs's changedParentTypes order.
	// The changed types in the order the transaction first changed each one,
	// which its entries hold. A transaction that changed up to eight types
	// orders them in this call's own buffer.
	var orderBuf [8]*abstractType
	changed := orderBuf[:0]
	if len(txn.changed) > len(orderBuf) {
		changed = make([]*abstractType, 0, len(txn.changed))
	}
	changed = changed[:len(txn.changed)]
	for t, c := range txn.changed {
		changed[c.order] = t
	}
	fireFns := make([]func(), 0, len(changed))
	type deepEntry struct {
		fns []func(*Transaction)
	}
	firedDeep := make(map[*abstractType]struct{})
	var deepSnap []deepEntry
	for _, t := range changed {
		// Yjs calls no observer for a type that is deleted when the
		// transaction ends, so such a text cannot start the format cleanup.
		if t.item != nil && t.item.Deleted {
			txn.skipCleanup(t)
			continue
		}
		if t.owner != nil {
			fn, p := prepareFireRecovered(t.owner, txn, txn.changed[t].keys)
			if p != nil {
				// Its observers never run, so, as in Yjs, it takes no part in
				// the format cleanup.
				txn.skipCleanup(t)
				panicked = p // the last wins, as in lib0's callAll
			}
			if fn != nil {
				fireFns = append(fireFns, fn)
			}
		}
		current := t
		for current != nil {
			if _, already := firedDeep[current]; already {
				break
			}
			firedDeep[current] = struct{}{}
			if len(current.deepObservers) > 0 {
				fns := make([]func(*Transaction), len(current.deepObservers))
				for i, s := range current.deepObservers {
					fns[i] = s.fn
				}
				deepSnap = append(deepSnap, deepEntry{fns})
			}
			if current.item != nil {
				current = current.item.Parent
			} else {
				break
			}
		}
	}
	txn.typeObserved = len(fireFns) > 0

	// Snapshot OnUpdate and OnAfterTransaction callbacks.
	onUpdateSnap := make([]func([]byte, any), len(d.onUpdate))
	for i, s := range d.onUpdate {
		onUpdateSnap[i] = s.fn
	}
	onAfterTxnSnap := make([]func(*Transaction), len(d.onAfterTxn))
	for i, s := range d.onAfterTxn {
		onAfterTxnSnap[i] = s.fn
	}

	// #63 — reconcile the subdoc registry and build the event under the lock.
	// This runs ABOVE the early-return below so GetSubdocs()/GetSubdocGUIDs()
	// reflect adds/removes even when there are zero OnSubdocs observers.
	hasSubdocs := len(txn.subdocsAdded)+len(txn.subdocsRemoved)+len(txn.subdocsLoaded) > 0
	var subdocsEv SubdocsEvent
	if hasSubdocs {
		parentCollectionID := d.CollectionID()
		for sd := range txn.subdocsAdded {
			sd.inheritCollectionID(parentCollectionID)
			d.subdocs[sd.guid] = sd
			subdocsEv.Added = append(subdocsEv.Added, sd)
		}
		for sd := range txn.subdocsRemoved {
			delete(d.subdocs, sd.guid)
			subdocsEv.Removed = append(subdocsEv.Removed, sd)
		}
		for sd := range txn.subdocsLoaded {
			subdocsEv.Loaded = append(subdocsEv.Loaded, sd)
		}
	}
	onSubdocsSnap := make([]func(SubdocsEvent), len(d.onSubdocs))
	for i, s := range d.onSubdocs {
		onSubdocsSnap[i] = s.fn
	}

	if len(fireFns) == 0 && len(deepSnap) == 0 && len(onUpdateSnap) == 0 &&
		len(onAfterTxnSnap) == 0 && (!hasSubdocs || len(onSubdocsSnap) == 0) {
		return nil, panicked
	}

	return func(update []byte) {
		// Deferred in reverse of Yjs's order (type and deep observers,
		// afterTransaction, update, subdocs), so each group still runs when an
		// earlier one panics, as Yjs runs its type and deep observers.
		if hasSubdocs {
			defer callAll(onSubdocsSnap, func(fn func(SubdocsEvent)) { fn(subdocsEv) })
		}
		if update != nil {
			defer callAll(onUpdateSnap, func(fn func([]byte, any)) { fn(update, txn.Origin) })
		}
		defer callAll(onAfterTxnSnap, func(fn func(*Transaction)) { fn(txn) })
		defer callAll(deepSnap, func(de deepEntry) {
			callAll(de.fns, func(fn func(*Transaction)) { fn(txn) })
		})
		// Deferred, so the format cleanup is decided even when a type observer
		// panics; a text whose own observer panicked takes no part, as in Yjs.
		// Read when the closure runs: prepareRemoteCleanup sets it afterwards.
		if txn.cleanup == cleanupAfterTypeObservers {
			defer d.decideFormattingCleanup(txn)
		}
		callAll(fireFns, func(fn func()) { fn() })
	}, panicked
}

// prepareFireRecovered returns t's fire function, or the panic its
// prepareFire raised, so one type's failure skips only its own observers.
func prepareFireRecovered(t sharedType, txn *Transaction, keys map[string]struct{}) (fn func(), panicked any) {
	defer func() { panicked = recover() }()
	return t.prepareFire(txn, keys), nil
}

// callAll calls fn on each element of xs. When a call panics, it makes the
// remaining calls before the panic goes on, as lib0's callAll does for Yjs
// observers; a later panic replaces an earlier one, as in Yjs.
func callAll[T any](xs []T, fn func(T)) {
	i := 0
	defer func() {
		if i < len(xs) {
			callAll(xs[i+1:], fn)
		}
	}()
	for ; i < len(xs); i++ {
		fn(xs[i])
	}
}

// collectAndEncodeLocked runs txn's GC, merges its structs and then encodes
// txn's update for the OnUpdate observers, as Yjs cleanupTransactions encodes
// the update after tryGcDeleteSet and the merge, so content txn both inserted
// and deleted is sent as ContentDeleted and a merged run is one struct. As in
// Yjs, the update carries only txn's deletions, sorted and merged, and a
// transaction that adds and deletes nothing has none. cleanupTxnLocked says
// when the GC is skipped; the merge runs either way. Caller must hold d.mu.
//
// A transaction that changes the doc takes the next commit sequence number
// last, once nothing here can panic, so a number is never given to a commit
// whose observers cannot be told.
func collectAndEncodeLocked(d *Doc, txn *Transaction) (update []byte, seq uint64) {
	cleanupTxnLocked(d, txn)
	changes := txn.changesDoc()
	if changes && (len(d.onUpdate) > 0 || len(d.onCommit) > 0) {
		update = encodeV1Locked(d, txn.beforeState, cloneDeleteSet(txn.deleteSet))
	}
	if txn.landed != nil {
		*txn.landed = encodeTxnV1Locked(txn)
	}
	if changes {
		d.commitSeq++
		seq = d.commitSeq
	}
	return update, seq
}

// commitAndUnlock releases d.mu however the commit exits, so a panic cannot
// wedge the doc; txn is marked done first, so the txn-scoped accessors fail
// loudly once the observers hold it after the unlock.
func (d *Doc) commitAndUnlock(txn *Transaction, panicking bool) (phase2 func([]byte), update []byte, cleanup bool, firePanic any) {
	defer func() {
		txn.done = true
		txn.scanMarks = nil // observers may keep txn; they must not keep the marks
		d.mu.Unlock()
	}()
	return commitLocked(d, txn, panicking)
}

// commitLocked finishes txn under d.mu: it builds the observer phase, decides
// a remote transaction's format cleanup, and then runs the GC and the encode,
// so no goroutine sees a partly collected state and the observer events see
// the content the GC removes. While a panic unwinds (panicking), a second
// panic here is dropped; one in the GC or the encode also drops the observer
// phase, whose update would be missing. firePanic is a type's failure to build
// its event: the commit still completes, and the caller re-raises it after the
// observer phase.
func commitLocked(d *Doc, txn *Transaction, panicking bool) (phase2 func([]byte), update []byte, cleanup bool, firePanic any) {
	func() {
		if panicking {
			defer func() { _ = recover() }()
		}
		phase2, firePanic = buildPhase2(d, txn)
	}()
	cleanup = !panicking && d.prepareRemoteCleanup(txn)
	var seq uint64
	func() {
		if panicking {
			defer func() {
				if recover() != nil {
					phase2 = nil
				}
			}()
		}
		update, seq = collectAndEncodeLocked(d, txn)
	}()
	phase2 = withCommitObservers(d, txn, phase2, update, seq)
	return phase2, update, cleanup, firePanic
}

// withCommitObservers adds d's OnCommit observers, snapshotted under d.mu, to
// the end of phase2. They run even when phase2 is nil, so every sequence
// number a commit takes reaches the observers registered at that commit.
func withCommitObservers(d *Doc, txn *Transaction, phase2 func([]byte), update []byte, seq uint64) func([]byte) {
	if update == nil || len(d.onCommit) == 0 {
		return phase2
	}
	snap := make([]func(CommittedUpdate), len(d.onCommit))
	for i, s := range d.onCommit {
		snap[i] = s.fn
	}
	c := CommittedUpdate{Seq: seq, Update: update, Origin: txn.Origin}
	return func(u []byte) {
		defer callAll(snap, func(fn func(CommittedUpdate)) { fn(c) })
		if phase2 != nil {
			phase2(u)
		}
	}
}

// transactInternal is the shared transaction entry point that Transact,
// TransactContext, TransactE, and TransactContextE all delegate to. It
// acquires d.mu, runs fn under the lock with panic-safe cleanup, fires
// Phase 2 observers outside the lock, and re-raises any panic to the
// caller. The ctx parameter is stored on the Transaction struct and
// exposed to fn via Transaction.Ctx().
//
// fn's returned error is captured as the named return value retErr.
// Observers fire, unless a remote apply was refused (Transaction.refused),
// before fn's error is returned.
//
// See docs/superpowers/specs/2026-04-21-transact-panic-safety-design.md
// for the full rationale on the defer/recover structure.
func (d *Doc) transactInternal(ctx context.Context, fn func(*Transaction) error, origin ...any) (retErr error) {
	var orig any
	if len(origin) > 0 {
		orig = origin[0]
	}

	d.mu.Lock()

	txn := &Transaction{
		doc:            d,
		Origin:         orig,
		Local:          true,
		deleteSet:      newOrderedDeleteSet(),
		beforeState:    d.store.StateVector(),
		appendedBefore: d.store.appended,
		// Pre-size changed to common-case capacity (#54 A): most transactions
		// touch 1-3 types, and the zero-hint alloc forces immediate rehashing
		// on the very first append. newItems is left nil — pre-sizing it here
		// added 1 alloc per txn even when no ContentString was inserted, which
		// hurt array/map-only workloads more than it helped text workloads
		// (the squashRuns target).
		changed: make(map[*abstractType]changedType, 4),
		ctx:     ctx,
	}

	defer func() {
		r := recover()

		if r != nil {
			func() {
				defer func() { _ = recover() }()
				if txn.afterState == nil {
					txn.afterState = d.store.StateVector()
				}
			}()
		}

		// Marks txn done and releases d.mu, however the commit exits.
		phase2, update, cleanup, firePanic := d.commitAndUnlock(txn, r != nil)

		if cleanup {
			// Runs even if an observer panics, as Yjs runs the cleanup.
			defer d.afterRemoteObservers(txn)
		}
		if phase2 != nil {
			phase2(update)
		}

		if r != nil {
			panic(r)
		}
		if firePanic != nil {
			panic(firePanic)
		}
	}()

	retErr = fn(txn)

	rearbitrateMoves(txn)
	txn.afterState = d.store.StateVector()

	squashRuns(txn)
	mergeSplitHalves(txn)
	return retErr
}

// Transact executes fn inside a transaction. All insertions and deletions made
// during fn are batched; observers fire once after fn returns.
//
// The optional origin value tags the transaction: observers receive it
// (OnUpdate's origin parameter, Transaction.Origin) and UndoManager's
// WithTrackedOrigins filters on it — always by Go interface equality (==).
// If you mint per-caller origin tokens as pointers, use a pointer to a
// NON-zero-size type (e.g. type token struct{ _ byte }): pointers to
// zero-size types may all share one address (runtime.zerobase) and compare
// equal, silently merging origins that were meant to be distinct — see
// WithTrackedOrigins' doc for the full trap (#203).
//
// Transact holds the document write lock for the duration of fn. Anything
// that takes that same non-reentrant lock MUST NOT be called from inside fn
// — it deadlocks silently, and Go exposes no goroutine identity with which
// to detect it (issue #138). That includes the Doc-level root accessors
// (GetMap, GetText, GetArray, GetXmlFragment), Doc.Load, observer
// registration (Observe, ObserveDeep, OnUpdate, OnAfterTransaction,
// OnSubdocs), and — notably — nested Transact on the same Doc, which
// remains an undetected deadlock.
//
// Inside fn, resolve root types through the Transaction instead — its
// accessors reuse the lock the transaction already holds — or resolve
// handles before the transaction:
//
//	doc.Transact(func(txn *crdt.Transaction) {
//	    txn.GetMap("m").Set(txn, "k", 1) // in-transaction accessor: works
//	})
//
//	m := doc.GetMap("m") // or: resolve outside...
//	doc.Transact(func(txn *crdt.Transaction) {
//	    m.Set(txn, "k", 1) // ...and use the handle inside
//	})
//
// (Observer callbacks are NOT affected — they fire after the lock is
// released and may call any Doc method; see below.)
//
// Observers are intentionally fired OUTSIDE the document lock. This means:
//   - Observer callbacks may safely call back into any Doc method (Transact,
//     GetArray, ApplyUpdate, etc.) without deadlocking.
//   - The document may be modified by another goroutine between the time fn
//     returns and the time observers fire; observers should treat txn as a
//     snapshot of what changed, not a live view of the current state.
//
// Panic semantics:
//   - If fn panics (or any Phase 1 work panics), d.mu is released via defer.
//   - Observers fire with whatever partial state was committed before the
//     panic: OnUpdate receives a V1 update describing the mutations that
//     completed (and does not fire if fn panicked before mutating);
//     per-type, deep, and OnAfterTransaction observers fire for what was
//     recorded in txn.changed, except that per-type and deep observers skip a
//     type deleted by then.
//   - The original panic is re-raised to the caller after observers fire,
//     unless an observer panics too (see below).
//   - Rollback is NOT supported. The in-memory doc reflects fn's partial
//     work. Callers who need atomicity must implement it above Transact.
//     This matches the behavior of Yjs JS and the Rust yrs implementation;
//     yrs explicitly directs users to UndoManager for transactional undo.
//   - A panicking observer does not stop the others: every per-type, deep,
//     OnUpdate, OnAfterTransaction and OnSubdocs observer still runs, and the
//     panic reaches the caller afterwards. If more than one panics, or fn
//     and an observer both panic, the last panic in firing order reaches
//     the caller, as the last throw does in Yjs.
//   - A type whose observer event cannot be built skips only its own
//     observers. The transaction still commits and every other observer
//     fires, OnUpdate included; then that panic reaches the caller, unless fn
//     or an observer panicked too. Yjs builds a text's delta lazily, inside
//     its observer's slot, so there an earlier observer's panic would not
//     replace it.
func (d *Doc) Transact(fn func(*Transaction), origin ...any) {
	_ = d.transactInternal(context.Background(), func(t *Transaction) error {
		fn(t)
		return nil
	}, origin...)
}

// TransactE is like Transact but allows fn to return an error. The error is
// returned to the caller after all observers have fired. Mutations commit
// regardless of the error (no rollback — matches Yjs JS doc.transact(f) and
// the Rust yrs implementation).
//
//   - If fn returns nil, TransactE returns nil.
//   - If fn returns a non-nil error, that error becomes the return value of
//     TransactE. Mutations that fn completed before returning are committed.
//   - Observers (OnUpdate, OnAfterTransaction, per-type) fire BEFORE TransactE
//     returns the error — matching the Yjs JS "finally-block observer" pattern.
//   - If fn panics, the existing v1.1.1 panic-safety contract applies: partial
//     state commits, observers fire with partial changes, and the panic is
//     re-raised to the caller. TransactE does not swallow panics.
func (d *Doc) TransactE(fn func(*Transaction) error, origin ...any) error {
	return d.transactInternal(context.Background(), fn, origin...)
}

// OnUpdate registers a callback that fires after every committed transaction
// that adds or deletes something, as the Yjs update event does: an apply of
// an update the document already holds, or a transaction that changes
// nothing, does not call it. The callback receives the incremental V1 update
// bytes for that transaction and the origin value passed to Transact.
// Returns an unsubscribe function.
// With GC on, the update is encoded after the transaction's GC, as in Yjs, so
// content the transaction both inserted and deleted is sent as a tombstone.
//
// Callbacks that compare the origin (an echo guard, a per-user filter) do so
// with Go ==, so the caution on Transact's doc applies: pointer origin
// tokens must point at non-zero-size types, or distinct tokens may alias
// (runtime.zerobase, #203).
//
// The unsubscribe function is safe to call concurrently and handles
// out-of-order unsubscription correctly (no index-capture bug).
func (d *Doc) OnUpdate(fn func(update []byte, origin any)) func() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.subIDGen++
	id := d.subIDGen
	d.onUpdate = append(d.onUpdate, updateSub{id: id, fn: fn})
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		for i, s := range d.onUpdate {
			if s.id == id {
				d.onUpdate = append(d.onUpdate[:i], d.onUpdate[i+1:]...)
				return
			}
		}
	}
}

// OnCommit registers fn to receive each committed transaction that adds or
// deletes something, with its update, its origin and its sequence number.
// Returns an unsubscribe function.
//
// fn runs after the document lock is released, after the transaction's other
// observers, as OnUpdate does. So when transactions commit concurrently, fn
// can be called out of commit order: the sequence number gives that order.
// The numbers have no gaps: a commit with number n reaches every OnCommit
// observer registered when it committed, and n-1 belongs to the commit
// before it. A reader that rebuilds the document from its updates (to render
// each commit, say) registers fn, then takes a base from
// EncodeStateAsUpdateWithSeq, drops each update numbered at or below the
// base's, and applies the rest in sequence order.
//
// Numbers count commits from the Doc's creation and are not persisted. An
// update whose structs all wait for a missing predecessor, and that deletes
// nothing the Doc holds, changes nothing and takes no number; the update
// that later fills the gap carries them. A deletion of an item the Doc holds
// applies at once, and gives its commit a number.
// A commit whose GC or encode panics, which only a library bug causes, takes
// no number either, and no update carries what it changed, as with OnUpdate.
func (d *Doc) OnCommit(fn func(CommittedUpdate)) func() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.subIDGen++
	id := d.subIDGen
	d.onCommit = append(d.onCommit, commitSub{id: id, fn: fn})
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		for i, s := range d.onCommit {
			if s.id == id {
				d.onCommit = append(d.onCommit[:i], d.onCommit[i+1:]...)
				return
			}
		}
	}
}

// EncodeStateAsUpdateWithSeq encodes the whole document as a V1 update, as
// EncodeStateAsUpdate does, together with the sequence number of the last
// commit that update includes, both read under one lock. See OnCommit. The
// update includes structs still waiting for a missing predecessor, which no
// committed update has carried yet.
func (d *Doc) EncodeStateAsUpdateWithSeq() (update []byte, seq uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return encodeStateAsUpdateV1Locked(d, nil), d.commitSeq
}

// OnAfterTransaction registers a callback that fires after every committed
// transaction, receiving the full Transaction object. This provides richer
// change metadata than OnUpdate (beforeState, afterState, deleteSet, Local
// flag) and is the hook used by UndoManager. It fires after the type and deep
// observers and before OnUpdate, as Yjs emits afterTransaction before update.
// Returns an unsubscribe function.
func (d *Doc) OnAfterTransaction(fn func(*Transaction)) func() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.subIDGen++
	id := d.subIDGen
	d.onAfterTxn = append(d.onAfterTxn, transactionSub{id: id, fn: fn})
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		for i, s := range d.onAfterTxn {
			if s.id == id {
				d.onAfterTxn = append(d.onAfterTxn[:i], d.onAfterTxn[i+1:]...)
				return
			}
		}
	}
}

// OnSubdocs registers a callback fired once after any transaction that adds,
// removes, or loads subdocuments. Returns an unsubscribe function. Mirrors
// OnUpdate (safe concurrent, out-of-order unsubscribe).
func (d *Doc) OnSubdocs(fn func(SubdocsEvent)) func() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.subIDGen++
	id := d.subIDGen
	d.onSubdocs = append(d.onSubdocs, subdocsSub{id: id, fn: fn})
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		for i, s := range d.onSubdocs {
			if s.id == id {
				d.onSubdocs = append(d.onSubdocs[:i], d.onSubdocs[i+1:]...)
				return
			}
		}
	}
}

// GetSubdocs returns the resident subdocuments, sorted by guid.
func (d *Doc) GetSubdocs() []*Doc {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]*Doc, 0, len(d.subdocs))
	for _, sd := range d.subdocs {
		out = append(out, sd)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].guid < out[j].guid })
	return out
}

// GetSubdocGUIDs returns the guids of the resident subdocuments, sorted.
func (d *Doc) GetSubdocGUIDs() []string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]string, 0, len(d.subdocs))
	for g := range d.subdocs {
		out = append(out, g)
	}
	sort.Strings(out)
	return out
}

// getXmlFragmentLocked is the lock-free body of GetXmlFragment. Callers must
// hold d.mu — either Doc.GetXmlFragment (takes it) or
// Transaction.GetXmlFragment (Transact holds it).
func (d *Doc) getXmlFragmentLocked(name string) *YXmlFragment {
	if t, ok := d.share[name]; ok {
		if f, ok := t.(*YXmlFragment); ok {
			return f
		}
		if raw, ok := t.(*rawType); ok {
			f := &YXmlFragment{}
			d.upgradeRawType(raw, f, name)
			return f
		}
		panicRootTypeMismatch(name, t, "*crdt.YXmlFragment")
	}
	f := &YXmlFragment{}
	f.doc = d
	f.itemMap = make(map[string]*Item)
	f.owner = f
	f.name = name
	d.share[name] = f
	return f
}

// GetXmlFragment returns the named root YXmlFragment, creating it if it does
// not exist. It panics if that name already belongs to a different root type.
// It takes the document lock — inside a Transact callback use
// txn.GetXmlFragment instead (see Transact and GetText for the locking
// contract; issue #138).
func (d *Doc) GetXmlFragment(name string) *YXmlFragment {
	checkUTF8("Doc.GetXmlFragment", "name", name)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.getXmlFragmentLocked(name)
}

// StateVector returns the current state vector of the document.
func (d *Doc) StateVector() StateVector {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.store.StateVector()
}

// StructCount returns how many structs the document holds: the items of every
// client, deleted items and the placeholders of garbage-collected ones
// included. A struct holds a run of content, not one element, and an insert or
// a delete inside a run splits it, so the count follows how the content was
// edited and how it arrived, not only what it is. It is this replica's count:
// text typed one character per transaction is a struct per character on the
// writer and on a replica that applied each transaction's update, and one
// struct on a replica that loads the writer's state in one update.
//
// Structs parked until a missing dependency arrives are not counted until they
// integrate (PendingStats reports them), and a subdocument's structs are
// counted by its own Doc.
//
// StructCount walks the document's clients, not its structs, and allocates
// nothing. It takes the document's read lock, and so must not be called
// inside a Transact callback (see Transact and GetText).
func (d *Doc) StructCount() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.store.Count()
}

// ClientCount returns how many clients the document holds structs from: every
// client with an item in the document, whether deleted or garbage-collected
// since, so a client counts from the first of its writes that integrates here
// and stays counted. It is the number of clients StateVector returns.
//
// A client that has only deleted is not counted, nor is a client whose every
// struct is parked until a missing dependency arrives (PendingStats reports
// them), and a subdocument's clients are counted by its own Doc.
//
// ClientCount allocates nothing and takes the same time however many clients
// the document holds. It takes the document's read lock, and so must not be
// called inside a Transact callback (see Transact and GetText).
func (d *Doc) ClientCount() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.store.clients)
}

// EncodeStateAsUpdate encodes the full document state as a V1 binary update.
func (d *Doc) EncodeStateAsUpdate() []byte {
	return EncodeStateAsUpdateV1(d, nil)
}

// ApplyUpdate decodes and integrates a V1 binary update into the document.
func (d *Doc) ApplyUpdate(update []byte) error {
	return ApplyUpdateV1(d, update, nil)
}

// TransactContext is like Transact but associates a context with the
// transaction so fn can cooperatively observe cancellation.
//
// If ctx is already cancelled when TransactContext is called, fn is not
// invoked and ctx.Err() is returned immediately.
//
// Inside fn, callers can poll txn.Ctx().Err() or <-txn.Ctx().Done() to
// detect cancellation and return early. Any mutations fn completed
// before returning are committed (no rollback, consistent with the
// Transact panic-safety contract — see Transact's godoc).
//
// If ctx cancels during fn and fn does not poll, fn runs to completion —
// Go has no safe mechanism for interrupting arbitrary fn code. ctx.Err()
// is returned after the transaction commits as a "missed cancellation"
// signal to the caller. It is not an error flag for the mutations; those
// are committed either way.
//
// Neither Yjs JS nor the Rust yrs implementation offers mid-fn
// interruption either; cooperative polling is the ecosystem norm.
func (d *Doc) TransactContext(ctx context.Context, fn func(*Transaction), origin ...any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_ = d.transactInternal(ctx, func(t *Transaction) error {
		fn(t)
		return nil
	}, origin...)
	return ctx.Err()
}

// TransactContextE is like TransactContext but allows fn to return an error.
// It combines context-cancellation awareness with fn-error propagation.
//
//   - If ctx is already cancelled when TransactContextE is called, fn is not
//     invoked and ctx.Err() is returned immediately.
//   - If fn returns nil and ctx is not cancelled after the transaction commits,
//     TransactContextE returns nil.
//   - If fn returns a non-nil error but ctx is still fine, that error is
//     returned.
//   - If ctx cancels during fn (cooperative only — Go cannot safely interrupt
//     arbitrary fn code), ctx.Err() wins over fn's error. This matches the
//     precedent set by TransactContext and Yjs JS's ecosystem norm of
//     cooperative cancellation polling via txn.Ctx().
//   - Mutations commit regardless of fn's error or ctx cancellation (no
//     rollback — matches Yjs JS doc.transact(f) and yrs semantics).
//   - Observers fire BEFORE TransactContextE returns, even when fn errors.
//   - Panics in fn follow the v1.1.1 panic-safety contract (partial commit,
//     observer fire, re-raise).
func (d *Doc) TransactContextE(ctx context.Context, fn func(*Transaction) error, origin ...any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fnErr := d.transactInternal(ctx, fn, origin...)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return fnErr
}

// PendingStats is a snapshot of the doc's pending-queue depth. Returned by
// Doc.PendingStats. Used for observability — operators can monitor queue
// growth to detect adversarial peers or persistent convergence gaps. The
// snapshot is immediately stale; do not use as a synchronization primitive.
type PendingStats struct {
	// Items is the number of decoded items parked in the pending queue
	// (waiting for cross-update Origin/OriginRight dependencies or
	// same-client clock-gap dependencies to arrive).
	Items int

	// DeleteRanges is the total number of delete-set ranges in pendingDs
	// across all clients. Each range is one [clock, clock+len) span.
	DeleteRanges int

	// MissingFor lists the ClientIDs that pending items reference but
	// haven't yet received. Sorted ascending. Read-only.
	MissingFor []ClientID
}

// PendingStats returns a snapshot of the pending-queue state. Cheap; takes
// a read lock and copies a few values. Intended for operational monitoring
// of out-of-order delta convergence; see v1.2.0 release notes for the
// pending-structs machinery this exposes. It counts what the document holds
// parked whether or not its encoded state carries it (SetParkedOutOfState).
func (d *Doc) PendingStats() PendingStats {
	d.mu.RLock()
	defer d.mu.RUnlock()

	stats := PendingStats{}
	if d.store.pending != nil {
		stats.Items = len(d.store.pending.items)
		// missing is a StateVector (map[ClientID]uint64) — extract sorted keys
		missing := make([]ClientID, 0, len(d.store.pending.missing))
		for c := range d.store.pending.missing {
			missing = append(missing, c)
		}
		sort.Slice(missing, func(i, j int) bool { return missing[i] < missing[j] })
		stats.MissingFor = missing
	}
	stats.DeleteRanges = d.store.pendingDsRanges
	return stats
}

// Destroy detaches all observers and clears internal state, releasing
// references held by the document. After Destroy the document must not be used.
func (d *Doc) Destroy() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.onUpdate = nil
	d.onCommit = nil
	d.onAfterTxn = nil
	d.share = make(map[string]sharedType)
	d.store = newStructStore()
	d.linkMu.Lock()
	d.item, d.parent, d.detached = nil, nil, true
	d.linkMu.Unlock()
}
