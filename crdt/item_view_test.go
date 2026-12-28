package crdt

import (
	"math/rand"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func itemViewDoc(t *testing.T) *Doc {
	t.Helper()
	d := New(WithClientID(1))
	txt := d.GetText("t")
	a := d.GetArray("a")
	d.Transact(func(tx *Transaction) {
		txt.Insert(tx, 0, "hello", nil)
		a.PushType(tx, NewTextPrelim())
	})
	nested := a.Get(0).(*YText)
	d.Transact(func(tx *Transaction) {
		nested.Insert(tx, 0, "x", nil)
		txt.Delete(tx, 1, 2)
	})
	return d
}

func TestUnit_ItemsFromUpdateV1(t *testing.T) {
	d := itemViewDoc(t)
	views, ds, err := New().ItemsFromUpdateV1(d.EncodeStateAsUpdate())
	require.NoError(t, err)
	byClock := map[uint64]ItemView{}
	for _, v := range views {
		byClock[v.ID.Clock] = v
	}

	assert.Equal(t, "t", byClock[0].ParentName)
	assert.Equal(t, "h", byClock[0].Content.(*ContentString).Str)
	assert.Equal(t, uint64(2), byClock[1].Length)
	assert.Equal(t, &ID{Client: 1, Clock: 2}, byClock[3].Origin)
	assert.Equal(t, "t", byClock[3].ParentName)
	assert.Equal(t, "a", byClock[5].ParentName)
	assert.IsType(t, &ContentType{}, byClock[5].Content)
	assert.Equal(t, &ID{Client: 1, Clock: 5}, byClock[6].ParentID)
	assert.Empty(t, byClock[6].ParentName)
	assert.True(t, ds.IsDeleted(ID{Client: 1, Clock: 2}))
	assert.False(t, ds.IsDeleted(ID{Client: 1, Clock: 3}))

	_, _, err = New().ItemsFromUpdateV1([]byte{0xff})
	assert.Error(t, err)
}

func TestUnit_Doc_Item(t *testing.T) {
	d := itemViewDoc(t)

	v, ok := d.Item(ID{Client: 1, Clock: 4})
	require.True(t, ok)
	assert.Equal(t, ID{Client: 1, Clock: 3}, v.ID)
	assert.Equal(t, uint64(2), v.Length)
	assert.Equal(t, "t", v.ParentName)
	assert.Equal(t, "lo", v.Content.(*ContentString).Str)
	assert.False(t, v.Deleted)

	v.Origin.Clock = 99
	v.Content.Splice(1)
	again, _ := d.Item(ID{Client: 1, Clock: 3})
	assert.Equal(t, &ID{Client: 1, Clock: 2}, again.Origin)
	assert.Equal(t, "lo", d.GetText("t").ToString()[1:])

	del, ok := d.Item(ID{Client: 1, Clock: 1})
	require.True(t, ok)
	assert.True(t, del.Deleted)

	nested, ok := d.Item(ID{Client: 1, Clock: 6})
	require.True(t, ok)
	assert.Equal(t, &ID{Client: 1, Clock: 5}, nested.ParentID)

	_, ok = d.Item(ID{Client: 2, Clock: 0})
	assert.False(t, ok)
}

func TestUnit_Doc_IndexOf_Text(t *testing.T) {
	d := New(WithClientID(1))
	txt := d.GetText("t")
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 2000; i++ {
		d.Transact(func(tx *Transaction) {
			n := txt.Len()
			if n > 0 && r.Intn(4) == 0 {
				txt.Delete(tx, r.Intn(n), 1)
				return
			}
			txt.Insert(tx, r.Intn(n+1), "ab", nil)
		})
	}
	at := txt.baseType()
	require.NotEmpty(t, at.markers)

	want := 0
	for item := at.start; item != nil; item = item.Right {
		for off := 0; off < item.Content.Len(); off++ {
			idx, ok := d.IndexOf(ID{Client: item.ID.Client, Clock: item.ID.Clock + uint64(off)})
			if item.Deleted {
				assert.False(t, ok)
				continue
			}
			require.True(t, ok)
			require.Equal(t, want, idx)
			want++
		}
	}
	_, ok := d.IndexOf(ID{Client: 2, Clock: 0})
	assert.False(t, ok)
}

func TestUnit_Doc_IndexOf_Move(t *testing.T) {
	d := New(WithClientID(1))
	a := d.GetArray("a")
	d.Transact(func(tx *Transaction) { a.Push(tx, []any{0, 1, 2, 3}) })
	d.Transact(func(tx *Transaction) { a.Move(tx, 0, 3) })

	for pos, v := range a.ToSlice() {
		idx, ok := d.IndexOf(ID{Client: 1, Clock: uint64(v.(int64))})
		if v.(int64) == 0 {
			assert.False(t, ok, "moved item")
			continue
		}
		require.True(t, ok)
		assert.Equal(t, pos, idx)
	}
}

func TestUnit_Doc_ItemIndexOf_Race(t *testing.T) {
	d := New(WithClientID(1))
	txt := d.GetText("t")
	d.Transact(func(tx *Transaction) { txt.Insert(tx, 0, "seed", nil) })
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			d.Transact(func(tx *Transaction) { txt.Insert(tx, i%3, "z", nil) })
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			d.Item(ID{Client: 1, Clock: uint64(i)})
			d.IndexOf(ID{Client: 1, Clock: uint64(i)})
		}
	}()
	wg.Wait()
}

func TestUnit_ItemsFromUpdateV1_NestedOriginChain(t *testing.T) {
	d := New(WithClientID(1))
	a := d.GetArray("a")
	d.Transact(func(tx *Transaction) {
		a.PushType(tx, NewTextPrelim())
		a.PushType(tx, NewMapPrelim())
	})
	txt := a.Get(0).(*YText)
	m := a.Get(1).(*YMap)
	d.Transact(func(tx *Transaction) { txt.Insert(tx, 0, "ab", nil) })
	d.Transact(func(tx *Transaction) { txt.Insert(tx, 1, "X", nil) })
	d.Transact(func(tx *Transaction) { m.Set(tx, "k", 1) })
	d.Transact(func(tx *Transaction) { m.Set(tx, "k", 2) })

	views, _, err := New().ItemsFromUpdateV1(d.EncodeStateAsUpdate())
	require.NoError(t, err)
	textID := &ID{Client: 1, Clock: 0}
	mapID := &ID{Client: 1, Clock: 1}
	var chars, values int
	for _, v := range views {
		switch v.Content.(type) {
		case *ContentString:
			chars += int(v.Length)
			assert.Equal(t, textID, v.ParentID, "item %v", v.ID)
			assert.Empty(t, v.ParentName)
		case *ContentAny:
			values++
			assert.NotNil(t, v.Origin, "replacement value inherits its parent")
			assert.Equal(t, mapID, v.ParentID, "item %v", v.ID)
			require.NotNil(t, v.ParentSub, "item %v", v.ID)
			assert.Equal(t, "k", *v.ParentSub)
		}
	}
	assert.Equal(t, 3, chars)
	assert.Equal(t, 1, values)
}

func TestUnit_Doc_IndexOf_XmlAttributes(t *testing.T) {
	d := New(WithClientID(1))
	f := d.GetXmlFragment("x")
	el := NewYXmlElement("p")
	d.Transact(func(tx *Transaction) { f.InsertElement(tx, 0, el) })
	first, second := NewYXmlElement("a"), NewYXmlElement("b")
	d.Transact(func(tx *Transaction) { el.InsertElement(tx, 0, first) })
	d.Transact(func(tx *Transaction) { el.SetAttribute(tx, "k", "v") })
	d.Transact(func(tx *Transaction) { el.InsertElement(tx, 1, second) })
	d.Transact(func(tx *Transaction) { el.SetAttribute(tx, "j", "w") })

	idx, ok := d.IndexOf(first.baseType().item.ID)
	require.True(t, ok)
	assert.Equal(t, 0, idx)
	idx, ok = d.IndexOf(second.baseType().item.ID)
	require.True(t, ok)
	assert.Equal(t, 1, idx)

	attr := el.baseType().itemMap["k"]
	require.NotNil(t, attr)
	_, ok = d.IndexOf(attr.ID)
	assert.False(t, ok)
}

func TestUnit_Doc_Item_Neighbours(t *testing.T) {
	d := New(WithClientID(1))
	txt := d.GetText("t")
	d.Transact(func(tx *Transaction) { txt.Insert(tx, 0, "hello", nil) })
	d.Transact(func(tx *Transaction) { txt.Insert(tx, 2, "X", nil) })

	x, ok := d.Item(ID{Client: 1, Clock: 5})
	require.True(t, ok)
	assert.Equal(t, &ID{Client: 1, Clock: 1}, x.Left, "last ID of \"he\"")
	assert.Equal(t, &ID{Client: 1, Clock: 2}, x.Right, "first ID of \"llo\"")

	head, _ := d.Item(ID{Client: 1, Clock: 0})
	assert.Nil(t, head.Left)
	assert.Equal(t, &ID{Client: 1, Clock: 5}, head.Right)
	tail, _ := d.Item(ID{Client: 1, Clock: 4})
	assert.Nil(t, tail.Right)

	views, _, err := New().ItemsFromUpdateV1(d.EncodeStateAsUpdate())
	require.NoError(t, err)
	for _, v := range views {
		assert.Nil(t, v.Left)
		assert.Nil(t, v.Right)
	}
}

func TestUnit_ItemsFromUpdateV1_DeletedFlag(t *testing.T) {
	for _, gc := range []bool{false, true} {
		d := New(WithClientID(1), WithGC(gc))
		txt := d.GetText("t")
		d.Transact(func(tx *Transaction) { txt.Insert(tx, 0, "hello", nil) })
		d.Transact(func(tx *Transaction) { txt.Delete(tx, 1, 3) })

		views, _, err := New().ItemsFromUpdateV1(d.EncodeStateAsUpdate())
		require.NoError(t, err)
		for clock := uint64(0); clock < 5; clock++ {
			var covered *ItemView
			for i := range views {
				v := &views[i]
				if v.ID.Clock <= clock && clock < v.ID.Clock+v.Length {
					covered = v
					break
				}
			}
			require.NotNil(t, covered, "clock %d", clock)
			if clock == 0 || clock == 4 {
				assert.False(t, covered.Deleted, "clock %d", clock)
			} else {
				assert.True(t, covered.Deleted, "clock %d", clock)
			}
		}
	}
}

func TestUnit_ItemsFromUpdateV1_OriginInDoc(t *testing.T) {
	c1 := New(WithClientID(1))
	t1 := c1.GetText("t")
	c1.Transact(func(tx *Transaction) { t1.Insert(tx, 0, "a", nil) })
	u1 := c1.EncodeStateAsUpdate()

	c2 := New(WithClientID(2))
	t2 := c2.GetText("t")
	c2.Transact(func(tx *Transaction) { t2.Insert(tx, 0, "R", nil) })
	u2 := c2.EncodeStateAsUpdate()

	c3 := New(WithClientID(3))
	require.NoError(t, ApplyUpdateV1(c3, u1, nil))
	require.NoError(t, ApplyUpdateV1(c3, u2, nil))
	t3 := c3.GetText("t")
	require.Equal(t, "aR", t3.ToString())
	c3.Transact(func(tx *Transaction) { t3.Insert(tx, 1, "X", nil) })
	require.Equal(t, "aXR", t3.ToString())

	diff := EncodeStateAsUpdateV1(c3, StateVector{1: 1})
	server := New(WithClientID(9))
	require.NoError(t, ApplyUpdateV1(server, u1, nil))
	views, _, err := server.ItemsFromUpdateV1(diff)
	require.NoError(t, err)
	var x *ItemView
	for i := range views {
		v := &views[i]
		assert.NotEqual(t, ID{Client: 1, Clock: 0}, v.ID, "left origin item must be absent")
		if v.ID.Client == 3 {
			x = v
		}
	}
	require.NotNil(t, x)
	assert.True(t, x.ParentKnown)
	assert.Equal(t, "t", x.ParentName)

	views, _, err = New().ItemsFromUpdateV1(diff)
	require.NoError(t, err)
	for _, v := range views {
		if v.ID.Client == 3 {
			assert.False(t, v.ParentKnown, "the origin is in neither the doc nor the update")
		}
	}
}

func TestUnit_Doc_Item_NestedAndSubdocContent(t *testing.T) {
	d := New(WithClientID(1))
	arr := d.GetArray("a")
	sub := New(WithClientID(99))
	subTxt := sub.GetText("s")
	sub.Transact(func(tx *Transaction) { subTxt.Insert(tx, 0, "subdoc text", nil) })

	d.Transact(func(tx *Transaction) {
		arr.PushType(tx, NewMapPrelim())
	})
	m := arr.Get(0).(*YMap)
	d.Transact(func(tx *Transaction) {
		m.Set(tx, "k", "v")
		m.Set(tx, "sub", sub)
	})

	v0, ok := d.Item(ID{Client: 1, Clock: 0})
	require.True(t, ok)
	ct, ok := v0.Content.(*ContentType)
	require.True(t, ok)
	got, ok := ct.Type.owner.(*YMap).Get("k")
	require.True(t, ok)
	assert.Equal(t, "v", got)

	var v1 ItemView
	for clock := uint64(1); clock < 10; clock++ {
		candidate, found := d.Item(ID{Client: 1, Clock: clock})
		if found {
			if _, isDoc := candidate.Content.(*ContentDoc); isDoc {
				v1 = candidate
				break
			}
		}
	}
	require.NotNil(t, v1.Content)
	cd := v1.Content.(*ContentDoc)
	assert.Equal(t, "subdoc text", cd.Doc.GetText("s").ToString())
}

func TestUnit_ItemsFromUpdateV1_PartialDelete(t *testing.T) {
	cases := []struct {
		name     string
		from     int
		to       int
		want     []ItemView
		wantText []string
	}{
		{
			name: "prefix",
			from: 0, to: 3,
			want: []ItemView{
				{ID: ID{Client: 1, Clock: 0}, Length: 3, Deleted: true},
				{ID: ID{Client: 1, Clock: 3}, Length: 2, Origin: &ID{Client: 1, Clock: 2}},
			},
			wantText: []string{"hel", "lo"},
		},
		{
			name: "interior",
			from: 1, to: 3,
			want: []ItemView{
				{ID: ID{Client: 1, Clock: 0}, Length: 1},
				{ID: ID{Client: 1, Clock: 1}, Length: 2, Origin: &ID{Client: 1, Clock: 0}, Deleted: true},
				{ID: ID{Client: 1, Clock: 3}, Length: 2, Origin: &ID{Client: 1, Clock: 2}},
			},
			wantText: []string{"h", "el", "lo"},
		},
		{
			name: "suffix",
			from: 2, to: 5,
			want: []ItemView{
				{ID: ID{Client: 1, Clock: 0}, Length: 2},
				{ID: ID{Client: 1, Clock: 2}, Length: 3, Origin: &ID{Client: 1, Clock: 1}, Deleted: true},
			},
			wantText: []string{"he", "llo"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d1 := New(WithClientID(1))
			t1 := d1.GetText("t")
			d1.Transact(func(tx *Transaction) { t1.Insert(tx, 0, "hello", nil) })
			uInsert := d1.EncodeStateAsUpdate()

			d2 := New(WithClientID(2))
			require.NoError(t, ApplyUpdateV1(d2, uInsert, nil))
			t2 := d2.GetText("t")
			d2.Transact(func(tx *Transaction) { t2.Delete(tx, tc.from, tc.to-tc.from) })
			uDelete := EncodeStateAsUpdateV1(d2, d2.StateVector())

			merged, err := MergeUpdatesV1(uInsert, uDelete)
			require.NoError(t, err)
			views, _, err := New().ItemsFromUpdateV1(merged)
			require.NoError(t, err)
			require.Len(t, views, len(tc.want))
			for i, want := range tc.want {
				assert.Equal(t, want.ID, views[i].ID)
				assert.Equal(t, want.Length, views[i].Length)
				assert.Equal(t, want.Deleted, views[i].Deleted)
				assert.Equal(t, want.Origin, views[i].Origin)
				assert.Equal(t, tc.wantText[i], views[i].Content.(*ContentString).Str)
			}
		})
	}

	t.Run("multi-value array interior", func(t *testing.T) {
		d1 := New(WithClientID(1))
		a1 := d1.GetArray("a")
		d1.Transact(func(tx *Transaction) { a1.Push(tx, []any{"a", "b", "c", "d", "e"}) })
		uInsert := d1.EncodeStateAsUpdate()

		d2 := New(WithClientID(2))
		require.NoError(t, ApplyUpdateV1(d2, uInsert, nil))
		a2 := d2.GetArray("a")
		d2.Transact(func(tx *Transaction) { a2.Delete(tx, 1, 2) })
		uDelete := EncodeStateAsUpdateV1(d2, d2.StateVector())

		merged, err := MergeUpdatesV1(uInsert, uDelete)
		require.NoError(t, err)
		views, _, err := New().ItemsFromUpdateV1(merged)
		require.NoError(t, err)
		require.Len(t, views, 3)
		assert.Equal(t, []any{"a"}, views[0].Content.(*ContentAny).Vals)
		assert.False(t, views[0].Deleted)
		assert.Equal(t, []any{"b", "c"}, views[1].Content.(*ContentAny).Vals)
		assert.True(t, views[1].Deleted)
		assert.Equal(t, []any{"d", "e"}, views[2].Content.(*ContentAny).Vals)
		assert.False(t, views[2].Deleted)
	})
}

func TestUnit_ItemsFromUpdateV1_SplitKeepsOriginLookup(t *testing.T) {
	d1 := New(WithClientID(1))
	t1 := d1.GetText("t")
	d1.Transact(func(tx *Transaction) {
		t1.Insert(tx, 0, "hello", nil)
		t1.InsertEmbed(tx, 5, map[string]any{"kind": "image"}, nil)
	})
	uInsert := d1.EncodeStateAsUpdate()

	d2 := New(WithClientID(2))
	require.NoError(t, ApplyUpdateV1(d2, uInsert, nil))
	t2 := d2.GetText("t")
	d2.Transact(func(tx *Transaction) { t2.Delete(tx, 0, 3) })
	uDelete := EncodeStateAsUpdateV1(d2, d2.StateVector())

	merged, err := MergeUpdatesV1(uInsert, uDelete)
	require.NoError(t, err)
	views, _, err := New().ItemsFromUpdateV1(merged)
	require.NoError(t, err)
	var embed *ItemView
	for i := range views {
		if _, ok := views[i].Content.(*ContentEmbed); ok {
			embed = &views[i]
			break
		}
	}
	require.NotNil(t, embed)
	assert.Equal(t, "t", embed.ParentName)
}

func TestUnit_SplitAtDeletes_ZeroLengthRange(t *testing.T) {
	item := &Item{ID: ID{Client: 1, Clock: 0}, Content: NewContentString("hello")}
	base := newItemView(item, item.Content)
	pieces, next := splitAtDeletes(item, base, []DeleteRange{{Clock: 2, Len: 0}}, 0)
	require.Len(t, pieces, 1)
	assert.Equal(t, uint64(5), pieces[0].Length)
	assert.False(t, pieces[0].Deleted)
	assert.Equal(t, "hello", pieces[0].Content.(*ContentString).Str)
	assert.Equal(t, 1, next)
}

func TestUnit_SplitAtDeletes_SlicePieces(t *testing.T) {
	var ranges []DeleteRange
	for clock := uint64(1); clock < 8; clock += 2 {
		ranges = append(ranges, DeleteRange{Clock: clock, Len: 1})
	}
	for _, content := range []Content{
		NewContentAny(0, 1, 2, 3, 4, 5, 6, 7),
		NewContentJSON(0, 1, 2, 3, 4, 5, 6, 7),
	} {
		item := &Item{ID: ID{Client: 1, Clock: 0}, Content: content}
		pieces, _ := splitAtDeletes(item, newItemView(item, content), ranges, 0)
		require.Len(t, pieces, 8)
		for i, p := range pieces {
			assert.Equal(t, i%2 == 1, p.Deleted)
			switch vals := p.Content.(type) {
			case *ContentAny:
				assert.Equal(t, []any{int64(i)}, vals.Vals)
				assert.Equal(t, len(vals.Vals), cap(vals.Vals))
			case *ContentJSON:
				assert.Equal(t, []any{i}, vals.Vals)
				assert.Equal(t, len(vals.Vals), cap(vals.Vals))
			}
		}
		assert.Equal(t, 8, item.Content.Len())
	}
}
