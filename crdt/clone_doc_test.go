package crdt

import (
	"fmt"
	"math/rand"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func requireCloneMatches(t *testing.T, want, got *Doc) {
	t.Helper()
	require.Equal(t, EncodeStateAsUpdateV1(want, nil), EncodeStateAsUpdateV1(got, nil), "V1 state")
	require.Equal(t, EncodeStateAsUpdateV2(want, nil), EncodeStateAsUpdateV2(got, nil), "V2 state")
	require.Equal(t, want.PendingStats(), got.PendingStats(), "parked content")
}

func mustClone(t *testing.T, src *Doc, opts ...DocOption) *Doc {
	t.Helper()
	clone, err := CloneDoc(src, opts...)
	require.NoError(t, err)
	return clone
}

func TestUnit_CloneDoc_CopiesEveryType(t *testing.T) {
	for _, gc := range []bool{true, false} {
		t.Run(fmt.Sprintf("gc=%v", gc), func(t *testing.T) {
			src := New(WithClientID(1), WithGC(gc))
			text, arr, m, xml := src.GetText("t"), src.GetArray("a"), src.GetMap("m"), src.GetXmlFragment("x")
			src.Transact(func(txn *Transaction) {
				text.Insert(txn, 0, "héllo 🌍 world", nil)
				text.Format(txn, 0, 5, Attributes{"bold": true, "raw": []byte{1, 2}})
				arr.Insert(txn, 0, []any{int64(1), "two", []byte{3}, nil, map[string]any{"k": []any{0.1}}})
				m.Set(txn, "", "empty key")
				m.Set(txn, "gone", 1)
				nested := NewMapPrelim()
				m.Set(txn, "nested", nested)
				nested.Set(txn, "deep", true)
				el := NewYXmlElement("p")
				xml.Insert(txn, 0, el)
				el.SetAttribute(txn, "class", "c")
			})
			src.Transact(func(txn *Transaction) {
				text.Delete(txn, 1, 3)
				arr.Move(txn, 0, 3)
				m.Delete(txn, "gone")
				m.Delete(txn, "nested")
			})

			clone := mustClone(t, src, WithGC(gc))
			requireCloneMatches(t, src, clone)
			assert.Equal(t, text.ToDelta(), clone.GetText("t").ToDelta())
			assert.Equal(t, arr.ToSlice(), clone.GetArray("a").ToSlice())
			assert.Equal(t, xml.ToXML(), clone.GetXmlFragment("x").ToXML())
		})
	}
}

func TestUnit_CloneDoc_SharesNothingWithTheSource(t *testing.T) {
	src := New(WithClientID(1))
	m := src.GetMap("m")
	src.Transact(func(txn *Transaction) {
		m.Set(txn, "v", map[string]any{"a": "src", "b": []byte{1}})
	})
	fired := 0
	src.OnUpdate(func([]byte, any) { fired++ })
	before := EncodeStateAsUpdateV1(src, nil)

	clone := mustClone(t, src)
	assert.NotEqual(t, src.ClientID(), clone.ClientID(), "two editors must not share a client ID")
	assert.NotEqual(t, src.GUID(), clone.GUID())

	cm := clone.GetMap("m")
	clone.Transact(func(txn *Transaction) { cm.Set(txn, "w", 1) })
	assert.Equal(t, before, EncodeStateAsUpdateV1(src, nil))
	assert.Zero(t, fired, "the source's observers saw the clone")

	src.Transact(func(txn *Transaction) { m.Set(txn, "x", 1) })
	assert.False(t, clone.GetMap("m").Has("x"))

	require.NoError(t, ApplyUpdateV1(src, EncodeStateAsUpdateV1(clone, nil), nil))
	require.NoError(t, ApplyUpdateV1(clone, EncodeStateAsUpdateV1(src, nil), nil))
	requireCloneMatches(t, src, clone)

	before = EncodeStateAsUpdateV1(src, nil)
	v, _ := clone.GetMap("m").Get("v")
	v.(map[string]any)["a"] = "clone"
	v.(map[string]any)["b"].([]byte)[0] = 9
	assert.Equal(t, before, EncodeStateAsUpdateV1(src, nil), "changing a value read from the clone changed the source")
}

// parkedRoom holds "ab" and, parked behind a missing update, n one-letter
// inserts and one delete. fill is the missing update.
func parkedRoom(t *testing.T, n int, opts ...DocOption) (room *Doc, fill []byte) {
	t.Helper()
	editor := New(WithClientID(7))
	var updates [][]byte
	editor.OnUpdate(func(u []byte, _ any) { updates = append(updates, u) })
	text := editor.GetText("t")
	insert := func(at int, s string) {
		editor.Transact(func(txn *Transaction) { text.Insert(txn, at, s, nil) })
	}
	insert(0, "ab")
	insert(1, "XY")
	for range n {
		insert(0, "z")
	}
	editor.Transact(func(txn *Transaction) { text.Delete(txn, n+1, 1) })

	room = New(opts...)
	for i, u := range updates {
		if i != 1 {
			require.NoError(t, ApplyUpdateV1(room, u, nil))
		}
	}
	stats := room.PendingStats()
	require.Equal(t, n, stats.Items)
	require.Equal(t, 1, stats.DeleteRanges)
	return room, updates[1]
}

func TestUnit_CloneDoc_CarriesWhatIsParked(t *testing.T) {
	for _, outOfState := range []bool{false, true} {
		t.Run(fmt.Sprintf("outOfState=%v", outOfState), func(t *testing.T) {
			src, fill := parkedRoom(t, 3)
			src.SetParkedOutOfState(outOfState)
			clone := mustClone(t, src)
			assert.False(t, clone.ParkedOutOfState(), "a setting of the source, not its state")
			clone.SetParkedOutOfState(outOfState)
			requireCloneMatches(t, src, clone)

			require.NoError(t, ApplyUpdateV1(clone, fill, nil))
			assert.Equal(t, "zzzaYb", clone.GetText("t").ToString())
			assert.Zero(t, clone.PendingStats().Items+clone.PendingStats().DeleteRanges)
			assert.Equal(t, 3, src.PendingStats().Items, "the source still waits")
			require.NoError(t, ApplyUpdateV1(src, fill, nil))
			requireCloneMatches(t, src, clone)
		})
	}
}

// A merge of the parked items into the state would cut the one that overlaps.
func TestUnit_CloneDoc_KeepsParkedItemsThatOverlap(t *testing.T) {
	src := New()
	item := func(clock uint64, s string) []byte {
		return encodeStructStoreV2(map[ClientID][]*Item{7: {{
			ID:      ID{Client: 7, Clock: clock},
			Origin:  &ID{Client: 7, Clock: clock - 1},
			Content: NewContentString(s),
		}}}, newDeleteSet(), nil)
	}
	require.NoError(t, ApplyUpdateV2(src, item(6, "cd"), nil))
	require.NoError(t, ApplyUpdateV2(src, item(5, "bcde"), nil))
	require.Greater(t, len(src.store.pending.items), 1)
	clone := mustClone(t, src)
	requireCloneMatches(t, src, clone)
	for i, it := range src.store.pending.items {
		got := clone.store.pending.items[i]
		assert.NotSame(t, it, got)
		assert.Equal(t, it.ID, got.ID)
		assert.Equal(t, it.Content, got.Content)
	}
}

// Every client has one struct in the store and one parked behind a gap, so work
// per parked item that grows with either shows in the bytes allocated.
func TestUnit_CloneDoc_CostGrowsWithTheParkedItems(t *testing.T) {
	cost := func(n int) uint64 {
		groups := make(map[ClientID][]*Item, n)
		for i := range n {
			c := ClientID(i + 1)
			groups[c] = []*Item{
				{ID: ID{Client: c}, Content: NewContentDeleted(1), Deleted: true},
				{ID: ID{Client: c, Clock: 3}, Origin: &ID{Client: c, Clock: 2}, Content: NewContentString("a")},
			}
		}
		src := New()
		require.NoError(t, ApplyUpdateV2(src, encodeStructStoreV2(groups, newDeleteSet(), nil), nil))
		require.Equal(t, n, src.PendingStats().Items)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		clone := mustClone(t, src)
		runtime.ReadMemStats(&after)
		require.Equal(t, src.PendingStats(), clone.PendingStats())
		return after.TotalAlloc - before.TotalAlloc
	}
	small, large := cost(500), cost(4000)
	assert.Less(t, large, 16*small, "for 8 times the items")
}

// The drain that filled the gap stopped at its scan bound with 16 items parked
// that wait for nothing, so only a retry the clone must know of places them.
func TestUnit_CloneDoc_RetriesWhatAScanBoundHeldBack(t *testing.T) {
	const l, n, bound = 200, 20, 1_000
	src := boundTo(t, EncodeStateAsUpdateV1(chainedList(t, l), nil), bound)
	for _, update := range [][]byte{originAtTheStartFrom(1, n), originAtTheStartFrom(0, 1)} {
		_, _, err := ApplyUpdateV1With(src, update, fromAClient, optsFor(src, fromAClient))
		require.NoError(t, err)
	}
	require.Equal(t, 16, src.PendingStats().Items)

	clone := mustClone(t, src)
	requireCloneMatches(t, src, clone)
	require.NoError(t, ApplyUpdateV1(clone, editFrom(11), nil))
	assert.Zero(t, clone.PendingStats().Items)
	requireText(t, clone, l, n+1)
	assert.Equal(t, 16, src.PendingStats().Items)
}

func TestUnit_CloneDoc_CarriesMoreStructsThanASmallUpdateMay(t *testing.T) {
	src := New(WithClientID(1), WithGC(false))
	structs := make([]*Item, minItemLimit+1)
	for i := range structs {
		structs[i] = &Item{ID: ID{Client: 1, Clock: uint64(i)}, Content: NewContentDeleted(1), Deleted: true}
	}
	src.store.clients[1] = structs
	// Equal structs compress to an update no peer may send.
	require.ErrorIs(t, ApplyUpdateV2(New(), EncodeStateAsUpdateV2(src, nil), nil), ErrInvalidUpdate)
	clone := mustClone(t, src)
	assert.Equal(t, src.StateVector(), clone.StateVector())
}

func TestUnit_CloneDoc_ItsCapRefusesOnlyWhatComesLater(t *testing.T) {
	src, fill := parkedRoom(t, 5)
	clone := mustClone(t, src, WithMaxPendingItems(2))
	requireCloneMatches(t, src, clone)

	other := New(WithClientID(9))
	otherText := other.GetText("t")
	var last []byte
	other.OnUpdate(func(u []byte, _ any) { last = u })
	for range 2 {
		other.Transact(func(txn *Transaction) { otherText.Insert(txn, 0, "q", nil) })
	}
	require.ErrorIs(t, ApplyUpdateV1(clone, last, nil), ErrInvalidUpdate)
	require.NoError(t, ApplyUpdateV1(clone, fill, nil))
	assert.Equal(t, "zzzzzaYb", clone.GetText("t").ToString())
}

// One editor bolds what the other deletes, which leaves src redundant markers
// that an ordinary apply of its state deletes.
func TestUnit_CloneDoc_KeepsRedundantFormatMarkers(t *testing.T) {
	a, b := New(WithClientID(2)), New(WithClientID(3))
	am, bm := a.GetMap("m"), b.GetMap("m")
	at := NewTextPrelim()
	a.Transact(func(txn *Transaction) {
		am.Set(txn, "t", at)
		at.Insert(txn, 0, "abcdef", nil)
	})
	require.NoError(t, ApplyUpdateV1(b, EncodeStateAsUpdateV1(a, nil), nil))
	v, _ := bm.Get("t")
	bt := v.(*YText)
	a.Transact(func(txn *Transaction) { at.Delete(txn, 0, 5) })
	b.Transact(func(txn *Transaction) { bt.Format(txn, 4, 1, Attributes{"bold": true}) })
	src := New(WithClientID(1), WithFormatCleanup(false))
	require.NoError(t, ApplyUpdateV1(src, EncodeStateAsUpdateV1(a, nil), nil))
	require.NoError(t, ApplyUpdateV1(src, EncodeStateAsUpdateV1(b, nil), nil))

	applied := New()
	require.NoError(t, ApplyUpdateV1(applied, EncodeStateAsUpdateV1(src, nil), nil))
	require.NotEqual(t, EncodeStateAsUpdateV1(src, nil), EncodeStateAsUpdateV1(applied, nil), "the cleanup has something to delete")

	clone := mustClone(t, src)
	requireCloneMatches(t, src, clone)
	assert.False(t, clone.noFormatCleanup, "the clone's own setting comes back")
	assert.True(t, mustClone(t, src, WithFormatCleanup(false)).noFormatCleanup)
}

func TestUnit_CloneDoc_ReadsOneStateBesideEdits(t *testing.T) {
	src := New(WithClientID(1))
	m := src.GetMap("m")
	src.Transact(func(txn *Transaction) { m.Set(txn, "a", 0); m.Set(txn, "b", 0) })
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= 300; i++ {
			src.Transact(func(txn *Transaction) { m.Set(txn, "a", i); m.Set(txn, "b", i) })
		}
	}()
	for range 50 {
		got := mustClone(t, src).GetMap("m").Entries()
		assert.Equal(t, got["a"], got["b"])
	}
	wg.Wait()
}

// Random edits by three editors, delivered to src with gaps and out of order.
func TestUnit_CloneDoc_RandomRoomsMatchAndConverge(t *testing.T) {
	parked := 0
	for seed := int64(0); seed < 400; seed++ {
		rng := rand.New(rand.NewSource(seed))
		var log [][]byte
		editors := make([]*Doc, 3)
		for i := range editors {
			editors[i] = New(WithClientID(ClientID(i + 1)))
			editors[i].OnUpdate(func(u []byte, _ any) { log = append(log, u) })
		}
		for range 40 {
			d := editors[rng.Intn(3)]
			text, arr, m := d.GetText("t"), d.GetArray("a"), d.GetMap("m")
			d.Transact(func(txn *Transaction) {
				switch op := rng.Intn(7); {
				case op == 1 && text.Len() > 1:
					text.Delete(txn, rng.Intn(text.Len()-1), 1)
				case op == 2 && text.Len() > 1:
					text.Format(txn, rng.Intn(text.Len()-1), 1, Attributes{"b": rng.Intn(2) == 0})
				case op == 3:
					arr.Insert(txn, rng.Intn(arr.Len()+1), []any{rng.Intn(9), "s"})
				case op == 4 && arr.Len() > 1:
					arr.Move(txn, rng.Intn(arr.Len()), rng.Intn(arr.Len()))
				case op == 5:
					m.Set(txn, string(rune('a'+rng.Intn(3))), rng.Intn(9))
				default:
					text.Insert(txn, rng.Intn(text.Len()+1), "xyz", nil)
				}
			})
			if rng.Intn(4) == 0 {
				from, to := editors[rng.Intn(3)], editors[rng.Intn(3)]
				if from != to {
					require.NoError(t, ApplyUpdateV1(to, EncodeStateAsUpdateV1(from, nil), nil))
				}
			}
		}
		rng.Shuffle(len(log), func(i, j int) { log[i], log[j] = log[j], log[i] })
		src := New(WithClientID(50), WithFormatCleanup(false))
		src.GetText("t")
		cut := rng.Intn(len(log))
		for _, u := range log[:cut] {
			require.NoError(t, ApplyUpdateV1(src, u, nil))
		}
		if s := src.PendingStats(); s.Items+s.DeleteRanges > 0 {
			parked++
		}
		clone := mustClone(t, src, WithFormatCleanup(false))
		require.Equal(t, src.PendingStats(), clone.PendingStats(), "seed %d", seed)
		require.Equal(t, src.GetText("t").ToDelta(), clone.GetText("t").ToDelta(), "seed %d", seed)
		require.Equal(t, src.GetArray("a").ToSlice(), clone.GetArray("a").ToSlice(), "seed %d", seed)
		require.Equal(t, EncodeStateAsUpdateV1(src, nil), EncodeStateAsUpdateV1(clone, nil), "seed %d", seed)
		for _, u := range log[cut:] {
			require.NoError(t, ApplyUpdateV1(src, u, nil))
			require.NoError(t, ApplyUpdateV1(clone, u, nil))
		}
		require.Zero(t, clone.PendingStats().Items, "seed %d", seed)
		require.Equal(t, src.GetText("t").ToDelta(), clone.GetText("t").ToDelta(), "seed %d", seed)
		require.Equal(t, src.GetArray("a").ToSlice(), clone.GetArray("a").ToSlice(), "seed %d", seed)
		require.Equal(t, src.GetMap("m").Entries(), clone.GetMap("m").Entries(), "seed %d", seed)
	}
	require.Greater(t, parked, 200, "the rooms must often hold something parked")
}
