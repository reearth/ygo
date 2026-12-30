package crdt

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// checkMarkers fails unless every search marker of t names an item in t's list
// and holds the rendered position that item starts at.
func checkMarkers(tb testing.TB, t *abstractType, at string) {
	tb.Helper()
	starts := make(map[*Item]int)
	pos := 0
	for it := t.start; it != nil; it = it.Right {
		starts[it] = pos
		if renders, n, _ := t.renderedStep(it); renders {
			pos += n
		}
	}
	require.Equal(tb, pos, t.length, "%s: rendered length", at)
	for i, m := range t.markers {
		start, listed := starts[m.item]
		require.True(tb, listed, "%s: marker %d names an item outside the list", at, i)
		require.Equal(tb, start, m.index, "%s: marker %d index", at, i)
	}
}

// Appends within one transaction leave a marker near the end, so each lookup
// starts there rather than at the head of the run that merges at commit.
func TestUnit_SearchMarker_TxnAppendKeepsMarkerNearEnd(t *testing.T) {
	const n = 1000
	tests := []struct {
		name string
		open func(doc *Doc) (*abstractType, func(txn *Transaction, i int))
	}{
		{"text insert", func(doc *Doc) (*abstractType, func(*Transaction, int)) {
			txt := doc.GetText("t")
			return &txt.abstractType, func(txn *Transaction, i int) { txt.Insert(txn, txt.Len(), "a", nil) }
		}},
		{"array insert", func(doc *Doc) (*abstractType, func(*Transaction, int)) {
			arr := doc.GetArray("a")
			return &arr.abstractType, func(txn *Transaction, i int) { arr.Insert(txn, arr.Len(), []any{i}) }
		}},
		{"array push", func(doc *Doc) (*abstractType, func(*Transaction, int)) {
			arr := doc.GetArray("a")
			return &arr.abstractType, func(txn *Transaction, i int) { arr.Push(txn, []any{i}) }
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := New(WithClientID(1))
			typ, add := tt.open(doc)
			farthest := 0
			doc.Transact(func(txn *Transaction) {
				for i := 0; i < n; i++ {
					add(txn, i)
					if i == 0 {
						continue // an empty list has no position to mark
					}
					nearest := typ.length
					for _, m := range typ.markers {
						nearest = min(nearest, typ.length-m.index)
					}
					farthest = max(farthest, nearest)
				}
			})
			assert.LessOrEqual(t, farthest, n/maxSearchMarker+2)
			checkMarkers(t, typ, "after commit")
			assert.Len(t, doc.store.clients[1], 1)
			assert.Len(t, typ.markers, 1, "a merged item keeps one marker")
		})
	}
}

// Since XML children never merge at commit, appends should leave a
// nearby marker that stays accurate through subsequent edits.
func TestUnit_SearchMarker_XMLChildEdits(t *testing.T) {
	doc := New(WithClientID(1))
	frag := doc.GetXmlFragment("x")
	el := NewYXmlElement("section")
	const n = 1000
	doc.Transact(func(txn *Transaction) {
		el.SetAttribute(txn, "id", "example")
		frag.InsertElement(txn, 0, el)
		for i := 0; i < n; i++ {
			el.InsertElement(txn, el.Len(), NewYXmlElement("p"))
		}
		require.Equal(t, n, el.Len())
		nearest := n
		for _, m := range el.markers {
			nearest = min(nearest, n-m.index)
		}
		require.LessOrEqual(t, nearest, n/maxSearchMarker+2)
		checkMarkers(t, &el.abstractType, "append")

		el.Delete(txn, 0, 3)
		el.Delete(txn, 800, 20)
		checkMarkers(t, &el.abstractType, "delete")
		a, b := NewYXmlText(), NewYXmlElement("span")
		el.Insert(txn, 800, a, b)
		checkMarkers(t, &el.abstractType, "insert after a delete")
		children := el.Children()
		require.Len(t, children, n-21)
		require.Same(t, a, children[800])
		require.Same(t, b, children[801])
	})
	checkMarkers(t, &el.abstractType, "commit")
}

func TestUnit_SearchMarker_XMLChildBounds(t *testing.T) {
	doc := New(WithClientID(1))
	frag := doc.GetXmlFragment("x")
	a, b, c := NewYXmlElement("a"), NewYXmlElement("b"), NewYXmlElement("c")
	doc.Transact(func(txn *Transaction) {
		frag.Insert(txn, 10, a, c)
		// A negative index inserts after the first live child, past a tombstone.
		frag.InsertElement(txn, 0, NewYXmlElement("removed"))
		frag.Delete(txn, -1, 1)
		frag.InsertElement(txn, -1, b)
		frag.Delete(txn, 10, 2)
		require.Equal(t, 3, frag.Len())
		children := frag.Children()
		require.Len(t, children, 3)
		require.Same(t, a, children[0])
		require.Same(t, b, children[1])
		require.Same(t, c, children[2])
		checkMarkers(t, &frag.abstractType, "out of bounds")
	})
}

func TestUnit_SearchMarker_XMLChildOrderWithRemoteArrayMove(t *testing.T) {
	src := New(WithClientID(1))
	arr := src.GetArray("x")
	src.Transact(func(txn *Transaction) {
		arr.PushType(txn, NewYXmlElement("a"))
		arr.PushType(txn, NewYXmlElement("b"))
		arr.Move(txn, 0, 1)
	})

	// Even when the array peer renders b before a, the XML peer reads
	// and edits the children in physical order.
	doc := New(WithClientID(2))
	frag := doc.GetXmlFragment("x")
	require.NoError(t, ApplyUpdateV1(doc, EncodeStateAsUpdateV1(src, nil), nil))
	require.Equal(t, "<a></a><b></b>", frag.ToXML())
	doc.Transact(func(txn *Transaction) {
		frag.InsertElement(txn, 1, NewYXmlElement("c"))
	})
	require.Equal(t, "<a></a><c></c><b></b>", frag.ToXML())
	doc.Transact(func(txn *Transaction) { frag.Delete(txn, 0, 1) })
	require.Equal(t, "<c></c><b></b>", frag.ToXML())
}

// A winning move that sits before its target must not count the child twice.
func TestUnit_SearchMarker_XMLChildOrderWithRemoteArrayMoveToFront(t *testing.T) {
	src := New(WithClientID(1))
	arr := src.GetArray("x")
	src.Transact(func(txn *Transaction) {
		for _, name := range []string{"a", "b", "d"} {
			arr.PushType(txn, NewYXmlElement(name))
		}
		arr.Move(txn, 2, 0)
	})

	doc := New(WithClientID(2))
	frag := doc.GetXmlFragment("x")
	require.NoError(t, ApplyUpdateV1(doc, EncodeStateAsUpdateV1(src, nil), nil))
	for want, child := range frag.Children() {
		got, ok := doc.IndexOf(child.(xmlNode).baseXMLType().item.ID)
		require.True(t, ok)
		require.Equal(t, want, got, "IndexOf agrees with Children")
	}
	doc.Transact(func(txn *Transaction) {
		frag.InsertElement(txn, 1, NewYXmlElement("c"))
		checkMarkers(t, &frag.abstractType, "insert")
	})
	require.Equal(t, "<a></a><c></c><b></b><d></d>", frag.ToXML())
}

// A lookup that lands before another client's tombstone marks the item that
// renders there, because a lookup from a marker on a tombstone walks from the head.
func TestUnit_SearchMarker_MarksItemThatRenders(t *testing.T) {
	src := New(WithClientID(2))
	srcText := src.GetText("t")
	src.Transact(func(txn *Transaction) {
		for i := 0; i < 50; i++ {
			srcText.Insert(txn, 0, "abc", nil)
		}
	})
	doc := New(WithClientID(1))
	require.NoError(t, ApplyUpdateV1(doc, EncodeStateAsUpdateV1(src, nil), nil))
	txt := doc.GetText("t")
	doc.Transact(func(txn *Transaction) {
		for i := 0; i < 50; i++ {
			txt.Insert(txn, 3*i+1, "x", nil)
			txt.Delete(txn, 3*i+1, 1)
		}
	})
	doc.Transact(func(txn *Transaction) {
		for i := 1; i < txt.Len(); i++ {
			txt.leftNeighbourAt(i)
			for _, m := range txt.markers {
				renders, _, _ := txt.renderedStep(m.item)
				require.True(t, renders, "lookup at %d", i)
			}
		}
		checkMarkers(t, &txt.abstractType, "after lookups")
	})
}

// Random transactions of many edits leave every marker accurate, before and
// after the commit merges runs, and encode as they do without markers.
func TestUnit_SearchMarker_TxnEditsMatchCold(t *testing.T) {
	text := func(rng *rand.Rand, doc *Doc, txn *Transaction, check func(*abstractType)) {
		txt := txn.GetText("t")
		switch n := txt.Len(); {
		case n > 3 && rng.Intn(5) == 0:
			i := rng.Intn(n)
			txt.Delete(txn, i, 1+rng.Intn(min(3, n-i)))
		case n > 3 && rng.Intn(12) == 0:
			i := rng.Intn(n)
			txt.Format(txn, i, 1+rng.Intn(n-i), Attributes{"b": rng.Intn(2) == 0})
		case rng.Intn(3) == 0:
			txt.Insert(txn, rng.Intn(n+1), "xy", nil)
		default:
			txt.Insert(txn, n, "a", nil)
		}
		check(&txt.abstractType)
	}
	array := func(rng *rand.Rand, doc *Doc, txn *Transaction, check func(*abstractType)) {
		arr := txn.GetArray("a")
		switch n := arr.Len(); {
		case n > 3 && rng.Intn(5) == 0:
			i := rng.Intn(n)
			arr.Delete(txn, i, 1+rng.Intn(min(3, n-i)))
		case n > 3 && rng.Intn(8) == 0:
			arr.Move(txn, rng.Intn(n), rng.Intn(n))
		case rng.Intn(3) == 0:
			arr.Insert(txn, rng.Intn(n+1), []any{1, 2})
		case rng.Intn(2) == 0:
			arr.Push(txn, []any{3})
		default:
			arr.Insert(txn, n, []any{4})
		}
		check(&arr.abstractType)
	}
	xml := func(rng *rand.Rand, doc *Doc, txn *Transaction, check func(*abstractType)) {
		frag := txn.GetXmlFragment("x")
		switch n := frag.Len(); {
		case n > 3 && rng.Intn(3) == 0:
			frag.Delete(txn, rng.Intn(n), 1+rng.Intn(4))
		case rng.Intn(2) == 0:
			frag.Insert(txn, rng.Intn(n+1), NewYXmlElement("p"), NewYXmlText())
		default:
			frag.InsertElement(txn, n, NewYXmlElement("br"))
		}
		check(&frag.abstractType)
	}
	for name, edit := range map[string]func(*rand.Rand, *Doc, *Transaction, func(*abstractType)){"text": text, "array": array, "xml": xml} {
		t.Run(name, func(t *testing.T) {
			for seed := int64(0); seed < 60; seed++ {
				run := func(cold bool) []byte {
					rng := rand.New(rand.NewSource(seed))
					docs := []*Doc{New(WithClientID(1)), New(WithClientID(2))}
					for _, d := range docs {
						d.GetText("t").disableMarkers = cold
						d.GetArray("a").disableMarkers = cold
						d.GetXmlFragment("x").disableMarkers = cold
					}
					for step := 0; step < 12; step++ {
						d := docs[rng.Intn(2)]
						at := fmt.Sprintf("seed %d step %d", seed, step)
						d.Transact(func(txn *Transaction) {
							for i := rng.Intn(40); i >= 0; i-- {
								edit(rng, d, txn, func(typ *abstractType) { checkMarkers(t, typ, at) })
							}
						})
						checkMarkers(t, &d.GetText("t").abstractType, at+" committed")
						checkMarkers(t, &d.GetArray("a").abstractType, at+" committed")
						checkMarkers(t, &d.GetXmlFragment("x").abstractType, at+" committed")
						if rng.Intn(3) == 0 {
							from, to := docs[0], docs[1]
							require.NoError(t, ApplyUpdateV1(to, EncodeStateAsUpdateV1(from, to.StateVector()), nil))
							require.NoError(t, ApplyUpdateV1(from, EncodeStateAsUpdateV1(to, from.StateVector()), nil))
						}
					}
					return append(EncodeStateAsUpdateV1(docs[0], nil), EncodeStateAsUpdateV1(docs[1], nil)...)
				}
				require.Equal(t, run(true), run(false), "seed %d", seed)
			}
		})
	}
}
