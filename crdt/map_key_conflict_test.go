package crdt

import (
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An unrelated higher-client key must not interrupt same-key arbitration,
// including after snapshot reconstruction changes the global map list order.
func TestUnit_Item_MapKeysHaveIndependentConflictOrder(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			encode := EncodeStateAsUpdateV1
			apply := ApplyUpdateV1
			if version == 2 {
				encode = EncodeStateAsUpdateV2
				apply = ApplyUpdateV2
			}
			updates := make([][]byte, 3)
			for i, client := range []ClientID{10, 20, 999} {
				d := New(WithClientID(client))
				m := d.GetMap("map")
				d.Transact(func(txn *Transaction) {
					if client != 999 {
						m.Set(txn, "shared", fmt.Sprint(client))
					}
					m.Set(txn, fmt.Sprintf("other-%d", client), true)
				})
				updates[i] = encode(d, nil)
				d.Destroy()
			}
			for _, order := range [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
				d := New()
				for _, i := range order {
					require.NoError(t, apply(d, updates[i], nil))
				}
				value, ok := d.GetMap("map").Get("shared")
				require.True(t, ok)
				require.Equal(t, "20", value, "order %v", order)
				reopened := New()
				require.NoError(t, apply(reopened, encode(d, nil), nil))
				require.Equal(t, d.GetMap("map").Entries(), reopened.GetMap("map").Entries())
				// Causal replace and delete must survive the new global list order.
				m := reopened.GetMap("map")
				reopened.Transact(func(txn *Transaction) { m.Set(txn, "shared", "later"); m.Delete(txn, "other-999") })
				require.NoError(t, apply(d, encode(reopened, nil), nil))
				require.Equal(t, m.Entries(), d.GetMap("map").Entries())
				reopened.Destroy()
				d.Destroy()
			}
		})
	}
}

// Yjs compacts two deleted writes into one ContentDeleted run. A concurrent
// replacement references the first clock of that run, so decoding must split
// the run and retain its right half as the key's current item before arbitration.
func TestCompat_MapReplacementInsideDeletedRun(t *testing.T) {
	// Generated with pinned yjs@13.6.30: client 1 sets key=0, syncs to client 2,
	// client 1 sets key=1 while client 2 sets key=2, then merge full updates.
	for _, tc := range []struct {
		name     string
		snapshot string
		apply    func(*Doc, []byte, any) error
		encode   func(*Doc, StateVector) []byte
	}{
		{"v1", "AgECAKgBAAF9AgEBACEBAW0Da2V5AgEBAQAC", ApplyUpdateV1, EncodeStateAsUpdateV1},
		{"v2", "AAADAkEAAQAAA6gAIQcEbWtleQEDAQEAAgECAgEAfQIBAAEBAQAB", ApplyUpdateV2, EncodeStateAsUpdateV2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := base64.StdEncoding.DecodeString(tc.snapshot)
			require.NoError(t, err)
			doc := New(WithClientID(3))
			defer doc.Destroy()
			require.NoError(t, tc.apply(doc, raw, nil))
			value, ok := doc.GetMap("m").Get("key")
			require.True(t, ok)
			require.EqualValues(t, 2, value)
			reopened := New(WithClientID(4))
			defer reopened.Destroy()
			require.NoError(t, tc.apply(reopened, tc.encode(doc, nil), nil))
			require.Equal(t, doc.GetMap("m").Entries(), reopened.GetMap("m").Entries())
			m := reopened.GetMap("m")
			reopened.Transact(func(txn *Transaction) { m.Set(txn, "key", 3) })
			require.NoError(t, tc.apply(doc, tc.encode(reopened, nil), nil))
			value, ok = doc.GetMap("m").Get("key")
			require.True(t, ok)
			require.EqualValues(t, 3, value)
			reopened.Transact(func(txn *Transaction) { m.Delete(txn, "key") })
			require.NoError(t, tc.apply(doc, tc.encode(reopened, nil), nil))
			_, ok = doc.GetMap("m").Get("key")
			require.False(t, ok)
		})
	}
}

// XML children and attributes have separate conflict orders, so concurrent
// children retain client order in every delivery.
func TestUnit_Item_XmlChildrenIgnoreConcurrentAttribute(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			encode, apply := EncodeStateAsUpdateV1, ApplyUpdateV1
			if version == 2 {
				encode, apply = EncodeStateAsUpdateV2, ApplyUpdateV2
			}
			base := New(WithClientID(100))
			defer base.Destroy()
			fragment := base.GetXmlFragment("x")
			base.Transact(func(txn *Transaction) {
				fragment.InsertElement(txn, 0, NewYXmlElement("e"))
			})
			initial := encode(base, nil)
			makeUpdate := func(client ClientID, edit func(*Transaction, *YXmlElement)) []byte {
				doc := New(WithClientID(client))
				defer doc.Destroy()
				require.NoError(t, apply(doc, initial, nil))
				sv := doc.StateVector()
				element := doc.GetXmlFragment("x").Children()[0].(*YXmlElement)
				doc.Transact(func(txn *Transaction) { edit(txn, element) })
				return encode(doc, sv)
			}
			updates := map[byte][]byte{
				'b': makeUpdate(2, func(txn *Transaction, el *YXmlElement) {
					el.InsertElement(txn, 0, NewYXmlElement("b"))
				}),
				'a': makeUpdate(9, func(txn *Transaction, el *YXmlElement) {
					el.SetAttribute(txn, "k", "v")
				}),
				'c': makeUpdate(3, func(txn *Transaction, el *YXmlElement) {
					el.InsertElement(txn, 0, NewYXmlElement("c"))
				}),
			}
			for _, order := range []string{"bac", "bca", "abc", "acb", "cab", "cba"} {
				t.Run(order, func(t *testing.T) {
					doc := New()
					defer doc.Destroy()
					require.NoError(t, apply(doc, initial, nil))
					for i := range order {
						require.NoError(t, apply(doc, updates[order[i]], nil))
					}
					require.Equal(t, `<e k="v"><b></b><c></c></e>`, doc.GetXmlFragment("x").ToXML())
				})
			}
		})
	}
}

// requireSeparateLists fails unless every item is in one list only: its key's
// list when it has a map key, or else its type's sequence.
func requireSeparateLists(t *testing.T, d *Doc) {
	t.Helper()
	parents := map[*abstractType]int{}
	for _, items := range d.store.clients {
		for _, item := range items {
			if item.Parent != nil && !typeCollected(item.Parent) {
				parents[item.Parent]++
			}
		}
	}
	for parent, stored := range parents {
		listed := 0
		requireList := func(first *Item, key *string) (last *Item) {
			for item := first; item != nil; last, item = item, item.Right {
				require.Same(t, last, item.Left)
				require.True(t, parentSubEqual(key, item.ParentSub), "an item is in the list of another key")
				listed++
			}
			return last
		}
		requireList(parent.start, nil)
		for key := range parent.itemMap {
			last := requireList(parent.firstOfKey(key), &key)
			require.Same(t, parent.itemMap[key], last, "itemMap does not name the last item of key %q", key)
		}
		require.Equal(t, stored, listed, "items are missing from the lists")
	}
}

func overwriteKeys(t testing.TB, client ClientID, state []byte, keys int, value string) (update []byte) {
	t.Helper()
	d := New(WithClientID(client))
	defer d.Destroy()
	if state != nil {
		require.NoError(t, ApplyUpdateV1(d, state, nil))
	}
	m := d.GetMap("map")
	d.OnUpdate(func(u []byte, _ any) { update = u })
	d.Transact(func(txn *Transaction) {
		for i := 0; i < keys; i++ {
			m.Set(txn, fmt.Sprint(i), value)
		}
	})
	return update
}

// Each overwrite competes with one concurrent value of its key, so a bound of
// one scanned item per key is enough whatever else the map holds.
func TestUnit_Item_ConcurrentOverwritesScanOnlyTheirKey(t *testing.T) {
	const keys = 300
	base := overwriteKeys(t, 1, nil, keys, "base")
	a, b := overwriteKeys(t, 2, base, keys, "a"), overwriteKeys(t, 3, base, keys, "b")
	for _, order := range [][2][]byte{{a, b}, {b, a}} {
		d := New(WithClientID(4))
		require.NoError(t, ApplyUpdateV1(d, base, nil))
		require.NoError(t, ApplyUpdateV1(d, order[0], nil))
		_, _, err := ApplyUpdateV1With(d, order[1], nil, ApplyOptions{MaxIntegrateScan: keys})
		require.NoError(t, err)
		for key, value := range d.GetMap("map").Entries() {
			require.Equal(t, "b", value, "key %s", key)
		}
		requireSeparateLists(t, d)
		d.Destroy()
	}
}

// Items without an origin go first when clients arrive in descending order, so
// finding the key's first item must not walk all of them every time.
func TestUnit_Item_FirstOfKeyDoesNotWalkTheKeyAgain(t *testing.T) {
	const clients = 50
	d := New(WithClientID(1000))
	defer d.Destroy()
	m := d.GetMap("map")
	d.Transact(func(txn *Transaction) {
		for i := 0; i < clients; i++ {
			m.Set(txn, "0", i)
		}
	})
	for client := ClientID(clients); client > 0; client-- {
		require.NoError(t, ApplyUpdateV1(d, overwriteKeys(t, client, nil, 1, "first"), nil))
		require.Equal(t, client, m.firstOfKey("0").ID.Client)
	}
	value, _ := m.Get("0")
	require.EqualValues(t, clients-1, value)

	// With the list cut near its end, a walk from the last item stops there.
	cut := m.itemMap["0"].Left
	left := cut.Left
	cut.Left = nil
	first := m.firstOfKey("0")
	cut.Left = left
	require.Equal(t, ClientID(1), first.ID.Client, "firstOfKey walked the key's items again")
	requireSeparateLists(t, d)
}

// Undo must not put a restored child next to an attribute, or peers read the
// child as a value of that attribute.
func TestUnit_Item_UndoKeepsRestoredChildApartFromAttributes(t *testing.T) {
	for _, dFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("dFirst=%v", dFirst), func(t *testing.T) {
			doc := New(WithClientID(1), WithGC(false))
			defer doc.Destroy()
			fragment := doc.GetXmlFragment("x")
			um := NewUndoManager(doc, []SharedType{fragment}, WithCaptureTimeout(0), WithTrackedOrigins("undo"))
			defer um.Destroy()
			element := func(d *Doc) *YXmlElement { return d.GetXmlFragment("x").Children()[0].(*YXmlElement) }

			doc.Transact(func(txn *Transaction) { fragment.InsertElement(txn, 0, NewYXmlElement("e")) })
			e := element(doc)
			doc.Transact(func(txn *Transaction) { e.InsertElement(txn, 0, NewYXmlElement("c")) })
			doc.Transact(func(txn *Transaction) { e.SetAttribute(txn, "k", "a") })
			doc.Transact(func(txn *Transaction) { e.Delete(txn, 0, 1) }, "undo")
			doc.Transact(func(txn *Transaction) { fragment.Delete(txn, 0, 1) }, "undo")
			require.True(t, um.Undo()) // restores e and its attribute

			restored := EncodeStateAsUpdateV1(doc, nil)
			setK := func(client ClientID, value string) []byte {
				peer := New(WithClientID(client))
				defer peer.Destroy()
				require.NoError(t, ApplyUpdateV1(peer, restored, nil))
				sv := peer.StateVector()
				e := element(peer)
				peer.Transact(func(txn *Transaction) { e.SetAttribute(txn, "k", value) })
				return EncodeStateAsUpdateV1(peer, sv)
			}
			b, d := setK(9, "b"), setK(5, "d")

			require.NoError(t, ApplyUpdateV1(doc, b, nil))
			if dFirst {
				require.NoError(t, ApplyUpdateV1(doc, d, nil))
			}
			require.True(t, um.Undo()) // restores c
			if !dFirst {
				require.NoError(t, ApplyUpdateV1(doc, d, nil))
			}

			const want = `<e k="b"><c></c></e>`
			assert.Equal(t, want, fragment.ToXML())
			reopened := New()
			defer reopened.Destroy()
			require.NoError(t, ApplyUpdateV1(reopened, EncodeStateAsUpdateV1(doc, nil), nil))
			require.Equal(t, want, reopened.GetXmlFragment("x").ToXML())
			requireSeparateLists(t, doc)
		})
	}
}

// A Yjs text can have attributes, which are not part of its content.
func TestCompat_TextInsertIgnoresTextAttributes(t *testing.T) {
	// Generated with yjs@13.6.33 by client 1: insert(0, "ab"), then
	// setAttribute("k", "v1") and setAttribute("k", "v2").
	base, err := base64.StdEncoding.DecodeString("AQMBAAQBAXQCYWIhAQF0AWsBqAECAXcCdjIBAQECAQ==")
	require.NoError(t, err)
	// The same text after client 2: insert(0, "X"), then insert(3, "Y").
	const want = "AgICAEQBAAFYhAEBAVkDAQAEAQF0AmFiIQEBdAFrAagBAgF3AnYyAQEBAgE="

	doc := New(WithClientID(2))
	defer doc.Destroy()
	require.NoError(t, ApplyUpdateV1(doc, base, nil))
	text := doc.GetText("t")
	assert.Equal(t, 2, text.Len())
	doc.Transact(func(txn *Transaction) { text.Insert(txn, 0, "X", nil) })
	doc.Transact(func(txn *Transaction) { text.Insert(txn, 3, "Y", nil) })
	assert.Equal(t, "XabY", text.ToString())
	require.Equal(t, want, base64.StdEncoding.EncodeToString(EncodeStateAsUpdateV1(doc, nil)))
}

// Items stay in their own lists and clients agree, whatever order updates
// arrive in, also when undo and redo restore XML children and attributes.
func TestUnit_Item_KeysStaySeparateUnderConcurrentEdits(t *testing.T) {
	for seed := uint64(0); seed < 400; seed++ {
		r := rand.New(rand.NewPCG(seed, 0))
		docs := make([]*Doc, 3)
		undo := make([]*UndoManager, len(docs))
		inbox := make([][][]byte, len(docs))
		for i := range docs {
			docs[i] = New(WithClientID(ClientID(r.IntN(1<<30))), WithGC(seed%2 == 0))
			docs[i].GetMap("map")
			xml := docs[i].GetXmlFragment("xml")
			undo[i] = NewUndoManager(docs[i], []SharedType{xml}, WithCaptureTimeout(0))
			docs[i].OnUpdate(func(u []byte, origin any) {
				for j := range docs {
					if origin != "remote" && j != i {
						inbox[j] = append(inbox[j], u)
					}
				}
			})
		}
		deliver := func(i int) {
			for len(inbox[i]) > 0 {
				k := r.IntN(len(inbox[i]))
				u := inbox[i][k]
				inbox[i] = append(inbox[i][:k:k], inbox[i][k+1:]...)
				require.NoError(t, ApplyUpdateV1(docs[i], u, "remote"))
			}
		}
		for step := 0; step < 80; step++ {
			i := r.IntN(len(docs))
			m, xml := docs[i].GetMap("map"), docs[i].GetXmlFragment("xml")
			key := fmt.Sprint(r.IntN(3))
			// Edit the root, or one of its elements when it has any.
			parent, element := xml, (*YXmlElement)(nil)
			if children := xml.Children(); len(children) > 0 && r.IntN(5) > 0 {
				element = children[r.IntN(len(children))].(*YXmlElement)
				parent = &element.YXmlFragment
			}
			at := r.IntN(parent.Len() + 1)
			switch op := r.IntN(12); {
			case op == 0:
				deliver(i)
			case op == 1:
				docs[i].Transact(func(txn *Transaction) { m.Delete(txn, key) })
			case op == 2:
				docs[i].Transact(func(txn *Transaction) { m.Set(txn, key, step) })
			case op <= 4:
				undo[i].Undo()
			case op == 5:
				undo[i].Redo()
			case op <= 7 && at < parent.Len():
				docs[i].Transact(func(txn *Transaction) { parent.Delete(txn, at, 1) })
			case op <= 9 && element != nil:
				docs[i].Transact(func(txn *Transaction) { element.SetAttribute(txn, key, fmt.Sprint(step)) })
			default:
				docs[i].Transact(func(txn *Transaction) {
					parent.InsertElement(txn, at, NewYXmlElement(fmt.Sprintf("c%d", step)))
				})
			}
			requireSeparateLists(t, docs[i])
		}
		for i := range docs {
			deliver(i)
			requireSeparateLists(t, docs[i])
			require.Equal(t, docs[0].GetMap("map").Entries(), docs[i].GetMap("map").Entries(), "seed %d", seed)
			require.Equal(t, docs[0].GetXmlFragment("xml").ToXML(), docs[i].GetXmlFragment("xml").ToXML(), "seed %d", seed)
		}
		for i := range docs {
			undo[i].Destroy()
			docs[i].Destroy()
		}
	}
}

// A split key item whose client ID another session used for text must not be
// linked to that text, or collecting the key's map collects the text too.
func TestUnit_RunGC_KeepsItemsOfAnotherTypeLinkedByAReusedClientID(t *testing.T) {
	enc := func(d *Doc) []byte { return EncodeStateAsUpdateV1(d, nil) }

	host := New(WithClientID(1))
	hostMap := host.GetMap("m")
	host.Transact(func(txn *Transaction) { hostMap.Set(txn, "n", NewMapPrelim()) })

	first := New(WithClientID(5))
	text := first.GetText("t")
	first.Transact(func(txn *Transaction) { text.Insert(txn, 0, "ab", nil) })

	second := New(WithClientID(5))
	require.NoError(t, ApplyUpdateV1(second, enc(host), nil))
	v, ok := second.GetMap("m").Get("n")
	require.True(t, ok)
	nested := v.(*YMap)
	key := "k"
	second.Transact(func(txn *Transaction) {
		item := &Item{
			ID:        ID{Client: 5, Clock: 0},
			Parent:    &nested.abstractType,
			ParentSub: &key,
			Content:   NewContentString("xyz"),
		}
		item.integrate(txn, 0)
	})

	doc := New(WithClientID(9))
	m, got := doc.GetMap("m"), doc.GetText("t")
	for _, u := range [][]byte{enc(host), enc(first), enc(second)} {
		require.NoError(t, ApplyUpdateV1(doc, u, nil))
	}
	before := got.ToString()
	require.NotEmpty(t, before)

	doc.Transact(func(txn *Transaction) { m.Delete(txn, "n") })
	RunGC(doc)
	require.Equal(t, before, got.ToString())
}

// reusedClientUpdates returns updates in which two sessions share client 5: one
// types "ab" after "document ", the other sets key "k" of the map that target
// returns four times, so that its merged run overlaps the text's clocks.
func reusedClientUpdates(t *testing.T, target func(*Doc) *YMap) [][]byte {
	t.Helper()
	enc := func(d *Doc) []byte { return EncodeStateAsUpdateV1(d, nil) }

	host := New(WithClientID(1))
	hostMap, hostText := host.GetMap("m"), host.GetText("t")
	host.Transact(func(txn *Transaction) {
		hostMap.Set(txn, "n", NewMapPrelim())
		hostText.Insert(txn, 0, "document ", nil)
	})

	first := New(WithClientID(5))
	require.NoError(t, ApplyUpdateV1(first, enc(host), nil))
	text := first.GetText("t")
	first.Transact(func(txn *Transaction) { text.Insert(txn, text.Len(), "ab", nil) })

	second := New(WithClientID(5))
	require.NoError(t, ApplyUpdateV1(second, enc(host), nil))
	m := target(second)
	for i := range 4 {
		second.Transact(func(txn *Transaction) { m.Set(txn, "k", i) })
	}

	third := New(WithClientID(7))
	require.NoError(t, ApplyUpdateV1(third, enc(first), nil))
	text = third.GetText("t")
	third.Transact(func(txn *Transaction) { text.Insert(txn, text.Len(), "hello", nil) })

	return [][]byte{enc(host), enc(first), enc(second), enc(third)}
}

func nestedMapN(d *Doc) *YMap {
	v, _ := d.GetMap("m").Get("n")
	return v.(*YMap)
}

func TestUnit_Item_DeletingAMapKeepsTextOfAReusedClientID(t *testing.T) {
	updates := reusedClientUpdates(t, nestedMapN)
	for name, gc := range map[string]bool{"gc": true, "no gc": false} {
		t.Run(name, func(t *testing.T) {
			doc := New(WithClientID(9), WithGC(gc))
			m, text := doc.GetMap("m"), doc.GetText("t")
			for _, u := range updates {
				require.NoError(t, ApplyUpdateV1(doc, u, nil))
			}
			doc.Transact(func(txn *Transaction) { m.Delete(txn, "n") })
			require.Equal(t, "document hello", text.ToString())
			require.Len(t, text.ToString(), text.Len())

			peer := New(WithClientID(10))
			require.NoError(t, ApplyUpdateV1(peer, EncodeStateAsUpdateV1(doc, nil), nil))
			require.Equal(t, "document hello", peer.GetText("t").ToString())
		})
	}
}

func TestUnit_Item_UpgradingAMapKeepsTextOfAReusedClientID(t *testing.T) {
	doc := New(WithClientID(9))
	for _, u := range reusedClientUpdates(t, func(d *Doc) *YMap { return d.GetMap("m") }) {
		require.NoError(t, ApplyUpdateV1(doc, u, nil))
	}
	require.Equal(t, "document hello", doc.GetText("t").ToString())
	want, ok := doc.GetMap("m").Get("k")
	require.True(t, ok)

	peer := New(WithClientID(10))
	require.NoError(t, ApplyUpdateV1(peer, EncodeStateAsUpdateV1(doc, nil), nil))
	require.Equal(t, "document hello", peer.GetText("t").ToString())
	got, _ := peer.GetMap("m").Get("k")
	require.Equal(t, want, got)
}

// The suffix of an insert whose first clock another session used for a map key
// stays in the text, where the whole insert was typed.
func TestUnit_Item_SplitInsertKeepsItsPlaceWithAReusedClientID(t *testing.T) {
	enc := func(d *Doc) []byte { return EncodeStateAsUpdateV1(d, nil) }

	host := New(WithClientID(8))
	text := host.GetText("t")
	host.Transact(func(txn *Transaction) { text.Insert(txn, 0, "document", nil) })

	first := New(WithClientID(5))
	require.NoError(t, ApplyUpdateV1(first, enc(host), nil))
	text = first.GetText("t")
	first.Transact(func(txn *Transaction) { text.Insert(txn, 3, "ab", nil) })

	second := New(WithClientID(5))
	m := second.GetMap("m")
	second.Transact(func(txn *Transaction) { m.Set(txn, "k", 1) })

	doc := New(WithClientID(9))
	for _, u := range [][]byte{enc(host), enc(second), enc(first)} {
		require.NoError(t, ApplyUpdateV1(doc, u, nil))
	}
	require.Equal(t, "docbument", doc.GetText("t").ToString())

	peer := New(WithClientID(10))
	require.NoError(t, ApplyUpdateV1(peer, enc(doc), nil))
	require.Equal(t, "docbument", peer.GetText("t").ToString())
}
