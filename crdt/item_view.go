package crdt

// ItemView is a read-only copy of an item. ID and Length describe the item as
// stored when the view was taken; splits, merges and GC can change them later.
// Values inside Content are shared and must not be mutated.
type ItemView struct {
	ID          ID
	Length      uint64
	Origin      *ID
	OriginRight *ID
	// Left is the last ID of the item now on the left, Right the first ID of
	// the item now on the right; nil at the edges and for items not
	// integrated into a doc (from [ItemsFromUpdateV1]). Keyed entries share
	// the parent's list, so a neighbour can be a map value or XML attribute
	// even when the item itself is a sequence element, and vice versa.
	Left  *ID
	Right *ID
	// ParentName is the root type name, empty for a nested or unknown parent.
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
	switch {
	case item.Parent != nil && item.Parent.item != nil:
		id := item.Parent.item.ID
		v.ParentID = &id
	case item.Parent != nil:
		v.ParentName = item.Parent.name
	case item.parentID != nil:
		id := *item.parentID
		v.ParentID = &id
	}
	return v
}

// ItemsFromUpdateV1 decodes the items and delete set of a V1 update without
// applying it. Items are ordered by client, then clock. A parent is known only
// when the update carries it, or carries the origin it is inherited from.
// GC'd ranges come back as Deleted items holding ContentDeleted.
func ItemsFromUpdateV1(update []byte) ([]ItemView, DeleteSet, error) {
	perClient, ds, err := buildMergeStore([][]byte{update}, decodeStructsV1)
	if err != nil {
		return nil, DeleteSet{}, err
	}
	store := &StructStore{clients: perClient}
	resolved := map[*Item]*Item{}
	var out []ItemView
	for _, c := range clientsSorted(perClient) {
		for _, item := range perClient[c] {
			v := newItemView(item, item.Content)
			if ds.IsDeleted(item.ID) {
				v.Deleted = true
			}
			if item.Parent == nil && v.ParentID == nil {
				if src := parentSource(store, item, resolved); src != nil {
					switch {
					case src.Parent != nil:
						v.ParentName = src.Parent.name
					case src.parentID != nil:
						id := *src.parentID
						v.ParentID = &id
					}
					if v.ParentSub == nil && src.ParentSub != nil {
						s := *src.ParentSub
						v.ParentSub = &s
					}
				}
			}
			out = append(out, v)
		}
	}
	return out, ds, nil
}

// parentSource follows item's origin chain to the item that carries its parent:
// a named root type or a nested container's ID. Results, including misses, are
// cached in memo for every item walked, and a chain that revisits an item ends.
func parentSource(store *StructStore, item *Item, memo map[*Item]*Item) *Item {
	var chain []*Item
	seen := map[*Item]bool{}
	var src *Item
	for it := item; it != nil; it = originParentRef(store, it) {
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

func originParentRef(store *StructStore, it *Item) *Item {
	if it.Origin != nil {
		if ref := store.Find(*it.Origin); ref != nil {
			return ref
		}
	}
	if it.OriginRight != nil {
		return store.Find(*it.OriginRight)
	}
	return nil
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

// Item returns a view of the integrated item containing id. Must not be called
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
// entry (a map value or XML attribute). The walk
// stops at the nearest search marker to the left, O(n) in the worst case.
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
// everything before it. Keyed items share the list with sequence items (XML
// attributes sit beside children) but take no rendered position.
func (t *abstractType) indexOfItem(item *Item) int {
	if countable, _, _ := t.renderedStep(item); countable {
		if i, ok := t.markerIndex(item); ok {
			return i
		}
	}
	idx := 0
	for p := item.Left; p != nil; p = p.Left {
		if p.ParentSub != nil {
			continue
		}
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
