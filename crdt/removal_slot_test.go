package crdt

import "testing"

// Removals from a list a type or an attribution map keeps clear the slot they
// vacate. The tests read the vacated slots themselves.

// requireVacatedClear fails when a slot of s past its length, up to its
// capacity, holds anything but the zero value.
func requireVacatedClear[T comparable](t *testing.T, what string, s []T) {
	t.Helper()
	var zero T
	for i, v := range s[len(s):cap(s)] {
		if v != zero {
			t.Fatalf("%s: the slot %d past the length still holds %+v", what, len(s)+i, v)
		}
	}
}

// A marker on a deleted item (updateMarkerChanges) and one on an uncountable
// item at the index (dropUncountedMarkersAt) are dropped with their slot
// cleared.
func TestUnit_SearchMarkers_ADroppedMarkerLeavesNoSlotBehind(t *testing.T) {
	kept := &Item{Content: NewContentString("a")}
	deleted := &Item{Content: NewContentString("b"), Deleted: true}
	typ := &abstractType{markers: []searchMarker{{item: kept, index: 0}, {item: deleted, index: 1}}}
	typ.updateMarkerChanges(0, 0)
	if len(typ.markers) != 1 {
		t.Fatalf("%d markers kept, want the one on the live item", len(typ.markers))
	}
	requireVacatedClear(t, "updateMarkerChanges", typ.markers)

	uncounted := &Item{Content: NewContentDeleted(1)}
	typ = &abstractType{markers: []searchMarker{{item: kept, index: 0}, {item: uncounted, index: 3}}}
	typ.dropUncountedMarkersAt(3)
	if len(typ.markers) != 1 {
		t.Fatalf("%d markers kept, want the one on the countable item", len(typ.markers))
	}
	requireVacatedClear(t, "dropUncountedMarkersAt", typ.markers)
}

// Two attributed ranges over the same clocks merge into one, and the range
// merged away leaves no slot behind in the list the map keeps (getIDs).
func TestUnit_AttrRanges_AMergedRangeLeavesNoSlotBehind(t *testing.T) {
	r := &attrRanges{ids: []AttrRange{
		{Clock: 0, Len: 2, Attrs: []*ContentAttribute{{Name: "a", Value: 1}}},
		{Clock: 0, Len: 2, Attrs: []*ContentAttribute{{Name: "b", Value: 2}}},
	}}
	if ids := r.getIDs(); len(ids) != 1 {
		t.Fatalf("%d ranges, want the two merged into one", len(ids))
	}
	for i, v := range r.ids[len(r.ids):cap(r.ids)] {
		if v.Attrs != nil || v.Len != 0 {
			t.Fatalf("getIDs: the slot %d past the length still holds %+v", len(r.ids)+i, v)
		}
	}
}

// Dropping every marker clears their slots too (clearMarkers).
func TestUnit_SearchMarkers_ClearLeavesNoSlotBehind(t *testing.T) {
	typ := &abstractType{markers: []searchMarker{{item: &Item{}, index: 0}, {item: &Item{}, index: 1}}}
	typ.clearMarkers()
	requireVacatedClear(t, "clearMarkers", typ.markers)
}

// A marker slot must not name an item the commit merged away: that item still
// links to every later item of its run.
func TestUnit_SearchMarkers_KeepNoItemMergedAway(t *testing.T) {
	doc := New(WithClientID(1))
	a := doc.GetArray("a")
	for range 100 {
		doc.Transact(func(txn *Transaction) { a.PushType(txn, NewMapPrelim()) })
	}
	doc.Transact(func(*Transaction) { a.findMarkerMut(10); a.findMarkerMut(50) })
	if len(a.markers) == 0 {
		t.Fatal("no marker cached, want some on the items to delete")
	}
	doc.Transact(func(txn *Transaction) { a.Delete(txn, 0, 100) })
	inStore := map[*Item]bool{}
	for _, it := range doc.store.clients[1] {
		inStore[it] = true
	}
	if len(inStore) != 1 {
		t.Fatalf("%d structs, want the deleted run merged into one", len(inStore))
	}
	for i, m := range a.markers[:cap(a.markers)] {
		if m.item != nil && !inStore[m.item] {
			t.Errorf("marker slot %d holds an item merged away", i)
		}
	}
}
