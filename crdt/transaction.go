package crdt

import (
	"context"
	"math"
	"slices"
	"sort"
)

// Transaction batches a set of insertions and deletions into a single atomic
// operation. Observers fire once per transaction, not once per operation,
// which keeps event handler overhead proportional to transactions not edits.
type Transaction struct {
	doc    *Doc
	Origin any  // user-supplied tag forwarded to update observers
	Local  bool // true when the change originated on this peer; false while applying a remote update
	// done is set (under d.mu, just before the commit releases it) once this
	// transaction has committed. The transaction-scoped root accessors check
	// it and fail loudly instead of silently mutating d.share without the
	// lock: the realistic misuses — an OnAfterTransaction observer (which
	// receives the *Transaction after unlock) or code retaining the txn past
	// its callback — run on the same goroutine that committed, so program
	// order guarantees they observe done == true. A transaction smuggled to
	// another goroutine while still live is unaffected (that is already
	// undefined for every txn method); for one used cross-goroutine after
	// commit the check is best-effort. It sits beside Local so the two share
	// a word.
	done        bool
	scanBounded bool // this remote apply's conflict scans may pass only scanLeft more items (ApplyOptions.MaxIntegrateScan)
	scanLeft    uint32
	deleteSet   DeleteSet
	beforeState StateVector
	afterState  StateVector
	// changed tracks which types were modified, and what about each. Add
	// entries only through addChanged, which records the order too.
	changed map[*abstractType]changedType
	// newItems collects ContentString items integrated during this transaction.
	// Used by squashRuns to merge same-client runs before the transaction's
	// update is encoded.
	newItems []*Item
	// mergeStructs collects right-halves produced by splitItem during this
	// transaction. mergeTxnStructs tries to merge each with its neighbours at
	// commit, so a split that turned out to be transient (no item was inserted
	// between the halves) is reversed. Mirrors Yjs JS's `_mergeStructs`.
	mergeStructs []*Item
	// rearbitrate queues, per parent, move targets whose winning ContentMove
	// was tombstoned; rearbitrateMoves resolves them in one pass at commit.
	rearbitrate map[*abstractType]map[*Item]struct{}
	// movedBefore holds each move target's MovedBy as it was before this
	// transaction first changed it, so YArray deltas can diff the old render.
	movedBefore map[*Item]*Item
	// subdocsAdded/subdocsRemoved/subdocsLoaded track subdocument lifecycle
	// changes made during this transaction (#63). Populated by Item.integrate
	// and Item.delete when the item's Content is a *ContentDoc. Reconciled
	// into Doc.subdocs and turned into a SubdocsEvent by buildPhase2 at commit.
	// An add followed by a delete of the same doc within the same transaction
	// cancels out (removed from subdocsAdded/subdocsLoaded, never added to
	// subdocsRemoved) so no event fires for a net no-op.
	subdocsAdded   map[*Doc]struct{}
	subdocsRemoved map[*Doc]struct{}
	subdocsLoaded  map[*Doc]struct{}
	// ctx is the context associated with this transaction. Set to
	// context.Background() by Transact and to the caller's ctx by
	// TransactContext. Exposed via the Ctx() method so fn can poll for
	// cancellation.
	ctx context.Context
	// scanMarks holds the marks this transaction's conflict scans leave on
	// the items they pass (Item.integrate), and scanSerial numbers the scans.
	scanMarks  map[*Item]scanMark
	scanSerial uint32
	// cleanup is a remote transaction's format cleanup decision, which
	// afterRemoteObservers reads once the observers have fired;
	// cleanupAfterTypeObservers defers it until the type observers
	// (typeObserved: there are some) have run, where Yjs makes it.
	// cleanupSkipped holds the changed types that take no part in it: those
	// deleted at commit, and texts whose own observers panicked.
	cleanup        cleanupDecision
	typeObserved   bool
	cleanupSkipped map[*abstractType]struct{}
	// landed, when set, receives ApplyUpdateV1Landed's update of what this
	// failed apply integrated, encoded after the GC as OnUpdate's update is.
	landed *[]byte
	// seqOut, when set, receives at commit, under the document lock, the
	// commit's sequence number when the transaction changes the document, and
	// otherwise the number of the last commit before it (ApplyUpdateV1Seq).
	seqOut *uint64
	// deletedFormats holds, per client and sorted, the clocks of the format
	// markers this remote transaction deleted, recorded for the format
	// cleanup before the GC.
	deletedFormats map[ClientID][]uint64
	// appendedBefore is the store's appended count when the transaction
	// began.
	appendedBefore uint64
	// refused marks a remote apply that failed without changing the store,
	// so the commit fires nothing.
	refused bool
	// parked is set once the transaction parks a struct or a delete range.
	parked bool
	// parkedItems are the structs this transaction parked; a failed apply's
	// landed update carries the ones still parked, as the update it was handed does.
	parkedItems []*Item
	// parkedDeletes are the delete ranges this transaction parked, waiting for
	// the structs they delete; a failed apply's landed update carries them too.
	parkedDeletes DeleteSet
}

// changedStore reports whether t changed the store, parking included, which
// a failed apply reads to decide whether to tell observers.
func (t *Transaction) changedStore() bool {
	return t.changesDoc() || len(t.changed) > 0 || t.parked
}

// changesDoc reports whether t deleted something or added structs, the
// condition under which Yjs emits a transaction's update. It reads the
// store, so it holds inside the transaction as well as at commit, in O(1).
func (t *Transaction) changesDoc() bool {
	return len(t.deleteSet.clients) > 0 || t.doc.store.appended != t.appendedBefore
}

// noteParkedDeletes records ds, which this transaction parked.
func (t *Transaction) noteParkedDeletes(ds DeleteSet) {
	t.parked = true
	if t.parkedDeletes.clients == nil {
		t.parkedDeletes = newDeleteSet()
	}
	t.parkedDeletes.Merge(ds)
}

// Ctx returns the context associated with this transaction. Transactions
// started via Transact return context.Background(); transactions started
// via TransactContext return the caller's ctx. fn can poll Ctx().Err()
// or <-Ctx().Done() to detect cancellation and return early.
//
// Returning early from fn commits whatever mutations have been made so
// far — there is no rollback. Callers needing atomicity should recover
// and reconcile via sync or recreate the doc from persistence.
func (t *Transaction) Ctx() context.Context {
	return t.ctx
}

// ChangedTypes returns each shared type an item was integrated into or deleted
// from in the transaction, once, in the order they first changed. A change under
// a nested type names that type; walk Parent to find its containers.
//
// Unlike the keys of Yjs `transaction.changed`, it also names types the
// transaction created or deleted, and a deleted type a concurrent remote change
// still writes into until GC collects it (GC off or an UndoManager defers
// that). A deleted type is no longer among its Parent's children or values,
// which is how a caller drops those; a created type is, so leaving those out
// needs the caller to know what existed before. It never names an internal
// placeholder (a root not yet opened by name, or a nested type of an unknown
// class).
//
// It reads only the committed transaction, so it is safe in OnAfterTransaction;
// see Parent for walking from an entry. Each call returns a new slice.
func (t *Transaction) ChangedTypes() []SharedType {
	ordered := make([]*abstractType, len(t.changed))
	for at, c := range t.changed {
		ordered[c.order] = at
	}
	types := make([]SharedType, 0, len(ordered))
	for _, at := range ordered {
		switch at.owner.(type) {
		case nil, *rawType:
			continue
		}
		types = append(types, at.owner)
	}
	return types
}

// Transaction-scoped root accessors (issue #138).
//
// The Doc-level GetText/GetMap/GetArray/GetXmlFragment take the document
// lock, which Transact already holds for the whole callback — calling them
// inside fn self-deadlocks a non-reentrant lock. These methods resolve (and
// create-on-miss) the same root types WITHOUT re-locking, reusing the lock
// the transaction holds — so the natural in-transaction call simply works,
// mirroring yrs, where root handles are resolved through the transaction.
//
// They are valid ONLY inside the Transact callback that received this
// Transaction (the same lifetime rule as passing txn to Insert/Set/Delete).
// After the transaction commits — in an observer, or via a retained txn —
// they PANIC instead of mutating d.share without the lock.

// assertLive panics when the transaction has already committed. See the
// Transaction.done field for why this is deterministic for the realistic
// (same-goroutine) misuses.
func (t *Transaction) assertLive(method string) {
	if t.done {
		panic("crdt: Transaction." + method + " used after commit (inside an observer or " +
			"retained past the Transact callback) — resolve root types via doc." + method +
			" there (issue #138)")
	}
}

// GetText returns the named root YText, creating it if it does not exist.
// It panics if that name already belongs to a different root type. Safe to
// call inside the Transact callback; see the section comment above.
func (t *Transaction) GetText(name string) *YText {
	checkUTF8("Transaction.GetText", "name", name)
	t.assertLive("GetText")
	return t.doc.getTextLocked(name)
}

// GetMap returns the named root YMap, creating it if it does not exist.
// It panics if that name already belongs to a different root type. Safe to
// call inside the Transact callback; see the section comment above.
func (t *Transaction) GetMap(name string) *YMap {
	checkUTF8("Transaction.GetMap", "name", name)
	t.assertLive("GetMap")
	return t.doc.getMapLocked(name)
}

// GetArray returns the named root YArray, creating it if it does not exist.
// It panics if that name already belongs to a different root type. Safe to
// call inside the Transact callback; see the section comment above.
func (t *Transaction) GetArray(name string) *YArray {
	checkUTF8("Transaction.GetArray", "name", name)
	t.assertLive("GetArray")
	return t.doc.getArrayLocked(name)
}

// GetXmlFragment returns the named root YXmlFragment, creating it if it does
// not exist. It panics if that name already belongs to a different root type.
// Safe to call inside the Transact callback; see the section comment above.
func (t *Transaction) GetXmlFragment(name string) *YXmlFragment {
	checkUTF8("Transaction.GetXmlFragment", "name", name)
	t.assertLive("GetXmlFragment")
	return t.doc.getXmlFragmentLocked(name)
}

// squashRuns merges adjacent ContentString items that were both created in this
// transaction and form a contiguous clock run from the same client.
//
// Only items with ID.Clock >= beforeState.Clock(client) are eligible;
// mergeTxnStructs, which also runs before the encode, then merges a new run
// into the item it continues.
//
// Two items merge under Item.mergeable, Yjs's Item.mergeWith conditions: the
// merged struct must still place every character where it was.
//
// Store compaction starts at the first squashed item.
func squashRuns(txn *Transaction) {
	if len(txn.newItems) == 0 {
		return
	}

	// Group new ContentString items by client.
	byClient := make(map[ClientID][]*Item, 4)
	for _, item := range txn.newItems {
		if !item.Deleted {
			byClient[item.ID.Client] = append(byClient[item.ID.Client], item)
		}
	}

	store := txn.doc.store

	// removedByClient collects items squashed into their left neighbour.
	// Items are appended in clock order (squashRuns processes them that way),
	// so the compaction pass can use a two-pointer merge instead of a hash
	// lookup — avoiding 182k map-insert operations on the hot decode path.
	var removedByClient map[ClientID][]*Item

	for client, items := range byClient {
		if len(items) < 2 {
			continue
		}
		sort.Slice(items, func(i, j int) bool {
			return items[i].ID.Clock < items[j].ID.Clock
		})
		beforeClock := txn.beforeState.Clock(client)

		i := 0
		for i < len(items) {
			left := items[i]

			// Skip ineligible run starts.
			if left.Deleted || left.ID.Clock < beforeClock {
				i++
				continue
			}

			j := i + 1
			for ; j < len(items); j++ {
				right := items[j]
				// Only store neighbours merge: right's clock must follow left's.
				if right.ID.Clock != left.ID.Clock+uint64(left.Content.Len()) || !left.mergeable(right) {
					break
				}
				left.absorb(right)
				// Schedule for store removal (appended in clock order).
				if removedByClient == nil {
					removedByClient = make(map[ClientID][]*Item, 1)
				}
				removedByClient[client] = append(removedByClient[client], right)
			}
			if j > i+1 {
				// Compact items slice: skip over all absorbed entries.
				items = append(items[:i+1], items[j:]...)
			}
			i++
		}
	}

	for client, removed := range removedByClient {
		store.clients[client] = dropSquashed(store.clients[client], removed)
	}
}

// changedType is one entry of a transaction's changed map: the map keys the
// transaction changed in that type, and the type's place in the order the
// transaction first changed each of its types, which is the order Yjs fires
// their observers in. An entry is never removed, so the orders of one
// transaction's entries are 0 to len(changed)-1, which buildPhase2 uses as
// indices.
type changedType struct {
	keys  map[string]struct{}
	order int
}

// dropSquashed removes removed, which ascend by clock and are all in the
// clock-sorted storeItems, from storeItems in place. Squashed items are new in
// this transaction, so they sit in the tail of the slice: one two-pointer pass
// from the first of them drops them.
func dropSquashed(storeItems, removed []*Item) []*Item {
	first := removed[0].ID.Clock
	n := sort.Search(len(storeItems), func(i int) bool { return storeItems[i].ID.Clock >= first })
	ri := 0
	for _, item := range storeItems[n:] {
		if ri < len(removed) && item == removed[ri] {
			ri++ // skip this squashed item
		} else {
			storeItems[n] = item
			n++
		}
	}
	// Zero out the tail to release GC references.
	for k := n; k < len(storeItems); k++ {
		storeItems[k] = nil
	}
	return storeItems[:n]
}

// addChanged records that a type was modified, optionally under a specific key.
// It is the only writer of changed, which keeps the orders dense.
func (txn *Transaction) addChanged(t *abstractType, key string) {
	c, ok := txn.changed[t]
	if !ok {
		c = changedType{keys: make(map[string]struct{}), order: len(txn.changed)}
		txn.changed[t] = c
	}
	c.keys[key] = struct{}{}
}

// addSubdocAdded records that d was newly embedded (integrated) during this
// transaction (#63).
func (t *Transaction) addSubdocAdded(d *Doc) {
	if t.subdocsAdded == nil {
		t.subdocsAdded = map[*Doc]struct{}{}
	}
	t.subdocsAdded[d] = struct{}{}
}

// addSubdocLoaded records that d should be reported as loaded in this
// transaction's SubdocsEvent (#63).
func (t *Transaction) addSubdocLoaded(d *Doc) {
	if t.subdocsLoaded == nil {
		t.subdocsLoaded = map[*Doc]struct{}{}
	}
	t.subdocsLoaded[d] = struct{}{}
}

// addSubdocRemoved records that d was detached (deleted) during this
// transaction (#63).
func (t *Transaction) addSubdocRemoved(d *Doc) {
	if t.subdocsRemoved == nil {
		t.subdocsRemoved = map[*Doc]struct{}{}
	}
	t.subdocsRemoved[d] = struct{}{}
}

// cleanupTxnLocked finishes txn as Yjs cleanupTransactions does once its
// observer deltas are built: it collects the content txn deleted and then
// merges structs with mergeTxnStructs, which runs even when the GC does not.
// Caller must hold d.mu.
//
// The GC is skipped while an UndoManager is attached: undoing a deletion
// re-inserts a copy of the deleted item's content (applyStackItem → redoItem),
// which needs that content. Yjs keeps such items with a per-item keep flag;
// ygo suspends the transaction GC for the undo manager's lifetime instead.
// RunGC remains available as the explicit manual entry point.
func cleanupTxnLocked(d *Doc, txn *Transaction) {
	if d.gc && d.undoManagerCount == 0 {
		gcTxnDeleteSet(d, txn)
	}
	mergeTxnStructs(txn)
}

// mergeTxnStructs merges structs at the end of txn as Yjs cleanupTransactions
// does once the transaction's deleted content is collected: each struct in
// txn's delete set, each struct txn added and each split half it recorded
// merges with the structs on its left while each pair encodes as one struct.
// The merge also reaches a struct of an earlier transaction, so a run typed
// or deleted one transaction at a time stays one struct.
func mergeTxnStructs(txn *Transaction) {
	for client := range txn.deleteSet.clients {
		mergeClientStructs(txn, client)
	}
	for client, clock := range txn.afterState {
		if _, done := txn.deleteSet.clients[client]; !done && txn.beforeState.Clock(client) != clock {
			mergeClientStructs(txn, client)
		}
	}
	forHalfClients(txn, func(client ClientID) {
		_, deleted := txn.deleteSet.clients[client]
		if !deleted && txn.beforeState.Clock(client) == txn.afterState.Clock(client) {
			mergeClientStructs(txn, client)
		}
	})
}

// mergeSplitHalves merges each split half txn recorded back into its left
// half. It runs before the transaction's update is encoded, so the update
// carries a transient split as one struct; mergeTxnStructs merges the rest
// later.
func mergeSplitHalves(txn *Transaction) {
	store := txn.doc.store
	for _, half := range txn.mergeStructs {
		structs := store.clients[half.ID.Client]
		pos := findStructIndex(structs, half.ID.Clock)
		if pos < 1 || structs[pos] != half {
			continue
		}
		if left := structs[pos-1]; left.mergeable(half) {
			left.absorb(half)
			store.clients[half.ID.Client] = slices.Delete(structs, pos, pos+1)
		}
	}
}

// forHalfClients calls fn once for each client that has a split half in txn.
// Halves usually belong to one client, so a map is made only for a second one.
func forHalfClients(txn *Transaction, fn func(ClientID)) {
	var done map[ClientID]struct{}
	for i, half := range txn.mergeStructs {
		client := half.ID.Client
		if i > 0 {
			if _, ok := done[client]; ok || client == txn.mergeStructs[0].ID.Client {
				continue
			}
			if done == nil {
				done = make(map[ClientID]struct{}, 1)
			}
			done[client] = struct{}{}
		}
		fn(client)
	}
}

// mergeSpan is a range of indices, lo to hi inclusive, into a client's
// structs: index p names the pair of structs p-1 and p.
type mergeSpan struct{ lo, hi int }

// mergeClientStructs merges, in one forward pass, the pairs of client's
// structs that Yjs's cleanupTransactions tries for txn. One pass is enough
// because every change that makes a pair mergeable puts it in a span, except
// a MovedBy change, which Yjs does not have.
func mergeClientStructs(txn *Transaction, client ClientID) {
	store := txn.doc.store
	structs := store.clients[client]
	n := len(structs)
	if n < 2 {
		return
	}
	ranges := txn.deleteSet.clients[client]
	halves := 0
	for _, half := range txn.mergeStructs {
		if half.ID.Client == client {
			halves++
		}
	}
	spans := make([]mergeSpan, 0, len(ranges)+1+halves)
	for _, r := range ranges {
		// From the struct after the range down to the range's first struct.
		lo := findStructIndex(structs, r.Clock)
		if lo < 0 || structs[lo].ID.Clock < r.Clock {
			lo++
		}
		lo = max(lo, 1)
		if hi := min(n-1, findStructIndex(structs, r.Clock+r.Len-1)+1); lo <= hi {
			spans = append(spans, mergeSpan{lo, hi})
		}
	}
	if before := txn.beforeState.Clock(client); before != txn.afterState.Clock(client) {
		// The added structs, the first of them with the struct before it.
		spans = append(spans, mergeSpan{max(findStructIndex(structs, before), 1), n - 1})
	}
	for _, half := range txn.mergeStructs {
		if half.ID.Client == client {
			// The half with the struct before it and the struct after it.
			pos := findStructIndex(structs, half.ID.Clock)
			spans = append(spans, mergeSpan{max(pos, 1), min(pos+1, n-1)})
		}
	}
	if len(spans) == 0 {
		return
	}
	// A merge carries on to the left while the pairs there merge. With the
	// spans sorted by lo, a span walks only over pairs above every earlier
	// span's hi: below that, the earlier spans cover the pairs already. So no
	// pair is walked twice.
	slices.SortFunc(spans, func(a, b mergeSpan) int { return a.lo - b.lo })
	reach := 0
	for i := range spans {
		for spans[i].lo > reach+1 && structs[spans[i].lo-1].mergeable(structs[spans[i].lo]) {
			spans[i].lo--
		}
		reach = max(reach, spans[i].hi)
	}
	w, next := 0, 0 // structs[:w] is done; structs[next:] is not yet visited
	for i := 0; i < len(spans); {
		lo, hi := spans[i].lo, spans[i].hi
		for i++; i < len(spans) && spans[i].lo <= hi+1; i++ {
			hi = max(hi, spans[i].hi)
		}
		if w != next {
			copy(structs[w:], structs[next:lo])
		}
		w += lo - next
		for r := lo; r <= hi; r++ {
			if structs[w-1].mergeable(structs[r]) {
				structs[w-1].absorb(structs[r])
			} else {
				structs[w] = structs[r]
				w++
			}
		}
		next = hi + 1
	}
	if w == next {
		return
	}
	w += copy(structs[w:], structs[next:])
	clear(structs[w:])
	store.clients[client] = structs[:w]
}

// scanMark is a conflict scan's mark on an item it passed: which scan of the
// transaction, and at which step of it (Item.integrate).
type scanMark struct{ scan, step uint32 }

// scanMarkMap returns the transaction's scan marks, made on first use.
func (txn *Transaction) scanMarkMap() map[*Item]scanMark {
	if txn.scanMarks == nil {
		txn.scanMarks = make(map[*Item]scanMark)
	}
	return txn.scanMarks
}

// boundScans lets txn's conflict scans pass at most n more items, when n is
// positive.
func (txn *Transaction) boundScans(n int) {
	if n > 0 {
		txn.scanBounded, txn.scanLeft = true, uint32(min(uint64(n), math.MaxUint32))
	}
}
