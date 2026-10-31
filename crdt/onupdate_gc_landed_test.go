package crdt

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// A failed apply's landed bytes are encoded at commit, after the GC and the
// end-of-transaction merges, as OnUpdate's are: they are OnUpdate's bytes plus
// the structs the apply left parked. With GC on, the map entry the apply both
// integrated and overwrote goes out as a tombstone in both.
func TestUnit_ApplyUpdateV1Landed_EncodedAfterGC(t *testing.T) {
	for _, gc := range []bool{true, false} {
		t.Run(map[bool]string{true: "GC on", false: "GC off"}[gc], func(t *testing.T) { landedEqualsOnUpdate(t, gc) })
	}
}

func landedEqualsOnUpdate(t *testing.T, gc bool) {
	author := newTestDoc(1)
	am := author.GetMap("m")
	author.Transact(func(txn *Transaction) { am.Set(txn, "nested", NewMapPrelim()) })
	editor := New(WithClientID(7), WithGC(false))
	require.NoError(t, ApplyUpdateV1(editor, EncodeStateAsUpdateV1(author, nil), nil))
	v, _ := editor.GetMap("m").Get("nested")
	nested := v.(*YMap)
	ek := editor.GetMap("k")
	before := editor.StateVector()
	editor.Transact(func(txn *Transaction) { ek.Set(txn, "a", "first") })
	editor.Transact(func(txn *Transaction) { ek.Set(txn, "a", "second") })
	beforeParked := editor.StateVector()
	editor.Transact(func(txn *Transaction) {
		for i := range 4 {
			nested.Set(txn, "e"+strconv.Itoa(i), i) // parks: the room lacks nested
		}
	})
	// Cut short in its delete set, so its structs integrate before it fails.
	cut := EncodeStateAsUpdateV1(editor, before)
	cut = cut[:len(cut)-1]

	room := New(WithClientID(100), WithGC(gc))
	room.GetMap("k")
	var published [][]byte
	room.OnUpdate(func(u []byte, _ any) { published = append(published, u) })
	landed, err := ApplyUpdateV1Landed(room, cut, nil)
	require.ErrorIs(t, err, ErrInvalidUpdate)
	v, _ = room.GetMap("k").Get("a")
	require.Equal(t, "second", v, "the overwrite integrated")
	require.Len(t, published, 1)
	// Both sides go through the merge, which writes each struct's info as Yjs's
	// mergeUpdates does.
	parked := EncodeStateAsUpdateV1(editor, beforeParked)
	want, err := MergeUpdatesV1(published[0], parked)
	require.NoError(t, err)
	got, err := MergeUpdatesV1(landed, parked)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, 4, room.PendingStats().Items)
}

// TestUnit_ApplyUpdateV1Landed_SuccessAllocatesNoMoreThanApply checks that a
// successful ApplyUpdateV1Landed allocates no more than ApplyUpdateV1: only a
// failed apply needs a place for its landed bytes.
func TestUnit_ApplyUpdateV1Landed_SuccessAllocatesNoMoreThanApply(t *testing.T) {
	author := newTestDoc(1)
	txt := author.GetText("t")
	author.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "abc", nil) })
	update := EncodeStateAsUpdateV1(author, nil)
	// The fewest over a few measurements: a GC cycle or another goroutine
	// during one measurement only adds allocations to it.
	fewest := func(f func()) float64 {
		n := testing.AllocsPerRun(50, f)
		for range 4 {
			n = min(n, testing.AllocsPerRun(50, f))
		}
		return n
	}
	apply := fewest(func() {
		require.NoError(t, ApplyUpdateV1(newTestDoc(2), update, nil))
	})
	landed := fewest(func() {
		_, err := ApplyUpdateV1Landed(newTestDoc(2), update, nil)
		require.NoError(t, err)
	})
	// Both sides allocate the same without the race detector, which measures
	// them exactly. Under -race the count moves by one either way whatever
	// the sample, so one is noise; a landed that really costs more costs
	// several.
	require.LessOrEqual(t, landed, apply+1)
}
