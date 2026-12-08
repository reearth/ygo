package crdt

import (
	"fmt"
	"math/rand"
	"testing"
)

func syncStateTo(t *testing.T, from, to *Doc) {
	t.Helper()
	sv, err := DecodeStateVectorV1(EncodeStateVectorV1(to))
	if err != nil {
		t.Fatal(err)
	}
	if err := ApplyUpdateV1(to, EncodeStateAsUpdateV1(from, sv), nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
}

// Concurrent writes into types that another replica deleted and collected
// converge on every replica, including replicas loaded from collected state.
func TestFuzz_RunGC_ConcurrentWritesIntoCollectedTypesConverge(t *testing.T) {
	for seed := int64(0); seed < 300; seed++ {
		r := rand.New(rand.NewSource(seed))
		a := New(WithClientID(1))
		b := New(WithClientID(2))
		fa := a.GetXmlFragment("body")
		fb := b.GetXmlFragment("body")
		for round := 0; round < 6; round++ {
			// A rewrites the body.
			a.Transact(func(txn *Transaction) {
				if n := fa.Len(); n > 0 && r.Intn(3) > 0 {
					fa.Delete(txn, 0, n)
				}
				for i := 0; i < 1+r.Intn(3); i++ {
					el := NewYXmlElement("block")
					fa.InsertElement(txn, fa.Len(), el)
					el.SetAttribute(txn, "id", fmt.Sprint(round, i))
					inner := NewYXmlElement("p")
					el.InsertElement(txn, 0, inner)
					inner.SetAttribute(txn, "level", "1")
				}
			})
			if r.Intn(2) == 0 {
				syncStateTo(t, a, b)
			}
			// B writes concurrently into whatever blocks it has.
			b.Transact(func(txn *Transaction) {
				for _, c := range fb.Children() {
					el, ok := c.(*YXmlElement)
					if !ok || r.Intn(2) == 0 {
						continue
					}
					el.SetAttribute(txn, "id", fmt.Sprint("b", round))
					el.SetAttribute(txn, "extra", fmt.Sprint(r.Intn(9)))
					n := NewYXmlElement("q")
					el.InsertElement(txn, 0, n)
					n.SetAttribute(txn, "k", "v")
					for _, cc := range el.Children() {
						if inner, ok := cc.(*YXmlElement); ok {
							inner.SetAttribute(txn, "level", fmt.Sprint(r.Intn(5)))
						}
					}
				}
				if r.Intn(2) == 0 {
					fb.InsertElement(txn, 0, NewYXmlElement("bnew"))
				}
			})
			// A deletes again and collects before hearing from B.
			a.Transact(func(txn *Transaction) {
				if n := fa.Len(); n > 0 && r.Intn(2) == 0 {
					fa.Delete(txn, 0, r.Intn(n)+1)
				}
			})
			RunGC(a)
			if r.Intn(2) == 0 {
				RunGC(b)
			}
			// C loads A's collected state.
			c := New(WithClientID(3))
			if err := ApplyUpdateV1(c, EncodeStateAsUpdateV1(a, nil), nil); err != nil {
				t.Fatalf("seed %d round %d: load A: %v", seed, round, err)
			}
			if r.Intn(2) == 0 {
				syncStateTo(t, b, a)
				syncStateTo(t, a, b)
			} else {
				syncStateTo(t, a, b)
				syncStateTo(t, b, a)
			}
			syncStateTo(t, b, c)
			RunGC(a)
			d := New(WithClientID(4))
			if err := ApplyUpdateV1(d, EncodeStateAsUpdateV1(a, nil), nil); err != nil {
				t.Fatalf("seed %d round %d: load A again: %v", seed, round, err)
			}
			xa, xb, xc, xd := fa.ToXML(), fb.ToXML(), c.GetXmlFragment("body").ToXML(), d.GetXmlFragment("body").ToXML()
			if xa != xb || xa != xc || xa != xd {
				t.Fatalf("seed %d round %d diverged:\nA %s\nB %s\nC %s\nD %s", seed, round, xa, xb, xc, xd)
			}
		}
	}
}
