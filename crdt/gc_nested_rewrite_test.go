package crdt

import (
	"fmt"
	"testing"
)

// RunGC leaves a document whose body is rewritten again and again with one
// GC struct per rewrite for the children of the deleted blocks, as Yjs does,
// so it does not grow past maxV2Items structs and become undecodable.
func TestUnit_RunGC_CollectsChildrenOfDeletedTypes(t *testing.T) {
	doc := New(WithClientID(1))
	frag := doc.GetXmlFragment("body")
	write := func(round int) {
		doc.Transact(func(txn *Transaction) {
			if n := frag.Len(); n > 0 {
				frag.Delete(txn, 0, n)
			}
			for b := 0; b < 5; b++ {
				// a block as BlockNote writes it: attributes are map
				// entries whose origins do not chain, so their tombstones
				// cannot merge while they keep their positions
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
	for r := 0; r < 200; r++ {
		write(r)
	}
	RunGC(doc)
	n := 0
	for _, items := range doc.store.clients {
		n += len(items)
	}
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
