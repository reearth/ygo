package crdt

import (
	"bytes"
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

// TestUnit_Move_TargetLenPastInt checks that a move whose target length is more
// than an int holds moves the whole target, and that the document reloads.
func TestUnit_Move_TargetLenPastInt(t *testing.T) {
	src := New(WithClientID(9))
	arr := src.GetArray("a")
	src.Transact(func(txn *Transaction) { arr.Push(txn, []any{"x", "y", "z"}) })
	run := EncodeStateAsUpdateV1(src, nil)

	mover := New(WithClientID(5))
	require.NoError(t, ApplyUpdateV1(mover, run, nil))
	moved := mover.GetArray("a")
	mover.Transact(func(txn *Transaction) { moved.Move(txn, 0, 3) })
	moveV1 := EncodeStateAsUpdateV1(mover, src.StateVector())
	moveV2 := EncodeStateAsUpdateV2(mover, src.StateVector())

	for _, tc := range []struct {
		length uint64
		want   []any
	}{
		{1, []any{"y", "z", "x"}},
		{1 << 31, []any{"x", "y", "z"}},
		{1<<32 + 1, []any{"x", "y", "z"}},
		{1<<32 + 2, []any{"x", "y", "z"}},
	} {
		// Both formats end with the target length and an empty delete set.
		forge := func(update []byte) []byte {
			head, ok := bytes.CutSuffix(update, []byte{1, 0})
			require.True(t, ok)
			return append(bytes.Clone(head), encoding.EncodeBytes(func(enc *encoding.Encoder) {
				enc.WriteVarUint(tc.length)
				enc.WriteVarUint(0)
			})...)
		}
		for name, apply := range map[string]func(*Doc) error{
			"V1": func(doc *Doc) error { return ApplyUpdateV1(doc, forge(moveV1), nil) },
			"V2": func(doc *Doc) error { return ApplyUpdateV2(doc, forge(moveV2), nil) },
		} {
			t.Run(fmt.Sprintf("%s/length %d", name, tc.length), func(t *testing.T) {
				doc := New()
				require.NoError(t, ApplyUpdateV1(doc, run, nil))
				require.NoError(t, apply(doc))
				require.Equal(t, tc.want, doc.GetArray("a").ToSlice())
				requireReloads(t, doc)
			})
		}
	}
}

// TestUnit_KeyClockV2_PastInt checks that a key clock more than an int holds
// reads a new key, and is not taken for a key already read.
func TestUnit_KeyClockV2_PastInt(t *testing.T) {
	for _, keyClock := range []int64{1, 1 << 31, 1 << 32} {
		t.Run(fmt.Sprint(keyClock), func(t *testing.T) {
			enc := newV2Encoder()
			enc.restEnc.WriteVarUint(1) // clients
			enc.restEnc.WriteVarUint(3) // structs
			enc.writeClient(9)
			enc.restEnc.WriteVarUint(0)
			enc.writeInfo(wireFormat)
			enc.writeParentInfo(true)
			enc.writeString("body")
			enc.writeKey("bold")
			enc.restEnc.WriteAny(true)
			enc.writeInfo(wireFormat | flagHasOrigin)
			enc.writeLeftID(ID{Client: 9, Clock: 0})
			enc.keyClockEnc.Write(keyClock)
			enc.writeString("italic")
			enc.restEnc.WriteAny(true)
			enc.writeInfo(wireString | flagHasOrigin)
			enc.writeLeftID(ID{Client: 9, Clock: 1})
			enc.writeString("hi")
			enc.restEnc.WriteVarUint(0) // delete set

			doc := New()
			require.NoError(t, ApplyUpdateV2(doc, enc.toBytes(), nil))
			require.Equal(t, StateVector{9: 4}, doc.StateVector())
			require.Equal(t, []Delta{{
				Op: DeltaOpInsert, Insert: "hi", Attributes: Attributes{"bold": true, "italic": true},
			}}, doc.GetText("body").ToDelta())
		})
	}
}
