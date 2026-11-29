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
	views, ds, err := ItemsFromUpdateV1(d.EncodeStateAsUpdate())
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

	_, _, err = ItemsFromUpdateV1([]byte{0xff})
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

	views, _, err := ItemsFromUpdateV1(d.EncodeStateAsUpdate())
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

	views, _, err := ItemsFromUpdateV1(d.EncodeStateAsUpdate())
	require.NoError(t, err)
	for _, v := range views {
		assert.Nil(t, v.Left)
		assert.Nil(t, v.Right)
	}
}
