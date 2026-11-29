package crdt

// ItemView is a read-only copy of an item. ID and Length describe the item as
// stored when the view was taken; splits, merges and GC can change them later.
// Values inside Content are shared and must not be mutated.
type ItemView struct {
	ID          ID
	Length      uint64
	Origin      *ID
	OriginRight *ID
	// ParentName is the root type name, empty for a nested or unknown parent.
	ParentName string
	// ParentID is the container item of a nested parent.
	ParentID  *ID
	ParentSub *string
	Deleted   bool
	Content   Content
}

func newItemView(item *Item, content Content) ItemView {
	v := ItemView{
		ID:      item.ID,
		Length:  uint64(item.Content.Len()),
		Deleted: item.Deleted,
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
	perClient, ds, _, err := buildMergeStore([][]byte{update}, decodeStructsV1)
	if err != nil {
		return nil, DeleteSet{}, err
	}
	var out []ItemView
	for _, c := range clientsSorted(perClient) {
		for _, item := range perClient[c] {
			out = append(out, newItemView(item, item.Content))
		}
	}
	return out, ds, nil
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
	return newItemView(item, item.Content.Copy()), true
}

// IndexOf returns the rendered index of id within its parent type. It reports
// false when id is unknown, deleted, not countable or moved away. The walk
// stops at the nearest search marker to the left, O(n) in the worst case.
// Must not be called from inside a Transact callback.
func (d *Doc) IndexOf(id ID) (int, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	item := d.store.Find(id)
	if item == nil || item.Parent == nil {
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
