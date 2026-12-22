package crdt

import (
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"testing"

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

// XML children and attributes have separate conflict orders even though they
// share a linked list. Concurrent children retain client order in every delivery.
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

// requireKeysAdjacent fails unless the items of each key are next to each other
// in every type, with itemMap naming the last of them.
func requireKeysAdjacent(t *testing.T, d *Doc) {
	t.Helper()
	seen := map[*abstractType]bool{}
	for _, items := range d.store.clients {
		for _, stored := range items {
			parent := stored.Parent
			if parent == nil || seen[parent] {
				continue
			}
			seen[parent] = true
			ended := map[string]bool{}
			for item := parent.start; item != nil; item = item.Right {
				if item.ParentSub == nil {
					continue
				}
				key := *item.ParentSub
				require.False(t, ended[key], "the items of key %q are apart", key)
				if item.Right == nil || !parentSubEqual(item.Right.ParentSub, item.ParentSub) {
					ended[key] = true
					require.Same(t, item, parent.itemMap[key], "itemMap does not name the last item of key %q", key)
				}
			}
		}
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
		requireKeysAdjacent(t, d)
		d.Destroy()
	}
}

// integrate keeps the items of each key adjacent, whatever order updates arrive
// in. An element's attributes and children share one list, so both are edited.
func TestUnit_Item_KeysStayAdjacentUnderConcurrentEdits(t *testing.T) {
	for seed := uint64(0); seed < 200; seed++ {
		r := rand.New(rand.NewPCG(seed, 0))
		docs := make([]*Doc, 3)
		inbox := make([][][]byte, len(docs))
		for i := range docs {
			docs[i] = New(WithClientID(ClientID(r.IntN(1<<30))), WithGC(seed%2 == 0))
			docs[i].GetMap("map")
			docs[i].GetXmlFragment("xml")
			docs[i].OnUpdate(func(u []byte, origin any) {
				for j := range docs {
					if origin == nil && j != i {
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
		element := NewYXmlElement("e")
		xml := docs[0].GetXmlFragment("xml")
		docs[0].Transact(func(txn *Transaction) { xml.InsertElement(txn, 0, element) })
		deliver(1)
		deliver(2)
		for step := 0; step < 60; step++ {
			i := r.IntN(len(docs))
			m := docs[i].GetMap("map")
			e := docs[i].GetXmlFragment("xml").Children()[0].(*YXmlElement)
			key := fmt.Sprint(r.IntN(5))
			at := r.IntN(e.Len() + 1)
			switch r.IntN(7) {
			case 0:
				deliver(i)
			case 1:
				docs[i].Transact(func(txn *Transaction) { m.Delete(txn, key) })
			case 2:
				docs[i].Transact(func(txn *Transaction) { e.SetAttribute(txn, key, fmt.Sprint(step)) })
			case 3:
				docs[i].Transact(func(txn *Transaction) { e.InsertElement(txn, at, NewYXmlElement("c")) })
			default:
				docs[i].Transact(func(txn *Transaction) { m.Set(txn, key, step) })
			}
			requireKeysAdjacent(t, docs[i])
		}
		for i := range docs {
			deliver(i)
			requireKeysAdjacent(t, docs[i])
			require.Equal(t, docs[0].GetMap("map").Entries(), docs[i].GetMap("map").Entries(), "seed %d", seed)
			require.Equal(t, docs[0].GetXmlFragment("xml").ToXML(), docs[i].GetXmlFragment("xml").ToXML(), "seed %d", seed)
		}
	}
}
