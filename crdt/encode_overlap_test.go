package crdt

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A client's struct that starts inside an earlier one is written from where the
// earlier one ends, so no struct is given a clock it does not hold.
func TestUnit_EncodeStructStoreV1_WritesAnOverlappedStructFromWhereTheEarlierEnds(t *testing.T) {
	typed := func(s string) *Item {
		d := New(WithClientID(1))
		txt := d.GetText("t")
		d.Transact(func(txn *Transaction) { txt.Insert(txn, 0, s, nil) })
		return d.store.clients[1][0]
	}
	short, long := typed("abcd"), typed("abcdef")
	update := encodeStructStoreV1(map[ClientID][]*Item{1: {short, long}}, newDeleteSet(), nil)

	got := New()
	require.NoError(t, ApplyUpdateV1(got, update, nil))
	require.Equal(t, "abcdef", got.GetText("t").ToString())
	require.Equal(t, uint64(6), got.StateVector().Clock(1))
	require.Zero(t, got.PendingStats().Items)
}
