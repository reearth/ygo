package crdt

import (
	"encoding/hex"
	"fmt"
	"testing"
)

// rewriteBlocks replaces frag's body with five blocks as BlockNote writes
// them: attributes are map entries whose origins do not chain, so their
// tombstones cannot merge while they keep their positions.
func rewriteBlocks(doc *Doc, frag *YXmlFragment, round int) {
	doc.Transact(func(txn *Transaction) {
		if n := frag.Len(); n > 0 {
			frag.Delete(txn, 0, n)
		}
		for b := 0; b < 5; b++ {
			el := NewYXmlElement("blockContainer")
			frag.InsertElement(txn, b, el)
			for _, k := range []string{"id", "textColor", "backgroundColor", "textAlignment"} {
				el.SetAttribute(txn, k, fmt.Sprint(round, b))
			}
			inner := NewYXmlElement("paragraph")
			el.InsertElement(txn, 0, inner)
			inner.SetAttribute(txn, "level", "1")
		}
	})
}

func structCount(doc *Doc) int {
	n := 0
	for _, items := range doc.store.clients {
		n += len(items)
	}
	return n
}

// A server that only applies its client's updates holds a rewritten document
// in as many structs and bytes as Yjs 13.6.30, without RunGC: the transaction
// GC collects the deleted blocks' children and the transaction-end merge
// folds them into one GC struct per rewrite.
func TestUnit_GC_ServerHoldsARewrittenDocumentAsYjsDoes(t *testing.T) {
	client := New(WithClientID(1))
	server := New(WithClientID(2))
	var updates [][]byte
	client.OnUpdate(func(u []byte, _ any) { updates = append(updates, u) })
	frag := client.GetXmlFragment("body")
	for r := 0; r < 200; r++ {
		rewriteBlocks(client, frag, r)
		for _, u := range updates {
			if err := ApplyUpdateV1(server, u, nil); err != nil {
				t.Fatal(err)
			}
		}
		updates = updates[:0]
	}
	if n := structCount(server); n != 2025 {
		t.Fatalf("server holds %d structs, Yjs holds 2025", n)
	}
	state := EncodeStateAsUpdateV1(server, nil)
	if len(state) != 10061 {
		t.Fatalf("server state is %d bytes, Yjs's is 10061", len(state))
	}
	loaded := New(WithClientID(3))
	if err := ApplyUpdateV1(loaded, state, nil); err != nil {
		t.Fatal(err)
	}
	if n := structCount(loaded); n != 2025 {
		t.Fatalf("a replica loaded from the server holds %d structs, want 2025", n)
	}
	if got, want := loaded.GetXmlFragment("body").ToXML(), frag.ToXML(); got != want {
		t.Fatalf("loaded body %s, want %s", got, want)
	}
}

// RunGC leaves a document whose body is rewritten again and again with one
// GC struct per rewrite for the children of the deleted blocks, as Yjs does,
// so it does not grow past maxV2Items structs and become undecodable.
func TestUnit_RunGC_CollectsChildrenOfDeletedTypes(t *testing.T) {
	doc := New(WithClientID(1))
	frag := doc.GetXmlFragment("body")
	// An UndoManager suspends the transaction GC, so RunGC does the collecting.
	um := NewUndoManager(doc, []SharedType{frag})
	for r := 0; r < 200; r++ {
		rewriteBlocks(doc, frag, r)
	}
	if n := structCount(doc); n <= 2025 {
		t.Fatalf("%d structs before RunGC: the transaction GC ran", n)
	}
	um.Destroy()
	RunGC(doc)
	n := structCount(doc)
	// Yjs 13.6.30 holds this document in 2,025 structs after the same writes:
	// per rewrite, 5 block tombstones and 5 GC runs, plus the 5 live blocks.
	if n != 2025 {
		t.Fatalf("%d structs after RunGC, Yjs holds 2025", n)
	}
	// The collected state still decodes and has the same body.
	enc := EncodeStateAsUpdateV1(doc, nil)
	doc2 := New(WithClientID(2))
	if err := ApplyUpdateV1(doc2, enc, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(doc2.GetXmlFragment("body").Len()), fmt.Sprint(frag.Len()); got != want {
		t.Fatalf("body length %s, want %s", got, want)
	}
}

// Yjs ContentType.delete queues a child that an earlier transaction deleted in
// _mergeStructs, so the GC struct the collection makes of it merges with the
// GC structs around it. Yjs 13.6.30 leaves 0+1D 1+1D 2+4G and these bytes.
func TestUnit_GC_ChildDeletedEarlierMergesWhenItsTypeIsCollected(t *testing.T) {
	d := New(WithClientID(1))
	m := d.GetMap("m")
	d.Transact(func(tx *Transaction) { m.Set(tx, "a", NewTextPrelim()) })
	d.Transact(func(tx *Transaction) { m.Set(tx, "b", NewTextPrelim()) })
	va, _ := m.Get("a")
	vb, _ := m.Get("b")
	a, b := va.(*YText), vb.(*YText)
	d.Transact(func(tx *Transaction) { a.Insert(tx, 0, "x", nil) })
	d.Transact(func(tx *Transaction) { b.Insert(tx, 0, "y", nil) })
	d.Transact(func(tx *Transaction) { a.Insert(tx, 1, "z", nil) })
	d.Transact(func(tx *Transaction) { b.Insert(tx, 1, "w", nil) })
	d.Transact(func(tx *Transaction) { a.Delete(tx, 1, 1) })
	d.Transact(func(tx *Transaction) { m.Delete(tx, "b") })
	d.Transact(func(tx *Transaction) { m.Delete(tx, "a") })
	if n := len(d.store.clients[1]); n != 3 {
		t.Fatalf("structs = %d, want 3 as in Yjs", n)
	}
	if got := hex.EncodeToString(EncodeStateAsUpdateV1(d, nil)); got != "010301002101016d0161012101016d01620100040101010006" {
		t.Fatalf("bytes %s", got)
	}
}

// The GC reaches the entries of a collected map, overwritten ones included,
// through the type's item list. Yjs 13.6.30 leaves the holder and one GC
// struct over the three entries, and these bytes.
func TestUnit_GC_EntriesOfACollectedMapBecomeOneGCStruct(t *testing.T) {
	d := New(WithClientID(1))
	m := d.GetMap("m")
	d.Transact(func(tx *Transaction) { m.Set(tx, "inner", NewMapPrelim()) })
	v, _ := m.Get("inner")
	inner := v.(*YMap)
	d.Transact(func(tx *Transaction) {
		inner.Set(tx, "a", 1)
		inner.Set(tx, "b", 2)
	})
	d.Transact(func(tx *Transaction) { inner.Set(tx, "a", 3) })
	d.Transact(func(tx *Transaction) { m.Delete(tx, "inner") })
	if n := len(d.store.clients[1]); n != 2 {
		t.Fatalf("structs = %d, want 2 as in Yjs", n)
	}
	if got := hex.EncodeToString(EncodeStateAsUpdateV1(d, nil)); got != "010201002101016d05696e6e65720100030101010004" {
		t.Fatalf("bytes %s", got)
	}
}
