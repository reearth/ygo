package crdt

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/encoding"
)

// longStructs encodes a V1 update of client 9's structs of these lengths from
// clock 0, GC structs for tag 0 and a run of deleted items for wireDeleted.
func longStructs(tag byte, lengths ...uint64) []byte {
	return encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(1) // clients
		enc.WriteVarUint(uint64(len(lengths)))
		enc.WriteVarUint(9)
		enc.WriteVarUint(0)
		clock := uint64(0)
		for i, length := range lengths {
			switch {
			case tag == 0:
				enc.WriteUint8(tag)
			case i == 0:
				enc.WriteUint8(tag)
				enc.WriteVarUint(1) // a named root follows
				enc.WriteVarString("body")
			default:
				enc.WriteUint8(tag | flagHasOrigin)
				enc.WriteVarUint(9)
				enc.WriteVarUint(clock - 1)
			}
			enc.WriteVarUint(length)
			clock += length
		}
		enc.WriteVarUint(0) // delete set
	})
}

// requireReloads checks that doc's state loads from V1, from V2 and as a clone.
func requireReloads(t *testing.T, doc *Doc) {
	t.Helper()
	state := EncodeStateAsUpdateV1(doc, nil)
	fromV1, fromV2 := New(), New()
	require.NoError(t, ApplyUpdateV1(fromV1, state, nil))
	require.NoError(t, ApplyUpdateV2(fromV2, EncodeStateAsUpdateV2(doc, nil), nil))
	clone, err := CloneDoc(doc)
	require.NoError(t, err)
	for _, got := range []*Doc{fromV1, fromV2, clone} {
		require.Equal(t, doc.StateVector(), got.StateVector())
		require.Equal(t, doc.PendingStats(), got.PendingStats())
		require.Equal(t, state, EncodeStateAsUpdateV1(got, nil))
	}
}

// TestUnit_LongStructV1_LengthPastInt checks that V1 refuses a struct longer
// than an int holds, and never cuts its length short.
func TestUnit_LongStructV1_LengthPastInt(t *testing.T) {
	const length = 1<<32 + 5
	for _, tag := range []byte{0, wireDeleted} {
		t.Run(fmt.Sprintf("tag %d", tag), func(t *testing.T) {
			update := longStructs(tag, length)
			doc := New()
			err := ApplyUpdateV1(doc, update, nil)
			_, mergeErr := MergeUpdatesV1(update)
			if math.MaxInt == math.MaxInt32 {
				require.ErrorIs(t, err, ErrInvalidUpdate)
				require.ErrorIs(t, mergeErr, ErrInvalidUpdate)
				require.Empty(t, doc.StateVector())
				return
			}
			require.NoError(t, err)
			require.NoError(t, mergeErr)
			require.Equal(t, StateVector{9: length}, doc.StateVector())
		})
	}
}

// TestUnit_LongStructV1_JoinPastInt checks that structs whose lengths add up to
// more than an int holds are not joined into one of a negative length.
func TestUnit_LongStructV1_JoinPastInt(t *testing.T) {
	for _, tag := range []byte{0, wireDeleted} {
		for _, lengths := range [][]uint64{{math.MaxInt32, 1}, {1 << 30, 1 << 30}, {1 << 30, 1<<30 - 1, 7}} {
			t.Run(fmt.Sprintf("tag %d/lengths %d", tag, lengths), func(t *testing.T) {
				end := uint64(0)
				for _, length := range lengths {
					end += length
				}
				doc := New()
				require.NoError(t, ApplyUpdateV1(doc, longStructs(tag, lengths...), nil))
				require.Equal(t, StateVector{9: end}, doc.StateVector())
				requireReloads(t, doc)
				RunGC(doc) // joins structs on its own
				require.Equal(t, StateVector{9: end}, doc.StateVector())
				requireReloads(t, doc)
			})
		}
	}
}

// TestUnit_LongStructV1_SkipPastInt checks that a struct after a skip longer
// than an int holds parks at its own clock and reloads there.
func TestUnit_LongStructV1_SkipPastInt(t *testing.T) {
	const length = 1<<32 + 5
	update := encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(1) // clients
		enc.WriteVarUint(2) // structs
		enc.WriteVarUint(9)
		enc.WriteVarUint(0)
		enc.WriteUint8(10) // skip
		enc.WriteVarUint(length)
		enc.WriteUint8(0) // GC
		enc.WriteVarUint(1)
		enc.WriteVarUint(0) // delete set
	})
	doc := New()
	require.NoError(t, ApplyUpdateV1(doc, update, nil))
	require.Equal(t, uint64(length), doc.store.pending.items[0].ID.Clock)
	requireReloads(t, doc)

	merged, err := MergeUpdatesV1(update)
	require.NoError(t, err)
	again := New()
	require.NoError(t, ApplyUpdateV1(again, merged, nil))
	require.Equal(t, uint64(length), again.store.pending.items[0].ID.Clock)
}
