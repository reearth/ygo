package crdt

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/encoding"
)

// rs is one struct and rg one client group of a hand-built update.
type rs struct {
	origin, right *ID
	root          string
	pid           *ID
	sub           *string
	str           string
	gc, skip      int
}
type rg struct {
	client  ClientID
	clock   uint64
	structs []rs
}

func rawUpdate(groups []rg, ds map[ClientID][]DeleteRange) []byte {
	return encoding.EncodeBytes(func(e *encoding.Encoder) {
		wid := func(i ID) { e.WriteVarUint(uint64(i.Client)); e.WriteVarUint(i.Clock) }
		e.WriteVarUint(uint64(len(groups)))
		for _, g := range groups {
			e.WriteVarUint(uint64(len(g.structs)))
			wid(ID{g.client, g.clock})
			for _, s := range g.structs {
				if s.gc > 0 {
					e.WriteUint8(0)
					e.WriteVarUint(uint64(s.gc))
					continue
				}
				if s.skip > 0 {
					e.WriteUint8(10)
					e.WriteVarUint(uint64(s.skip))
					continue
				}
				info := byte(4)
				if s.origin != nil {
					info |= flagHasOrigin
				}
				if s.right != nil {
					info |= flagHasRightOrigin
				}
				if s.sub != nil {
					info |= flagHasParentSub
				}
				e.WriteUint8(info)
				if s.origin != nil {
					wid(*s.origin)
				}
				if s.right != nil {
					wid(*s.right)
				}
				if s.origin == nil && s.right == nil {
					if s.pid != nil {
						e.WriteUint8(0)
						wid(*s.pid)
					} else {
						e.WriteUint8(1)
						e.WriteVarString(s.root)
					}
					if s.sub != nil {
						e.WriteVarString(*s.sub)
					}
				}
				e.WriteVarString(s.str)
			}
		}
		e.WriteVarUint(uint64(len(ds)))
		for c, r := range ds {
			e.WriteVarUint(uint64(c))
			e.WriteVarUint(uint64(len(r)))
			for _, x := range r {
				e.WriteVarUint(x.Clock)
				e.WriteVarUint(x.Len)
			}
		}
	})
}

// The parent a view names is the one applying writes to, whatever parent the
// update claims for another item.
func TestUnit_ItemsFromUpdateV1_ForgedParent(t *testing.T) {
	for name, groups := range map[string][]rg{
		"right origin elsewhere": {
			{101, 0, []rs{{origin: &ID{5, 0}, right: &ID{100, 0}, str: "EVIL"}}},
			{100, 0, []rs{{root: "public", str: "p"}}},
		},
		"copy of a known item": {
			{101, 0, []rs{{origin: &ID{5, 0}, str: "EVIL"}}},
			{5, 0, []rs{{root: "public", str: "S"}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := New(WithClientID(5))
			secret := d.GetText("secret")
			d.Transact(func(tx *Transaction) { secret.Insert(tx, 0, "S", nil) })
			d.GetText("public")
			u := rawUpdate(groups, nil)
			views, _, err := d.ItemsFromUpdateV1(u)
			require.NoError(t, err)
			require.NoError(t, ApplyUpdateV1(d, u, nil))
			require.Equal(t, "SEVIL", secret.ToString())
			var seen bool
			for _, v := range views {
				if v.ID == (ID{101, 0}) {
					seen = true
					assert.True(t, v.ParentKnown)
					assert.Equal(t, "secret", v.ParentName)
				}
			}
			assert.True(t, seen)
		})
	}
}

// An origin inside a nested type the doc holds gives the container's ID.
func TestUnit_ItemsFromUpdateV1_NestedParentInDoc(t *testing.T) {
	d := itemViewDoc(t)
	views, _, err := d.ItemsFromUpdateV1(rawUpdate([]rg{{9, 0, []rs{{origin: &ID{1, 6}, str: "y"}}}}, nil))
	require.NoError(t, err)
	require.Len(t, views, 1)
	assert.True(t, views[0].ParentKnown)
	assert.Equal(t, &ID{1, 5}, views[0].ParentID)
}

func TestUnit_Doc_Item_KeyedNeighbours(t *testing.T) {
	d := New(WithClientID(1))
	f, el := d.GetXmlFragment("x"), NewYXmlElement("p")
	d.Transact(func(tx *Transaction) { f.InsertElement(tx, 0, el) })
	d.Transact(func(tx *Transaction) { el.InsertElement(tx, 0, NewYXmlElement("a")) })
	d.Transact(func(tx *Transaction) { el.SetAttribute(tx, "k", "v") })
	d.Transact(func(tx *Transaction) { el.SetAttribute(tx, "k", "w") })
	child, _ := d.Item(ID{1, 1})
	assert.Nil(t, child.Left)
	assert.Nil(t, child.Right)
	last, _ := d.Item(ID{1, 3})
	assert.Equal(t, &ID{1, 2}, last.Left)
}

func TestUnit_ItemsFromUpdateV1_MatchesApply(t *testing.T) {
	kinds := map[string]int{}
	ex := map[string]string{}
	compared := 0
	for seed := int64(0); seed < 3000; seed++ {
		r := rand.New(rand.NewSource(seed))
		d := New(WithClientID(5), WithGC(r.Intn(2) == 0))
		s, p := d.GetText("A"), d.GetText("B")
		d.Transact(func(tx *Transaction) { s.Insert(tx, 0, "abc", nil) })
		d.Transact(func(tx *Transaction) { p.Insert(tx, 0, "def", nil) })
		if r.Intn(2) == 0 {
			d.Transact(func(tx *Transaction) { s.Delete(tx, 1, 1) })
		}
		rid := func() *ID {
			if r.Intn(3) == 0 {
				return nil
			}
			return &ID{[]ClientID{5, 7, 8, 9}[r.Intn(4)], uint64(r.Intn(7))}
		}
		var gs []rg
		for i, n := 0, 1+r.Intn(4); i < n; i++ {
			g := rg{client: []ClientID{5, 7, 8, 9}[r.Intn(4)]}
			if g.client == 5 {
				g.clock = uint64(r.Intn(7))
			} else if r.Intn(5) == 0 {
				g.clock = 1
			}
			for j, m := 0, r.Intn(4); j < m; j++ {
				st := rs{root: []string{"A", "B", "M"}[r.Intn(3)], str: "wxyz"[:1+r.Intn(4)]}
				switch r.Intn(10) {
				case 0:
					st.gc = 1 + r.Intn(3)
				case 1:
					st.skip = 1
				default:
					st.origin, st.right = rid(), rid()
				}
				if r.Intn(4) == 0 {
					k := []string{"", "k"}[r.Intn(2)]
					st.sub = &k
				}
				g.structs = append(g.structs, st)
			}
			gs = append(gs, g)
		}
		ds := map[ClientID][]DeleteRange{}
		if r.Intn(2) == 0 {
			ds[7] = []DeleteRange{{uint64(r.Intn(4)), uint64(r.Intn(3))}}
		}
		u := rawUpdate(gs, ds)
		sv := d.StateVector()
		views, _, verr := d.ItemsFromUpdateV1(u)
		aerr := ApplyUpdateV1(d, u, nil)
		if (verr == nil) != (aerr == nil) {
			kinds["error-mismatch"]++
			ex["error-mismatch"] = fmt.Sprint(seed, verr, aerr)
			continue
		}
		at := map[ID]ItemView{}
		for _, v := range views {
			for k := uint64(0); k < v.Length; k++ {
				at[ID{v.ID.Client, v.ID.Clock + k}] = v
			}
		}
		note := func(k string, id ID, v, g ItemView) {
			kinds[k]++
			if ex[k] == "" {
				ex[k] = fmt.Sprintf("seed %d id %v view{%q del=%v} doc{%q del=%v}", seed, id, v.ParentName, v.Deleted, g.ParentName, g.Deleted)
			}
		}
		for c, end := range d.StateVector() {
			for k := sv.Clock(c); k < end; k++ {
				id := ID{c, k}
				g, _ := d.Item(id)
				v, ok := at[id]
				compared++
				if !ok {
					note("MISSING", id, v, g)
					continue
				}
				_, gcd := g.Content.(*ContentDeleted)
				gcd = gcd && g.ParentName == ""
				switch {
				case v.ParentName == "" && g.ParentName != "":
					note("PARENT-UNKNOWN", id, v, g)
				case !gcd && v.ParentName != g.ParentName:
					note("PARENT-WRONG", id, v, g)
				case !gcd && !parentSubEqual(v.ParentSub, g.ParentSub):
					note("SUB-WRONG", id, v, g)
				case !gcd && v.Deleted != g.Deleted && g.ParentSub == nil:
					note("DELETED-WRONG", id, v, g)
				}
			}
		}
	}
	require.Greater(t, compared, 1000)
	assert.Empty(t, kinds, "%v", ex)
}

func TestUnit_Doc_IndexOf_MatchesReads(t *testing.T) {
	checks := 0
	for seed := int64(0); seed < 15; seed++ {
		r := rand.New(rand.NewSource(seed))
		docs := []*Doc{New(WithClientID(1)), New(WithClientID(2))}
		next, val := rune(0x4e00), 0
		for step := 0; step < 80; step++ {
			d := docs[r.Intn(2)]
			tx1, ar, fr := d.GetText("t"), d.GetArray("a"), d.GetXmlFragment("x")
			d.Transact(func(tx *Transaction) {
				switch r.Intn(8) {
				case 0, 1:
					s := ""
					for i := 0; i < 1+r.Intn(4); i++ {
						if r.Intn(4) == 0 {
							s += string(rune(0x20000) + next - 0x4e00)
						} else {
							s += string(next)
						}
						next++
					}
					tx1.Insert(tx, r.Intn(tx1.Len()+1), s, nil)
				case 2:
					if n := tx1.Len(); n > 2 {
						i := r.Intn(n - 1)
						tx1.Format(tx, i, 1, Attributes{"b": true})
					}
				case 3:
					if n := tx1.Len(); n > 2 {
						tx1.Delete(tx, r.Intn(n-1), 1)
					}
				case 4:
					val += 3
					ar.Insert(tx, r.Intn(ar.Len()+1), []any{val, val + 1, val + 2})
				case 5:
					if n := ar.Len(); n > 2 {
						ar.Move(tx, r.Intn(n), r.Intn(n))
					}
				case 6:
					if n := ar.Len(); n > 2 {
						ar.Delete(tx, r.Intn(n), 1)
					}
				case 7:
					fr.InsertElement(tx, r.Intn(fr.Len()+1), NewYXmlElement("p"))
				}
			})
			if r.Intn(6) == 0 {
				a, b := docs[0], docs[1]
				require.NoError(t, ApplyUpdateV1(a, EncodeStateAsUpdateV1(b, a.StateVector()), nil))
				require.NoError(t, ApplyUpdateV1(b, EncodeStateAsUpdateV1(a, b.StateVector()), nil))
			}
			// oracle from public reads
			u16 := []uint16{}
			for _, c := range tx1.ToString() {
				if c > 0xffff {
					u16 = append(u16, 0, 0)
				} else {
					u16 = append(u16, uint16(c))
				}
			}
			arr := ar.ToSlice()
			seen := map[*abstractType]map[int]bool{}
			for c, end := range d.StateVector() {
				for k := uint64(0); k < end; k++ {
					idx, ok := d.IndexOf(ID{c, k})
					if !ok {
						continue
					}
					checks++
					it := d.store.Find(ID{c, k})
					if seen[it.Parent] == nil {
						seen[it.Parent] = map[int]bool{}
					}
					require.False(t, seen[it.Parent][idx], "dup index")
					seen[it.Parent][idx] = true
					switch cc := it.Content.(type) {
					case *ContentAny:
						require.Equal(t, cc.Vals[k-it.ID.Clock], arr[idx], "seed %d step %d", seed, step)
					case *ContentString:
						units := []uint16{}
						for _, q := range cc.Str {
							if q > 0xffff {
								units = append(units, 0, 0)
							} else {
								units = append(units, uint16(q))
							}
						}
						require.Equal(t, units[k-it.ID.Clock], u16[idx], "seed %d step %d", seed, step)
					}
				}
			}
			require.Len(t, seen[tx1.baseType()], tx1.Len())
			require.Len(t, seen[fr.baseType()], fr.Len())
		}
	}
	require.Positive(t, checks)
}

// Cutting between, inside and around surrogate pairs gives the pieces repeated
// splitUTF16 calls give.
func TestUnit_SplitStringAt(t *testing.T) {
	const s = "a😀b😀😀cé"
	n := uint64(utf16Len(s))
	for mask := 0; mask < 1<<(n-1); mask++ {
		cuts := []uint64{10}
		var want []string
		rest, start := s, uint64(0)
		for c := uint64(1); c < n; c++ {
			if mask&(1<<(c-1)) != 0 {
				var left string
				left, rest = splitUTF16(rest, int(c-start))
				want, start, cuts = append(want, left), c, append(cuts, 10+c)
			}
		}
		require.Equal(t, append(want, rest), splitStringAt(s, append(cuts, 10+n)), "cuts %v", cuts)
	}
}

// Deleting half of every emoji must not make each view keep the rest of the
// string alive.
func TestUnit_ItemsFromUpdateV1_SurrogateCutsStaySmall(t *testing.T) {
	const n = 4000
	cuts := make([]DeleteRange, 0, n)
	for i := range uint64(n) {
		cuts = append(cuts, DeleteRange{Clock: 2*i + 1, Len: 1})
	}
	u := rawUpdate([]rg{{1, 0, []rs{{root: "t", str: strings.Repeat("😀", n)}}}}, map[ClientID][]DeleteRange{1: cuts})
	var err error
	res := testing.Benchmark(func(b *testing.B) {
		d := New()
		for range b.N {
			if _, _, err = d.ItemsFromUpdateV1(u); err != nil {
				b.Fatal(err)
			}
		}
	})
	require.NoError(t, err) // b.Fatal does not fail t
	assert.Less(t, res.AllocedBytesPerOp(), int64(16<<20))
}
