package crdt

import (
	"cmp"
	"slices"
)

// Item is the fundamental unit of the Yjs CRDT. Every insertion creates
// one Item. The sequence items of a shared type form a doubly-linked list, and
// so do the items of each of its map keys, as in Yjs. Items are never removed —
// deleted items become tombstones (Deleted = true, content replaced by
// ContentDeleted when GC runs).
type Item struct {
	ID          ID
	Origin      *ID   // ID of the left neighbour at insertion time; nil = inserted at start
	OriginRight *ID   // ID of the right neighbour at insertion time; nil = inserted at end
	Left        *Item // current left neighbour in the linked list
	Right       *Item // current right neighbour
	Parent      *abstractType
	// ParentSub is the map key for YMap entries (and XML/Map-typed attributes).
	// nil means "no key" — a sequence element (YArray / YText / XML child).
	// A non-nil pointer to "" is a genuine empty-string key (m.Set("", v)),
	// which Yjs supports and which must be distinguished from nil. (#YMap-wire)
	ParentSub *string
	Content   Content
	Deleted   bool
	// parentID is transient decode state: the ID of the container item when this
	// item's parent is referenced by item-ID (a nested type) but that container
	// has not yet been integrated. It lets integration defer the item until the
	// parent arrives (Yjs pendingStructs parity, review finding C-3) instead of
	// hard-failing the decode. Resolved to Parent during integration. The
	// integrate/apply path never encodes it (Parent is set by then), but the
	// struct-level MergeUpdatesV1/DiffUpdateV1 encode path (which does not
	// integrate) re-emits it as the explicit parent-by-ID so the child is not
	// detached on re-encode. (#140)
	parentID *ID
	// MovedBy points to the winning ContentMove item that has claimed this item
	// as its target. When non-nil, this item is rendered at the ContentMove's
	// position instead of its original linked-list position. Set by integrate()
	// during ContentMove priority arbitration.
	MovedBy *Item
	// redone is transient UndoManager state: when this item's deletion has been
	// undone, it holds the ID of the new item that re-inserted a copy of its
	// content. Undo restores a deletion by re-inserting (so the change
	// propagates to peers), not by flipping Deleted in place; redone tracks the
	// re-insertion to avoid redoing the same item twice and to let neighbour
	// position-tracing follow the chain. Never encoded. (Yjs Item.redone parity.)
	redone *ID
}

// parentSubKey collapses a *string parentSub to a plain string bucket label for
// changed-set tracking (addChanged). Both nil (a sequence element) and a
// pointer-to-"" (a genuine empty-string map key) collapse to "". This is safe
// because the result is only ever a label identifying which observer-event
// bucket is dirty — never an identity. Consumers that resolve a bucket back to
// items (e.g. YMap.computeKeys) re-filter on the actual ParentSub pointer
// (nil vs non-nil and its value), so a nil-keyed sequence element is never
// mistaken for an empty-string-keyed map entry. This holds even on XML
// elements, which legitimately mix keyed attributes (non-nil ParentSub) and
// nil-keyed children in the same type.
func parentSubKey(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// parentSubEqual reports whether two parentSub pointers denote the same key:
// both nil, or both non-nil with equal value.
func parentSubEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// sameList reports whether both items belong to the same type and map key.
func (item *Item) sameList(other *Item) bool {
	return item.Parent == other.Parent && parentSubEqual(item.ParentSub, other.ParentSub)
}

// firstOfKey returns the leftmost item of a map key, or nil if it has none, and
// keeps it in keyStart so that later calls do not walk the key's list again.
func (t *abstractType) firstOfKey(key string) *Item {
	item := t.itemMap[key]
	if item == nil || item.Left == nil {
		return item
	}
	if first, ok := t.keyStart[key]; ok {
		return first
	}
	for item.Left != nil {
		item = item.Left
	}
	t.setFirstOfKey(key, item)
	return item
}

// setFirstOfKey records item as the leftmost item of a map key, which only
// integrate can change since splits and merges keep the left item.
func (t *abstractType) setFirstOfKey(key string, item *Item) {
	if t.keyStart == nil {
		t.keyStart = make(map[string]*Item)
	}
	t.keyStart[key] = item
}

// eachItem calls fn, which may unlink the item it gets, for t's sequence items
// and then for the items of each map key.
func (t *abstractType) eachItem(fn func(*Item)) {
	for item := t.start; item != nil; {
		next := item.Right
		fn(item)
		item = next
	}
	for _, item := range t.itemMap {
		for item != nil {
			next := item.Left
			fn(item)
			item = next
		}
	}
}

// strPtr returns a pointer to a copy of s — used when setting a map key so the
// stored pointer is stable and independent of the caller's variable.
func strPtr(s string) *string { return &s }

// integrate inserts this item into its parent's linked list, or into its key's
// own list when it has a map key, using the YATA conflict-resolution algorithm.
// After integrate returns, Left and Right reflect the item's final position. An
// item whose right origin is a GC struct is stored as an unlinked GC struct
// instead.
//
// offset skips an already integrated prefix when the item's range partially
// overlaps the store, either during decoding or when retrying a parked item.
func (item *Item) integrate(txn *Transaction, offset int) {
	if offset > 0 {
		item.ID.Clock += uint64(offset)
		left := txn.doc.store.getItemCleanEnd(txn, item.ID.Client, item.ID.Clock-1)
		if left != nil && !left.isGCOrphan() && !item.sameList(left) {
			// Two sessions used this client ID and left is in another list, so
			// the suffix keeps the origin of the whole item if that is in this one.
			left = nil
			if item.Origin != nil {
				left = txn.doc.store.getItemCleanEnd(txn, item.Origin.Client, item.Origin.Clock)
			}
			if left == nil || !item.sameList(left) {
				left, item.Origin = nil, nil
			}
		}
		item.Left = left
		if item.Left != nil {
			last := item.Left.ID.Clock + uint64(item.Left.Content.Len()) - 1
			item.Origin = &ID{Client: item.Left.ID.Client, Clock: last}
		}
		item.Content = item.Content.Splice(offset)
		// A suffix whose new origin is a GC struct is a GC struct, as Yjs's
		// getMissing makes an item with a GC origin.
		if item.Left != nil && item.Left.isGCOrphan() {
			item.markGCOrphan()
			txn.doc.store.Append(item)
			txn.doc.store.resolvePendingMoves(txn, item.ID.Client)
			return
		}
	}

	if item.Parent == nil {
		return
	}

	// Resolve the right boundary from OriginRight (Yjs/yrs parity). The
	// conflict-scan loop below terminates on `o != item.Right`, so without
	// this resolution the loop has no upper bound and can place the item
	// past concurrent items that share the same Origin — see issue #65 and
	// the broader OriginRight gaps in #68. Mirrors Yjs JS's
	// `if (this.rightOrigin !== null) this.right = getItemCleanStart(...)`
	// at the top of Item.integrate.
	if item.Right == nil && item.OriginRight != nil {
		right := txn.doc.store.getItemCleanStart(txn, *item.OriginRight)
		// Yjs stores an item whose right origin is a GC struct as a GC struct.
		if right != nil && right.isGCOrphan() {
			item.markGCOrphan()
			txn.doc.store.Append(item)
			txn.doc.store.resolvePendingMoves(txn, item.ID.Client)
			return
		}
		item.Right = right
	}

	// Determine the starting scan position: immediately right of the left origin.
	left := item.Left
	var o, first *Item // first is the list's head, needed only without a left origin
	switch {
	case left != nil:
		o = left.Right
	case item.ParentSub != nil:
		first = item.Parent.firstOfKey(*item.ParentSub)
		o = first
	default:
		first = item.Parent.start
		o = first
	}

	// Fast path: no conflict scanning needed when there are no items between
	// the left origin and the right origin. This is the common case for local
	// inserts at the end of a run and for remote items decoded in clock order.
	if o != nil && o != item.Right {
		// Slow path: conflicting is the set of items in the current conflict
		// group (items with the same left origin as us that we are comparing
		// against). beforeOrigin tracks every item we have scanned past, so we
		// can detect whether a later item's origin lies inside the conflict zone.
		//
		// Both sets are one map of marks that the transaction's scans share and
		// never clear: an item is in beforeOrigin when it holds this scan's
		// mark, and in conflicting when that mark's step is also at or past
		// groupFrom.
		marks := txn.scanMarkMap()
		txn.scanSerial++
		scan, step, groupFrom := txn.scanSerial, uint32(0), uint32(1)

		// Scan right until we hit our right origin (item.Right) or the end.
		scanFrom := txn.scanLeft
		for o != nil && o != item.Right {
			// A bounded apply aborts before its scans pass one item more than
			// the bound, and before this item is linked.
			if txn.scanBounded {
				if txn.scanLeft == 0 {
					// A parked item tried again resolves its neighbours again.
					item.Left, item.Right = nil, nil
					panic(integrateScanBudgetExceeded{left: scanFrom, item: item})
				}
				txn.scanLeft--
			}
			step++
			marks[o] = scanMark{scan: scan, step: step}

			if originIDEquals(item.Origin, o.Origin) {
				// Case 1: o has the same left origin as us — concurrent insert at
				// the same position. Lower ClientID wins (placed to the left).
				if o.ID.Client < item.ID.Client {
					left = o
					// Yjs clears conflictingItems here; the group restarts after o.
					groupFrom = step + 1
				} else if originIDEquals(item.OriginRight, o.OriginRight) {
					// Same left and right origin — truly symmetric; stop.
					break
				}
			} else if o.Origin != nil {
				// Case 2: o has a different left origin. Check whether that
				// origin lies before the conflict zone (beforeOrigin) or within
				// it (conflicting). If inside, o belongs after us — skip it.
				oOriginItem := txn.doc.store.Find(*o.Origin)
				if oOriginItem == nil {
					break
				}
				if mark, seen := marks[oOriginItem]; seen && mark.scan == scan {
					if mark.step < groupFrom {
						left = o
						groupFrom = step + 1
					}
				} else {
					break
				}
			} else {
				break
			}

			o = o.Right
		}
	}

	// Insert item between left and left.Right.
	item.Left = left
	if left == nil && item.ParentSub != nil {
		item.Right = first
		if first != nil {
			item.Parent.setFirstOfKey(*item.ParentSub, item)
		}
	} else if left == nil {
		item.Right = first
		item.Parent.start = item
		// New head — the firstLive memoisation may point past us; reset it
		// so the next cleanup walk picks up the new live item (#86).
		item.Parent.invalidateFirstLiveCache()
	} else {
		item.Right = left.Right
		left.Right = item
		// Inserting a live item immediately after a deleted left neighbour can
		// make it the first live item from t.start (or place it before the
		// cached one) WITHOUT it becoming the list head — so the new-head branch
		// above didn't fire. Invalidate firstLiveCache so firstLiveFromStart
		// re-walks; otherwise deleteRange would start from a stale head and
		// tombstone the wrong indices (#160). O(1); over-invalidation is safe
		// (the cache self-heals on the next forward walk).
		if left.Deleted {
			item.Parent.invalidateFirstLiveCache()
		}
	}
	// Back-pointer: if our right neighbour exists, point it back to us.
	if item.Right != nil {
		item.Right.Left = item
	}

	// Update logical length and maintain the search markers (G1). When the item
	// is appended at the end (item.Right == nil), no previously-cached position
	// shifts, so markers stay valid untouched. For a middle insertion with a
	// known local index (insertHint), updateMarkerChanges shifts every marker at
	// or after the insertion point right by the inserted length while preserving
	// markers before it — so a subsequent nearby lookup still gets a cache hit.
	// For hintless middle insertions (remote applies, where the rendered index
	// is not known here) we conservatively clear all markers.
	// The hint is one-shot for whichever item integrates next: a non-countable
	// insert (ContentMove) must not leave it for a later, unrelated insert.
	hint := item.Parent.insertHint
	item.Parent.insertHint = 0
	if !item.Deleted && item.Content.IsCountable() && item.ParentSub == nil {
		item.Parent.length += item.Content.Len()
		if item.Right != nil {
			if hint > 0 {
				if l := item.Left; l != nil && (l.Deleted || !l.Content.IsCountable()) {
					item.Parent.dropUncountedMarkersAt(hint)
				}
				item.Parent.updateMarkerChanges(hint, item.Content.Len())
			} else {
				item.Parent.clearMarkers()
			}
		}
	}

	// Register in the document store.
	txn.doc.store.Append(item)

	// As Yjs ContentDeleted.integrate does, an item that arrives with deleted
	// content is deleted here, so a move that splits it below keeps every part
	// deleted, and its range joins the delete set after the map block, where Yjs
	// has already deleted a key's previous winner.
	arrivedDeleted := 0
	if _, ok := item.Content.(*ContentDeleted); ok && !item.Deleted {
		item.Deleted = true
		arrivedDeleted = item.Content.Len()
	}

	// #63 — register an embedded subdocument (Content has no integrate hook).
	// This MUST run here, before the ParentSub last-writer-wins block below,
	// which can call item.delete(txn) on THIS item when it integrates
	// non-rightmost (losing YATA arbitration for its map key). item.delete's
	// cancel-in-same-txn logic only cancels a subdoc addition already
	// recorded in txn.subdocsAdded; if registration instead ran after that
	// check (as it previously did, at the tail of this function), the
	// self-delete would find nothing to cancel and route the doc to
	// subdocsRemoved — and the later, now-unguarded tail registration would
	// unconditionally re-add it. That corrupts the OnSubdocs event (the same
	// doc present in both Added and Removed) and, for a same-guid concurrent
	// embed, evicts the live winner from d.subdocs (registry is keyed by
	// guid, not by *Doc). Mirrors Yjs, where content.integrate(transaction,
	// item) runs before the "delete if not the current attribute value"
	// check in Item.integrate.
	if cd, ok := item.Content.(*ContentDoc); ok && cd.Doc != nil {
		shouldLoad := cd.Doc.attachSubdoc(item, txn.doc)
		txn.addSubdocAdded(cd.Doc)
		if shouldLoad {
			txn.addSubdocLoaded(cd.Doc)
		}
	}

	// ContentMove priority arbitration: resolve the target item (splitting if
	// needed so it covers exactly TargetLen elements) and claim it if we are the
	// winning move under moveBeats.
	if cm, ok := item.Content.(*ContentMove); ok && !item.Deleted && cm.Target != nil {
		target := resolveMovedItem(txn, cm.Target, cm.TargetLen)
		if target != nil {
			if !target.isGCOrphan() && moveBeats(item, target.MovedBy) {
				txn.setMovedBy(target, item)
			}
		} else {
			// The target has not been integrated yet — common on a fresh peer
			// applying a merged update, where struct groups are ordered by
			// ClientID so a move whose client sorts before its target's client
			// integrates first. Defer arbitration until the target arrives (in
			// this or a later update); otherwise the move is silently dropped and
			// the array diverges by integration order (#191, move fuzzer seed 16).
			txn.doc.store.addPendingMove(*cm.Target, item)
		}
	}

	// Retry any deferred ContentMove whose target belongs to this item's client:
	// the item we just integrated may be that target (or split into it), letting
	// the move finally claim it. No-op when nothing is pending for this client.
	txn.doc.store.resolvePendingMoves(txn, item.ID.Client)

	// Search-marker invalidation for moves (G5). renderedStep is fully
	// move-aware, so markers CAN accelerate move-containing arrays — but a
	// ContentMove changes rendered positions in a way the insertHint shift
	// above cannot express: it is non-countable (so the length/marker block was
	// skipped for it entirely) yet its arbitration re-renders the target at the
	// destination and blanks the target's original slot. Any cached marker may
	// now report a stale rendered start, so clear them all. Clearing is always
	// safe (a subsequent lookup repopulates via a cold walk) and moves are rare
	// enough that a full clear per move is acceptable. Covers both a fresh move
	// and a re-arbitration that changes which move wins a target.
	if _, ok := item.Content.(*ContentMove); ok && item.Parent != nil {
		item.Parent.clearMarkers()
	}

	// Track ContentString items for end-of-transaction run squashing.
	if _, ok := item.Content.(*ContentString); ok {
		txn.newItems = append(txn.newItems, item)
	}

	// Yjs parity: once any ContentFormat is integrated into this type, mark
	// hasFormatting so subsequent YText.Delete calls know they need to run
	// the contextless cleanup walk. Plain-text types never set this flag,
	// so their deletes skip the walk entirely (#86 final fix).
	if _, ok := item.Content.(*ContentFormat); ok && item.Parent != nil {
		item.Parent.hasFormatting = true
		item.Parent.fmtGen++
		item.Parent.cleanFormatting = true
	}

	// If this item wraps a nested type, set the back-pointer so the type
	// can identify its containing item during update encoding, then flush any
	// operations that were buffered while the type was detached (prelim
	// content — children/attributes/text queued before the subtree was
	// attached to the document). Yjs parity: ContentType.integrate calls
	// type._integrate, which replays _prelimContent/_prelimAttrs/_pending at
	// this exact point. Flushing here — not at buffer time — is what
	// guarantees the wire invariant that a container item's clock is always
	// LOWER than its children's clocks (for the same client). Yjs's
	// Item.getMissing deliberately skips the missing-struct check for
	// same-client parent references, so an update carrying a forward
	// (child-before-parent) reference crashes Y.applyUpdate in findIndexSS;
	// ygo's own decoder parked such items in store.pending forever. Types
	// decoded from remote updates have empty prelim buffers, so this is a
	// no-op on the apply path. (#yxml-wire)
	if ct, ok := item.Content.(*ContentType); ok {
		ct.Type.item = item
		ct.Type.parent = item.Parent
		if ct.Type.doc == nil {
			ct.Type.doc = txn.doc
		}
		if pf, ok := ct.Type.owner.(prelimFlusher); ok {
			pf.flushPrelim(txn)
		}
	}

	// For map-keyed items, maintain last-write-wins semantics. The winner for a
	// key is the RIGHTMOST same-key item in YATA order (Yjs's parent._map value).
	// YATA placement above already orders concurrent same-key writes
	// deterministically by (origin, clientID), so this resolution is independent
	// of arrival order. A key's list keeps its tombstones, so any right neighbour
	// is a more recent value.
	if item.ParentSub != nil {
		key := *item.ParentSub
		if item.Right != nil {
			item.delete(txn)
		} else {
			// We are the rightmost item for this key; delete the previous winner.
			if existing, ok := item.Parent.itemMap[key]; ok && existing != item && !existing.Deleted {
				existing.delete(txn)
			}
			if item.Parent.itemMap == nil {
				item.Parent.itemMap = make(map[string]*Item)
			}
			item.Parent.itemMap[key] = item
		}
	}

	if arrivedDeleted > 0 {
		txn.deleteSet.add(item.ID, arrivedDeleted)
	}

	// Yjs Item.integrate deletes an item whose parent is already deleted: a
	// write into a nested type that a concurrent peer removed is never live.
	if item.Parent != nil && item.Parent.item != nil && item.Parent.item.Deleted && !item.Deleted {
		item.delete(txn)
	}

	if item.Parent != nil {
		txn.addChanged(item.Parent, parentSubKey(item.ParentSub))
	}
}

// lastID is the ID of the item's last clock unit (Yjs item.lastId), the
// origin a successor needs: a merged run's first ID would place it before the
// run's later units.
func (item *Item) lastID() ID {
	id := item.ID
	if n := item.Content.Len(); n > 0 {
		id.Clock += uint64(n) - 1
	}
	return id
}

// delete marks this item as a tombstone. The item stays in the linked list so
// that position references from other items (via Origin) remain valid.
//
// Search-marker invalidation strategy: for remote transactions
// (txn.Local == false) we clear all markers here because the caller doesn't
// know the rendered position of the deleted item. For local transactions the
// caller (deleteRange) performs the precise updateMarkerChanges(index, -len)
// once, after tombstoning the range, so we skip any per-item work here (also
// avoiding O(n²) clears across a multi-item delete). applyToPartial in
// delete_set.go also clears after each remote delete, so a caller-set Local
// cannot leave stale markers.
//
// Cascade: when this item wraps a ContentType (nested YMap/YArray/YText/…),
// every child item is deleted so the delete-set encoded on the wire includes
// the children's clocks. Without this, peers that held the same nested type
// would see inner items as live after the outer container was deleted (Yjs JS
// Item.delete walks content.getContent() identically; yrs Block::delete does
// the same). See #72 vector B1. The cascade visits items depth-first, in the
// order a recursive walk would, but moves between them through parent links
// (nextDeleteItem), so a remotely built tree of any depth deletes without
// growing the goroutine stack.
func (item *Item) delete(txn *Transaction) {
	var values []*Item // live map values still to visit, innermost type last
	for current := item; current != nil; {
		if current.Deleted {
			current = nextDeleteItem(current, item, &values)
			continue
		}

		current.Deleted = true
		if cm, ok := current.Content.(*ContentMove); ok && cm.Target != nil {
			txn.doc.store.moveDeleted(*cm.Target)
		}
		if _, ok := current.Content.(*ContentFormat); ok && current.Parent != nil {
			current.Parent.fmtGen++
		}
		if current.Parent != nil && current.Content.IsCountable() && current.ParentSub == nil {
			current.Parent.length -= current.Content.Len()
			if !txn.Local {
				current.Parent.clearMarkers()
			}
		}
		// Move-related deletes change rendered positions in ways the plain
		// updateMarkerChanges index-shift can't model (G5): tombstoning a
		// ContentMove stops it rendering its target at the destination (the target
		// may re-render at its origin), and tombstoning a moved-away item removes a
		// rendered position at the destination rather than at the item's physical
		// slot. Either way, clear all markers — always safe, and independent of
		// txn.Local since local move-deletes also take this path. ContentMove is
		// non-countable, so the block above never runs for it.
		if current.Parent != nil {
			if cm, ok := current.Content.(*ContentMove); ok {
				current.Parent.clearMarkers()
				rearbitrateMove(txn, current, cm)
			} else if current.MovedBy != nil {
				current.Parent.clearMarkers()
			}
		}
		txn.deleteSet.add(current.ID, current.Content.Len())
		if current.Parent != nil {
			txn.addChanged(current.Parent, parentSubKey(current.ParentSub))
		}

		// #63 — subdocument removal. Cancel an add-in-same-txn; else mark removed.
		// GC does not remove subdocs (matches Yjs ContentDoc: gc is a no-op).
		if cd, ok := current.Content.(*ContentDoc); ok && cd.Doc != nil {
			cd.Doc.detachSubdoc(current)
			if _, added := txn.subdocsAdded[cd.Doc]; added {
				delete(txn.subdocsAdded, cd.Doc)
				delete(txn.subdocsLoaded, cd.Doc)
			} else {
				txn.addSubdocRemoved(cd.Doc)
			}
		}

		if ct, ok := current.Content.(*ContentType); ok && ct.Type != nil {
			// A child an earlier transaction deleted is not in txn's delete
			// set; queue it so its GC struct merges, as Yjs ContentType.delete does.
			for c := ct.Type.start; c != nil; c = c.Right {
				if c.Deleted && c.ID.Clock < txn.beforeState.Clock(c.ID.Client) {
					txn.mergeStructs = append(txn.mergeStructs, c)
				}
			}
			// Only a key's last item can be live. Values are visited in ID
			// order, since a Go map has no order of its own.
			queued := len(values)
			for _, c := range ct.Type.itemMap {
				if !c.Deleted {
					values = append(values, c)
				} else if c.ID.Clock < txn.beforeState.Clock(c.ID.Client) {
					txn.mergeStructs = append(txn.mergeStructs, c)
				}
			}
			slices.SortFunc(values[queued:], func(a, b *Item) int {
				return cmp.Or(cmp.Compare(b.ID.Client, a.ID.Client), cmp.Compare(b.ID.Clock, a.ID.Clock))
			})
			child := ct.Type.start
			for child != nil && child.Deleted {
				child = child.Right
			}
			if child == nil {
				child = popValue(&values, ct.Type)
			}
			if child != nil {
				current = child
				continue
			}
		}
		current = nextDeleteItem(current, item, &values)
	}
}

// popValue takes the next queued map value of t, or returns nil if t has none
// left.
func popValue(values *[]*Item, t *abstractType) *Item {
	n := len(*values)
	if n == 0 || (*values)[n-1].Parent != t {
		return nil
	}
	value := (*values)[n-1]
	*values = (*values)[:n-1]
	return value
}

// nextDeleteItem returns the item after current in root's depth-first cascade:
// the next live sibling of current or of its nearest ancestor below root, then
// the next of that type's queued map values, or nil once the walk is back at
// root.
func nextDeleteItem(current, root *Item, values *[]*Item) *Item {
	for current != root {
		for sibling := current.Right; sibling != nil; sibling = sibling.Right {
			if !sibling.Deleted {
				return sibling
			}
		}
		if value := popValue(values, current.Parent); value != nil {
			return value
		}
		if current.Parent == nil || current.Parent.item == nil {
			return nil
		}
		current = current.Parent.item
	}
	return nil
}

// splitItem splits item at offset, returning the new right half.
// item.Content is mutated to hold [0, offset); the returned item holds [offset, end).
// Both halves are registered in the store. The linked-list pointers are updated.
func splitItem(txn *Transaction, item *Item, offset int) *Item {
	rightContent := item.Content.Splice(offset) // mutates item.Content → [0, offset)
	right := &Item{
		ID:          ID{Client: item.ID.Client, Clock: item.ID.Clock + uint64(offset)},
		Origin:      &ID{Client: item.ID.Client, Clock: item.ID.Clock + uint64(offset) - 1},
		OriginRight: item.OriginRight,
		Left:        item,
		Right:       item.Right,
		Parent:      item.Parent,
		ParentSub:   item.ParentSub,
		Content:     rightContent,
		Deleted:     item.Deleted,
	}
	if item.redone != nil {
		right.redone = &ID{Client: item.redone.Client, Clock: item.redone.Clock + uint64(offset)}
	}
	if right.Right != nil {
		right.Right.Left = right
	}
	item.Right = right
	txn.doc.store.insertItem(right)
	// A key's entry is its rightmost unit, so Set's origin stays the run's end.
	if item.ParentSub != nil && item.Parent != nil && item.Parent.itemMap[*item.ParentSub] == item {
		item.Parent.itemMap[*item.ParentSub] = right
	}
	// A split does not move any rendered position — the two halves occupy exactly
	// the range the original item did, and a marker pointing at the original
	// (now-left) half keeps a correct rendered start (renderedStep recomputes its
	// shortened length on the fly). So finer maintenance is unnecessary here; we
	// nonetheless clear all markers, conservatively, because a split is a
	// structural rewrite and clearing is always safe (correctness over reuse; a
	// future task may relax this to a no-op). Clearing here also means the
	// deleteRange updateMarkerChanges below operates on an empty set whenever a
	// boundary split occurred — still correct.
	if item.Parent != nil {
		item.Parent.clearMarkers()
	}
	// Track the right half so mergeTxnStructs can reverse the split at
	// transaction commit if no item ends up inserted between the two halves.
	// txn is guaranteed non-nil here (insertItem above would have panicked).
	txn.mergeStructs = append(txn.mergeStructs, right)
	return right
}

// mergeable reports whether right, the next struct of left's client, can
// merge into left so the two encode as one struct, under Yjs's Item.mergeWith
// and GC.mergeWith rules plus an equal MovedBy, which Yjs does not have.
func (left *Item) mergeable(right *Item) bool {
	if leftGC, rightGC := left.isGCOrphan(), right.isGCOrphan(); leftGC || rightGC {
		lc, lok := left.Content.(*ContentDeleted)
		rc, rok := right.Content.(*ContentDeleted)
		return leftGC && rightGC && lok && rok && lc.joins(rc)
	}
	if left.Right != right || left.Deleted != right.Deleted || left.MovedBy != right.MovedBy ||
		left.redone != nil || right.redone != nil || // a merged struct would give one redone link to all its units
		right.Origin == nil || *right.Origin != left.lastID() ||
		!originIDEquals(left.OriginRight, right.OriginRight) {
		return false
	}
	var ok bool
	switch lc := left.Content.(type) {
	case *ContentString:
		_, ok = right.Content.(*ContentString)
	case *ContentAny:
		_, ok = right.Content.(*ContentAny)
	case *ContentJSON:
		_, ok = right.Content.(*ContentJSON)
	case *ContentDeleted:
		var rc *ContentDeleted
		rc, ok = right.Content.(*ContentDeleted)
		ok = ok && lc.joins(rc)
	}
	// Embeds, formats, types, binaries, docs and moves never merge.
	return ok
}

// absorb merges right into left; left.mergeable(right) must hold. The caller
// removes right from the store.
func (left *Item) absorb(right *Item) {
	// A marker on right now names left, whose start is left's length earlier.
	// left keeps one marker, so a merged run does not fill the cache.
	if t := left.Parent; t != nil {
		_, n, _ := t.renderedStep(left)
		marked := false
		for i := 0; i < len(t.markers); i++ {
			m := &t.markers[i]
			if m.item == right {
				m.item = left
				m.index -= n
			} else if m.item != left {
				continue
			}
			if marked {
				t.markers = slices.Delete(t.markers, i, i+1)
				i--
			}
			marked = true
		}
	}
	switch lc := left.Content.(type) {
	case *ContentString:
		lc.append(right.Content.(*ContentString))
	case *ContentAny:
		lc.Vals = append(lc.Vals, right.Content.(*ContentAny).Vals...)
	case *ContentJSON:
		lc.Vals = append(lc.Vals, right.Content.(*ContentJSON).Vals...)
	case *ContentDeleted:
		lc.length += right.Content.Len()
	}
	// A key's entry is its rightmost unit, which is now in left.
	if right.ParentSub != nil && right.Parent != nil && right.Parent.itemMap[*right.ParentSub] == right {
		right.Parent.itemMap[*right.ParentSub] = left
	}
	left.Right = right.Right
	if right.Right != nil {
		right.Right.Left = left
	}
}

// originIDEquals compares two nullable ID pointers.
func originIDEquals(a, b *ID) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Client == b.Client && a.Clock == b.Clock
}

// setMovedBy reassigns target's winning move, remembering the pre-transaction
// winner the first time so computeDelta can tell where the target rendered.
func (txn *Transaction) setMovedBy(target, move *Item) {
	if _, seen := txn.movedBefore[target]; !seen {
		if txn.movedBefore == nil {
			txn.movedBefore = make(map[*Item]*Item)
		}
		txn.movedBefore[target] = target.MovedBy
	}
	target.MovedBy = move
}

// rearbitrateMove releases a target whose winning move was just tombstoned and
// queues it for rearbitrateMoves at commit. Without this the target kept
// MovedBy pointing at a dead move: still counted in length, rendered nowhere.
func rearbitrateMove(txn *Transaction, move *Item, cm *ContentMove) {
	if cm.Target == nil {
		return
	}
	target := txn.doc.store.Find(*cm.Target)
	if target == nil || target.MovedBy != move {
		return
	}
	txn.setMovedBy(target, nil)
	if txn.rearbitrate == nil {
		txn.rearbitrate = make(map[*abstractType]map[*Item]struct{})
	}
	set := txn.rearbitrate[move.Parent]
	if set == nil {
		set = make(map[*Item]struct{})
		txn.rearbitrate[move.Parent] = set
	}
	set[target] = struct{}{}
}

// moveBeats reports whether move m takes its target from the current winner
// w: the lowest ClientID wins, and within one client the latest move. This is
// a total order over live moves, so every peer picks the same winner.
func moveBeats(m, w *Item) bool {
	if w == nil {
		return true
	}
	if m.ID.Client != w.ID.Client {
		return m.ID.Client < w.ID.Client
	}
	return m.ID.Clock > w.ID.Clock
}

// rearbitrateMoves hands each queued target to its next live move by
// moveBeats, or back to its origin when none remains. One pass per parent
// keeps a delete of many winning moves linear rather than one list scan per
// move; a deleted parent (a cascade) renders nothing, so it is skipped.
func rearbitrateMoves(txn *Transaction) {
	for parent, targets := range txn.rearbitrate {
		if pi := parent.item; pi != nil && pi.Deleted {
			continue
		}
		for target := range targets {
			txn.setMovedBy(target, nil)
		}
		for it := parent.start; it != nil; it = it.Right {
			c, ok := it.Content.(*ContentMove)
			if !ok || it.Deleted || c.Target == nil {
				continue
			}
			target := txn.doc.store.Find(*c.Target)
			if _, queued := targets[target]; !queued {
				continue
			}
			if moveBeats(it, target.MovedBy) {
				txn.setMovedBy(target, it)
			}
		}
		parent.clearMarkers()
	}
}

// resolveMovedItem finds the item at targetID and ensures it covers exactly
// targetLen clock units starting at targetID.Clock. When the item is part of
// a larger multi-value ContentAny (common when a delta update arrives without
// the local splits a sender performed during Move()), it is split at the exact
// boundaries; a GC struct is returned whole. Returns nil when no item contains
// targetID.
func resolveMovedItem(txn *Transaction, targetID *ID, targetLen int) *Item {
	store := txn.doc.store
	si := store.getItemCleanStart(txn, *targetID)
	if si == nil {
		return nil
	}
	if targetLen > 0 && si.Content.Len() > targetLen {
		store.getItemCleanEnd(txn, si.ID.Client, si.ID.Clock+uint64(targetLen)-1)
	}
	return si
}
