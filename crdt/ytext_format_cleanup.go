package crdt

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"sort"

	"github.com/reearth/ygo/encoding"
)

// cleanupTestHook, when set by a test, runs after every cleanup's deletions.
var cleanupTestHook func()

// needsFormattingCleanup reports whether a committed remote transaction
// changed a text with cleanFormatting set that is not in cleanupSkipped,
// which is when Yjs's YText observer sets _needFormattingCleanup; a root
// placeholder has no such observer.
func needsFormattingCleanup(txn *Transaction) bool {
	if txn.Local {
		return false
	}
	for t := range txn.changed {
		if _, raw := t.owner.(*rawType); raw {
			continue
		}
		if _, skipped := txn.cleanupSkipped[t]; t.cleanFormatting && !skipped {
			return true
		}
	}
	return false
}

// skipCleanup leaves t out of txn's format cleanup decision.
func (txn *Transaction) skipCleanup(t *abstractType) {
	if txn.cleanupSkipped == nil {
		txn.cleanupSkipped = make(map[*abstractType]struct{}, 1)
	}
	txn.cleanupSkipped[t] = struct{}{}
}

// changedText reports whether txn changed a text, which an observer could
// still give its first marker.
func changedText(txn *Transaction) bool {
	for t := range txn.changed {
		switch t.owner.(type) {
		case *YText, *YXmlText:
			return true
		}
	}
	return false
}

// cleanupDecision is whether a remote transaction gets its format cleanup.
type cleanupDecision uint8

const (
	cleanupNone cleanupDecision = iota
	// cleanupRun runs the cleanup once the transaction's observers have fired.
	cleanupRun
	// cleanupAfterTypeObservers decides once the type observers have run.
	cleanupAfterTypeObservers
)

// decideFormattingCleanup decides whether the remote transaction txn gets its
// format cleanup, once its type observers have run.
func (d *Doc) decideFormattingCleanup(txn *Transaction) {
	d.mu.Lock()
	defer d.mu.Unlock()
	txn.cleanup = cleanupNone
	if needsFormattingCleanup(txn) {
		txn.cleanup = cleanupRun
	}
}

// afterRemoteObservers finishes a remote transaction once its observers have
// fired: it runs the format cleanup and fires the cleanup's observers. A
// panicking cleanup still emits what it deleted, then re-panics.
func (d *Doc) afterRemoteObservers(remote *Transaction) {
	defer func() { remote.deletedFormats = nil }()
	if remote.cleanup != cleanupRun {
		return
	}
	var phase2 func([]byte)
	var update []byte
	var panicked any
	func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		defer func() {
			if p := recover(); p != nil {
				panicked = p
			}
		}()
		phase2, update, panicked = d.formattingCleanupLocked(remote)
	}()
	if phase2 != nil {
		phase2(update)
	}
	if panicked != nil {
		panic(panicked)
	}
}

// prepareRemoteCleanup decides, for a committing remote transaction txn,
// whether afterRemoteObservers must run its format cleanup, and if so records
// what the cleanup needs before the GC. Yjs cleans up the format markers a
// remote change left redundant after the change's observers, in a follow-up
// local transaction; a type observer may give a text its first marker, or
// panic, so with type observers to fire the decision waits for them. Caller
// must hold d.mu, after buildPhase2.
func (d *Doc) prepareRemoteCleanup(txn *Transaction) bool {
	if txn.Local || d.noFormatCleanup {
		return false
	}
	if txn.typeObserved && changedText(txn) {
		txn.cleanup = cleanupAfterTypeObservers
	} else if needsFormattingCleanup(txn) {
		txn.cleanup = cleanupRun
	} else {
		return false
	}
	recordDeletedFormats(txn)
	return true
}

// formattingCleanupLocked runs Yjs's cleanupYTextAfterTransaction for the
// remote transaction remote in a new local transaction with a nil origin, as
// Yjs does, and returns that transaction's observer phase, the update its
// OnUpdate observers receive, and any panic the cleanup raised. A cleanup that
// deleted nothing fires only the after-transaction observers, as Yjs emits no
// update without content. Like a panicking Transact, a panicking cleanup still
// emits the deletions it made.
func (d *Doc) formattingCleanupLocked(remote *Transaction) (phase2 func([]byte), update []byte, panicked any) {
	txn := &Transaction{
		doc:            d,
		Local:          true,
		deleteSet:      newOrderedDeleteSet(),
		beforeState:    d.store.StateVector(),
		appendedBefore: d.store.appended,
		changed:        make(map[*abstractType]changedType, 1),
		ctx:            context.Background(),
	}
	func() {
		defer func() { panicked = recover() }()
		cleanupYTextAfterTransaction(remote, txn)
		if cleanupTestHook != nil {
			cleanupTestHook()
		}
	}()
	txn.afterState = d.store.StateVector()
	txn.done = true
	if len(txn.changed) == 0 {
		return afterTxnPhase(d, txn), nil, panicked
	}
	var firePanic any
	phase2, update, _, firePanic = commitLocked(d, txn, panicked != nil)
	if panicked == nil {
		panicked = firePanic
	}
	return phase2, update, panicked
}

// afterTxnPhase fires only d's after-transaction observers for txn. It takes
// an update, like buildPhase2's phase, and ignores it.
func afterTxnPhase(d *Doc, txn *Transaction) func([]byte) {
	if len(d.onAfterTxn) == 0 {
		return nil
	}
	fns := make([]func(*Transaction), len(d.onAfterTxn))
	for i, s := range d.onAfterTxn {
		fns[i] = s.fn
	}
	return func([]byte) { callAll(fns, func(fn func(*Transaction)) { fn(txn) }) }
}

// cleanupYTextAfterTransaction deletes the format markers remote left
// redundant, in txn. Mirrors Yjs cleanupYTextAfterTransaction: a text that
// gained a live marker gets the full cleanup, any other formatted text the
// contextless cleanup around each deleted item.
func cleanupYTextAfterTransaction(remote, txn *Transaction) {
	store := txn.doc.store
	var full []*abstractType
	needFull := map[*abstractType]bool{}
	addFull := func(t *abstractType) {
		if !needFull[t] {
			needFull[t] = true
			full = append(full, t)
		}
	}
	for _, client := range sortedStateClients(remote.afterState) {
		before, after := remote.beforeState.Clock(client), remote.afterState.Clock(client)
		storeRange(store, client, before, after, func(it *Item) {
			if !it.Deleted && isContentFormat(it) && it.Parent != nil {
				addFull(it.Parent)
			}
		})
	}
	// Visit deletions as Yjs does: clients in first-deletion order, each
	// client's ranges sorted and merged. The GC has replaced the deleted
	// content since, so a deleted format marker is known from the record taken
	// before it. Each gap is cleaned once: cleaning it again from another of
	// its items deletes nothing.
	cleaned := map[*Item]bool{}
	sorted := cloneDeleteSet(remote.deleteSet)
	for _, client := range sorted.order {
		for _, r := range sorted.clients[client] {
			storeRange(store, client, r.Clock, r.Clock+r.Len, func(it *Item) {
				p := it.Parent
				if p == nil || !p.cleanFormatting || needFull[p] {
					return
				}
				// it may hold several deleted items since a merge; Yjs visits
				// each, so text before the first marker still gets its gap cleaned.
				lo := max(it.ID.Clock, r.Clock)
				hi := min(it.ID.Clock+uint64(it.Content.Len()), r.Clock+r.Len)
				f, format := firstDeletedFormat(remote, client, lo, hi)
				if (!format || f > lo) && !cleaned[it] {
					cleanupContextlessFormattingGap(txn, it, cleaned)
				}
				if format {
					addFull(p)
				}
			})
		}
	}
	for _, t := range full {
		cleanupYTextFormatting(txn, t)
	}
}

// recordDeletedFormats records, before the GC replaces their content, the
// clocks of the format markers remote deleted, sorted per client.
func recordDeletedFormats(remote *Transaction) {
	store := remote.doc.store
	for client, ranges := range remote.deleteSet.clients {
		for _, r := range ranges {
			storeRange(store, client, r.Clock, r.Clock+r.Len, func(it *Item) {
				if isContentFormat(it) {
					if remote.deletedFormats == nil {
						remote.deletedFormats = make(map[ClientID][]uint64)
					}
					remote.deletedFormats[client] = append(remote.deletedFormats[client], it.ID.Clock)
				}
			})
		}
	}
	for _, clocks := range remote.deletedFormats {
		slices.Sort(clocks)
	}
}

// firstDeletedFormat returns the lowest clock in [lo, hi) of a format marker
// of client that remote deleted.
func firstDeletedFormat(remote *Transaction, client ClientID, lo, hi uint64) (uint64, bool) {
	clocks := remote.deletedFormats[client]
	i, _ := slices.BinarySearch(clocks, lo)
	if i < len(clocks) && clocks[i] < hi {
		return clocks[i], true
	}
	return 0, false
}

func sortedStateClients(sv StateVector) []ClientID {
	out := make([]ClientID, 0, len(sv))
	for c := range sv {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// storeRange calls fn for every stored item of client overlapping clocks
// [from, to).
func storeRange(store *StructStore, client ClientID, from, to uint64, fn func(*Item)) {
	if from >= to {
		return // an empty range, as Yjs's afterClock === clock skip
	}
	items := store.clients[client]
	i := sort.Search(len(items), func(i int) bool { return items[i].ID.Clock > from }) - 1
	if i < 0 {
		i = 0
	}
	for ; i < len(items) && items[i].ID.Clock < to; i++ {
		if it := items[i]; it.ID.Clock+uint64(it.Content.Len()) > from {
			fn(it)
		}
	}
}

// cleanupContextlessFormattingGap keeps only the last live marker per key in
// the run of deleted and non-countable items around item, adding the run's
// items to cleaned. Mirrors Yjs.
func cleanupContextlessFormattingGap(txn *Transaction, item *Item, cleaned map[*Item]bool) {
	for item != nil && item.Right != nil && (item.Right.Deleted || !item.Right.Content.IsCountable()) {
		item = item.Right
	}
	seen := map[string]bool{}
	for item != nil && (item.Deleted || !item.Content.IsCountable()) {
		cleaned[item] = true
		if cf, ok := item.Content.(*ContentFormat); ok && !item.Deleted {
			if seen[cf.Key] {
				item.delete(txn)
			} else {
				seen[cf.Key] = true
			}
		}
		item = item.Left
	}
}

// cleanupYTextFormatting is Yjs's cleanupYTextFormatting: it runs
// cleanupFormattingGap from each live content item, which in Yjs only ever
// cleans the markers before the first one.
func cleanupYTextFormatting(txn *Transaction, t *abstractType) {
	start := t.start
	startAttrs := fmtAttrs{}
	cur := fmtAttrs{}
	for end := t.start; end != nil; end = end.Right {
		if end.Deleted {
			continue
		}
		if cf, ok := end.Content.(*ContentFormat); ok {
			cur.update(cf)
			continue
		}
		cleanupFormattingGap(txn, start, end, startAttrs, cur, nil)
		startAttrs = maps.Clone(cur)
		start = end
	}
}

// cleanupDeleteGap runs cleanupFormattingGap for a local delete whose range
// began at start and whose cursor stopped before curr, as Yjs's deleteText
// does, and updates a non-nil cur, the cursor's attributes, as Yjs does.
// firstLive is the text's first live item before the delete.
func cleanupDeleteGap(txn *Transaction, start, curr, firstLive *Item, cur *attrState) {
	// Both maps stay on the stack for the usual few keys.
	startAttrs, curAttrs := fmtAttrs{}, fmtAttrs{}
	if !gapStartAttrs(start, firstLive, startAttrs) {
		return
	}
	// curAttrs only steers the updates to cur.
	if cur != nil {
		maps.Copy(curAttrs, startAttrs)
		for it := start; it != curr; it = it.Right {
			if cf, ok := it.Content.(*ContentFormat); ok && !it.Deleted {
				curAttrs.update(cf)
			}
		}
	}
	cleanupFormattingGap(txn, start, curr, startAttrs, curAttrs, cur)
}

// gapStartAttrs fills attrs, which must be empty, with the attributes in
// effect before start for the keys of the live markers between start and the
// next live content item, each as the nearest live marker of its key left of
// start, or nil (absent), and reports whether the gap holds a live marker;
// only those keys are needed, since cleanupFormattingGap compares no other.
// The walk left stops at firstLive, the text's first live item.
func gapStartAttrs(start, firstLive *Item, attrs fmtAttrs) bool {
	pending := 0
	for it := start; it != nil && (it.Deleted || !it.Content.IsCountable()); it = it.Right {
		if cf, isFmt := it.Content.(*ContentFormat); isFmt && !it.Deleted {
			if _, seen := attrs[cf.Key]; !seen {
				attrs[cf.Key] = nil
				pending++
			}
		}
	}
	found := pending > 0
	if start == firstLive {
		pending = 0
	}
	for it := start.Left; it != nil && pending > 0; it = it.Left {
		if cf, isFmt := it.Content.(*ContentFormat); isFmt && !it.Deleted {
			if v, seen := attrs[cf.Key]; seen && v == nil {
				pending--
				if cf.Val == nil {
					delete(attrs, cf.Key)
				} else {
					attrs[cf.Key] = cf
				}
			}
		}
		if it == firstLive {
			break
		}
	}
	return found
}

// fmtAttrs maps each attribute to the marker that set it, so values keep
// the identity Yjs's === sees.
type fmtAttrs map[string]*ContentFormat

func (a fmtAttrs) update(cf *ContentFormat) {
	if cf.Val == nil {
		delete(a, cf.Key)
	} else {
		a[cf.Key] = cf
	}
}

// cleanupFormattingGap deletes the markers between start and the next live
// content item that are overwritten within the gap or restate startAttrs,
// adjusting curAttrs for markers before curr. A non-nil cur gets the same
// changes, in the order Yjs's Map takes them. Mirrors Yjs.
func cleanupFormattingGap(txn *Transaction, start, curr *Item, startAttrs, curAttrs fmtAttrs, cur *attrState) {
	end := start
	endFormats := map[string]*ContentFormat{}
	for end != nil && (!end.Content.IsCountable() || end.Deleted) {
		if cf, ok := end.Content.(*ContentFormat); ok && !end.Deleted {
			endFormats[cf.Key] = cf
		}
		end = end.Right
	}
	reachedCurr := false
	for ; start != end; start = start.Right {
		if curr == start {
			reachedCurr = true
		}
		cf, ok := start.Content.(*ContentFormat)
		if !ok || start.Deleted {
			continue
		}
		startCF := startAttrs[cf.Key]
		if endFormats[cf.Key] != cf || jsIdentical(startCF, cf) {
			start.delete(txn)
			if !reachedCurr && jsIdentical(curAttrs[cf.Key], cf) && !jsIdentical(startCF, cf) {
				if startCF == nil {
					delete(curAttrs, cf.Key)
					if cur != nil {
						cur.del(cf.Key)
					}
				} else {
					curAttrs[cf.Key] = startCF
					if cur != nil {
						cur.set(cf.Key, startCF.Val)
					}
				}
			}
		}
		if !reachedCurr && !start.Deleted {
			curAttrs.update(cf)
			if cur != nil {
				cur.apply(cf)
			}
		}
	}
}

// jsIdentical is JavaScript's === on two markers' values, a nil marker
// standing for an absent attribute (null). Scalars compare by value. A map or
// slice is one JavaScript object: a marker made from another marker's value
// shares it, as in Yjs, while each decoded marker holds its own. A slice with
// no capacity has no identity to compare, so it is identical only to itself.
func jsIdentical(a, b *ContentFormat) bool {
	if a == b {
		return true
	}
	var av, bv any
	if a != nil {
		av = a.Val
	}
	if b != nil {
		bv = b.Val
	}
	return jsStrictEqual(av, bv)
}

// jsStrictEqual is JavaScript's === on two attribute values, nil standing for
// an absent attribute (null). Scalars compare by value, every numeric Go type
// being one JavaScript number. A map or slice is one JavaScript object, so it
// is equal only to itself — except a slice with no capacity, which has no
// address to compare and so is equal to nothing, itself included.
func jsStrictEqual(av, bv any) bool {
	if av == nil || bv == nil {
		return av == nil && bv == nil
	}
	_, aBig := av.(encoding.BigInt)
	_, bBig := bv.(encoding.BigInt)
	if aBig || bBig {
		return av == bv
	}
	va, vb := reflect.ValueOf(av), reflect.ValueOf(bv)
	if fa, ok := jsNumber(va); ok {
		fb, ok := jsNumber(vb)
		return ok && fa == fb
	}
	if va.Type() != vb.Type() {
		return false
	}
	switch va.Kind() {
	case reflect.String, reflect.Bool:
		return av == bv
	case reflect.Map:
		return va.Pointer() == vb.Pointer()
	case reflect.Slice:
		return va.Cap() > 0 && va.Len() == vb.Len() && va.Pointer() == vb.Pointer()
	}
	return false
}

func jsNumber(v reflect.Value) (float64, bool) {
	switch {
	case v.CanInt():
		return float64(v.Int()), true
	case v.CanUint():
		return float64(v.Uint()), true
	case v.CanFloat():
		return v.Float(), true
	}
	return 0, false
}
