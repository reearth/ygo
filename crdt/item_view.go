package crdt

import "unicode/utf8"

// ItemView is a read-only copy of an item. ID and Length describe the item as
// stored when the view was taken; splits, merges and GC can change them later.
// Values inside Content are shared and must not be mutated.
type ItemView struct {
	ID          ID
	Length      uint64
	Origin      *ID
	OriginRight *ID
	// Left is the last ID of the item now on the left, Right the first ID of
	// the item now on the right; nil at the edges and in views from
	// [Doc.ItemsFromUpdateV1]. The neighbours of a keyed entry are the earlier
	// and later values of its key, those of a sequence item never a keyed entry.
	Left  *ID
	Right *ID
	// ParentKnown is false when the parent could not be resolved, or was
	// garbage-collected. ParentName, ParentID and ParentSub then mean nothing.
	ParentKnown bool
	// ParentName is the root type name when ParentID is nil.
	ParentName string
	// ParentID is the container item of a nested parent.
	ParentID  *ID
	ParentSub *string
	Deleted   bool
	Content   Content
}

func newItemView(item *Item, content Content) ItemView {
	_, isTombstone := item.Content.(*ContentDeleted)
	v := ItemView{
		ID:      item.ID,
		Length:  uint64(item.Content.Len()),
		Deleted: item.Deleted || isTombstone,
		Content: content,
	}
	if item.Origin != nil {
		id := *item.Origin
		v.Origin = &id
	}
	if item.OriginRight != nil {
		id := *item.OriginRight
		v.OriginRight = &id
	}
	if l := item.Left; l != nil {
		id := ID{Client: l.ID.Client, Clock: l.ID.Clock + uint64(l.Content.Len()) - 1}
		v.Left = &id
	}
	if r := item.Right; r != nil {
		id := r.ID
		v.Right = &id
	}
	if item.ParentSub != nil {
		s := *item.ParentSub
		v.ParentSub = &s
	}
	v.setParent(item)
	return v
}

// setParent sets v's parent to the one src carries, if any.
func (v *ItemView) setParent(src *Item) {
	switch {
	case src.Parent != nil && src.Parent.item != nil:
		id := src.Parent.item.ID
		v.ParentID = &id
	case src.Parent != nil:
		v.ParentName = src.Parent.name
	case src.parentID != nil:
		id := *src.parentID
		v.ParentID = &id
	default:
		return
	}
	v.ParentKnown = true
}

// ItemsFromUpdateV1 decodes the items and delete set of a V1 update without
// applying it. Items are ordered by client, then clock. GC'd ranges come back
// as Deleted items holding ContentDeleted.
//
// Most items name no parent on the wire and inherit it from an origin, which
// is looked up in d first, as applying the update to d would, then in the
// update. An origin found in neither leaves ParentKnown false.
//
// A caller deciding whether to apply the update to d must also know that:
//   - nothing may change d between this call and the apply;
//   - ranges d already holds are reported, with whatever parent the update
//     claims for them, but applying skips them;
//   - applying may also integrate structs parked in d by an earlier update,
//     which are not reported here, so check each update when it arrives, and
//     refuse one with an unknown parent;
//   - deleting a container deletes its children, which are not listed;
//   - an item whose origin or parent d has garbage-collected is reported live,
//     but is stored as deleted.
//
// Must not be called from inside a Transact callback.
func (d *Doc) ItemsFromUpdateV1(update []byte) ([]ItemView, DeleteSet, error) {
	perClient, ds, err := buildMergeStore([][]byte{update}, decodeStructsV1)
	if err != nil {
		return nil, DeleteSet{}, err
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	store := &StructStore{clients: perClient}
	resolved := map[*Item]*Item{}
	var out []ItemView
	for _, c := range clientsSorted(perClient) {
		ranges := ds.clients[c]
		ri := 0
		for _, item := range perClient[c] {
			v := newItemView(item, item.Content)
			if !v.ParentKnown {
				if src := parentSource(d.store, store, item, resolved); src != nil {
					v.setParent(src)
					if v.ParentSub == nil && src.ParentSub != nil {
						s := *src.ParentSub
						v.ParentSub = &s
					}
				}
			}
			pieces, next := splitAtDeletes(item, v, ranges, ri)
			out = append(out, pieces...)
			ri = next
		}
	}
	return out, ds, nil
}

// splitAtDeletes splits item at delete-range boundaries so each view is wholly
// live or wholly deleted, as integration would leave it. ranges for one client
// are sorted and non-overlapping, so a cursor walks them once per client.
func splitAtDeletes(item *Item, base ItemView, ranges []DeleteRange, ri int) ([]ItemView, int) {
	start, end := item.ID.Clock, item.ID.Clock+base.Length
	for ri < len(ranges) && (ranges[ri].Len == 0 || ranges[ri].Clock+ranges[ri].Len <= start) {
		ri++
	}
	var cuts []uint64
	for i := ri; i < len(ranges) && ranges[i].Clock < end; i++ {
		r := ranges[i]
		if r.Len == 0 {
			continue
		}
		if r.Clock > start {
			cuts = append(cuts, r.Clock)
		}
		if stop := r.Clock + r.Len; stop < end {
			cuts = append(cuts, stop)
		}
	}
	if len(cuts) == 0 {
		if ri < len(ranges) && ranges[ri].Len > 0 && ranges[ri].Clock <= start && start < ranges[ri].Clock+ranges[ri].Len {
			base.Deleted = true
		}
		return []ItemView{base}, ri
	}
	cuts = append([]uint64{start}, cuts...)
	cuts = append(cuts, end)
	out := make([]ItemView, 0, len(cuts)-1)
	rem := base.Content.Copy()
	var vals []any
	var strs []string
	switch c := rem.(type) {
	case *ContentString:
		strs = splitStringAt(c.Str, cuts)
	case *ContentAny:
		vals = c.Vals
	case *ContentJSON:
		vals = c.Vals
	}
	for i := 0; i+1 < len(cuts); i++ {
		for ri < len(ranges) && (ranges[ri].Len == 0 || ranges[ri].Clock+ranges[ri].Len <= cuts[i]) {
			ri++
		}
		piece := base
		piece.ID.Clock = cuts[i]
		piece.Length = cuts[i+1] - cuts[i]
		if ri < len(ranges) && ranges[ri].Len > 0 && ranges[ri].Clock <= cuts[i] && cuts[i] < ranges[ri].Clock+ranges[ri].Len {
			piece.Deleted = true
		}
		if i > 0 {
			piece.Origin = &ID{Client: item.ID.Client, Clock: cuts[i] - 1}
		}
		if strs != nil {
			piece.Content = NewContentString(strs[i])
		} else if vals != nil {
			lo := int(cuts[i] - start)
			hi := lo + int(piece.Length)
			switch rem.(type) {
			case *ContentAny:
				piece.Content = &ContentAny{Vals: vals[lo:hi:hi]}
			case *ContentJSON:
				piece.Content = &ContentJSON{Vals: vals[lo:hi:hi]}
			}
		} else if i+2 < len(cuts) {
			suffix := rem.Splice(int(piece.Length))
			piece.Content = rem
			rem = suffix
		} else {
			piece.Content = rem
		}
		out = append(out, piece)
	}
	return out, ri
}

// splitStringAt cuts s at each clock in cuts, whose first and last are its start
// and end, in UTF-16 units. A cut inside a surrogate pair puts U+FFFD on both
// sides, as splitUTF16 does, but copies only that piece, never the rest of s.
func splitStringAt(s string, cuts []uint64) []string {
	out := make([]string, 0, len(cuts)-1)
	next, from, prefix := 1, 0, ""
	pos := cuts[0]
	for i, r := range s {
		if next < len(cuts)-1 && pos == cuts[next] {
			out = append(out, prefix+s[from:i])
			next, from, prefix = next+1, i, ""
		}
		if r <= 0xFFFF {
			pos++
			continue
		}
		if next < len(cuts)-1 && pos+1 == cuts[next] {
			out = append(out, prefix+s[from:i]+replacementChar)
			next, from, prefix = next+1, i+utf8.RuneLen(r), replacementChar
		}
		pos += 2
	}
	return append(out, prefix+s[from:])
}

// parentSource follows item's origin chain to the item that carries its parent:
// a named root type or a nested container's ID. Results, including misses, are
// cached in memo for every item walked, and a chain that revisits an item ends.
func parentSource(known, store *StructStore, item *Item, memo map[*Item]*Item) *Item {
	var chain []*Item
	seen := map[*Item]bool{}
	var src *Item
	for it := item; it != nil; it = originParentRef(known, store, it) {
		if s, ok := memo[it]; ok {
			src = s
			break
		}
		if it.Parent != nil || it.parentID != nil {
			src = it
			break
		}
		if seen[it] {
			break
		}
		seen[it] = true
		chain = append(chain, it)
	}
	for _, it := range chain {
		memo[it] = src
	}
	return src
}

// originParentRef returns the item it inherits its parent from: the right
// origin only when there is no left one, and the item known already holds over
// a copy in the update, which may be forged.
func originParentRef(known, store *StructStore, it *Item) *Item {
	id := it.Origin
	if id == nil {
		id = it.OriginRight
	}
	if id == nil {
		return nil
	}
	if ref := known.Find(*id); ref != nil {
		return ref
	}
	return store.Find(*id)
}

// viewContentCopy keeps the type or document a wrapper points at: Copy makes
// empty ones for re-insertion, whereas a read-only view inspects the original.
func viewContentCopy(c Content) Content {
	switch v := c.(type) {
	case *ContentType:
		return &ContentType{Type: v.Type}
	case *ContentDoc:
		return &ContentDoc{Doc: v.Doc}
	default:
		return c.Copy()
	}
}

// Item returns a view of the integrated item containing id. A nested type or
// subdocument in its Content is the live one, not a copy. Must not be called
// from inside a Transact callback.
func (d *Doc) Item(id ID) (ItemView, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	item := d.store.Find(id)
	if item == nil {
		return ItemView{}, false
	}
	return newItemView(item, viewContentCopy(item.Content)), true
}

// IndexOf returns the rendered index of id within its parent type. It reports
// false when id is unknown, deleted, not countable, moved away or a keyed
// entry (a map value or XML attribute). The walk stops at the nearest search
// marker to the left, O(n) in the worst case.
// Must not be called from inside a Transact callback.
func (d *Doc) IndexOf(id ID) (int, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	item := d.store.Find(id)
	if item == nil || item.Parent == nil || item.ParentSub != nil {
		return 0, false
	}
	t := item.Parent
	if countable, _, renderAt := t.renderedStep(item); !countable || renderAt != nil {
		return 0, false
	}
	return t.indexOfItem(item) + int(id.Clock-item.ID.Clock), true
}

// indexOfItem returns the rendered start of item: the rendered length of
// everything before it.
func (t *abstractType) indexOfItem(item *Item) int {
	if countable, _, _ := t.renderedStep(item); countable {
		if i, ok := t.markerIndex(item); ok {
			return i
		}
	}
	idx := 0
	for p := item.Left; p != nil; p = p.Left {
		countable, n, _ := t.renderedStep(p)
		if !countable {
			continue
		}
		if i, ok := t.markerIndex(p); ok {
			return i + n + idx
		}
		idx += n
	}
	return idx
}

// markerIndex returns the marker index of a countable item.
func (t *abstractType) markerIndex(item *Item) (int, bool) {
	if t.disableMarkers {
		return 0, false
	}
	for _, m := range t.markers {
		if m.item == item {
			return m.index, true
		}
	}
	return 0, false
}
