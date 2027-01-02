package crdt

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/encoding"
)

// pastItemLimit is a count that an update of up to 1 MiB may not claim.
const pastItemLimit = int(minItemLimit) + 1000

// skipLarge leaves these tests to the coverage job: they are slow under the
// race detector and use one goroutine.
func skipLarge(t *testing.T) {
	t.Helper()
	if testing.Short() || raceEnabled {
		t.Skip("handles over a million structs")
	}
}

// prependedBy returns a document of pastItemLimit structs, one per prepend,
// with the writers taking turns, so each struct names one of another writer.
func prependedBy(writers int) *Doc {
	doc := New(WithClientID(1))
	arr := doc.GetArray("a")
	const perTurn = 50_000
	for done := 0; done < pastItemLimit; done += perTurn {
		doc.clientID = ClientID(1 + done/perTurn%writers)
		doc.Transact(func(txn *Transaction) {
			for i := done; i < min(done+perTurn, pastItemLimit); i++ {
				arr.Insert(txn, 0, []any{i})
			}
		})
	}
	return doc
}

func requireState(t *testing.T, want []byte, got *Doc) {
	t.Helper()
	if !bytes.Equal(want, EncodeStateAsUpdateV1(got, nil)) {
		t.Fatal("the states differ")
	}
}

// pushedValues returns a document of one struct of pastItemLimit values.
func pushedValues() *Doc {
	doc := New(WithClientID(1))
	arr := doc.GetArray("a")
	values := make([]any, pastItemLimit)
	for i := range values {
		values[i] = i
	}
	doc.Transact(func(txn *Transaction) { arr.Push(txn, values) })
	return doc
}

func TestUnit_LargeState_AppliesPastTheSmallUpdateLimit(t *testing.T) {
	skipLarge(t)

	for _, tt := range []struct {
		name string
		doc  *Doc
	}{
		{"one writer", prependedBy(1)},
		{"three writers", prependedBy(3)},
		{"one struct of many values", pushedValues()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v1, v2 := EncodeStateAsUpdateV1(tt.doc, nil), EncodeStateAsUpdateV2(tt.doc, nil)
			t.Run("V1", func(t *testing.T) {
				got := New()
				require.NoError(t, ApplyUpdateV1(got, v1, nil))
				requireState(t, v1, got)
				held, err := DocContainsUpdateV1(got, v1)
				require.NoError(t, err)
				assert.True(t, held)
			})
			t.Run("V2", func(t *testing.T) {
				got := New()
				require.NoError(t, ApplyUpdateV2(got, v2, nil))
				requireState(t, v1, got)
			})
			t.Run("merge and convert", func(t *testing.T) {
				merged, err := MergeUpdatesV1(v1)
				require.NoError(t, err)
				assert.True(t, bytes.Equal(v1, merged), "V1 merge")
				merged, err = MergeUpdatesV2(v2)
				require.NoError(t, err)
				assert.True(t, bytes.Equal(v2, merged), "V2 merge")
				converted, err := UpdateV2ToV1(v2)
				require.NoError(t, err)
				assert.True(t, bytes.Equal(v1, converted), "V2 to V1")
			})
			t.Run("clone", func(t *testing.T) {
				requireState(t, v1, mustClone(t, tt.doc))
			})
		})
	}
}

// The state of a large document must also pass the checks of a receiver that
// has no room left to park.
func TestUnit_LargeState_AppliesWithNoRoomToPark(t *testing.T) {
	skipLarge(t)
	src := prependedBy(3)
	for name, apply := range map[string]struct {
		update []byte
		fn     func(*Doc, []byte, any) error
	}{
		"V1": {EncodeStateAsUpdateV1(src, nil), ApplyUpdateV1},
		"V2": {EncodeStateAsUpdateV2(src, nil), ApplyUpdateV2},
	} {
		t.Run(name, func(t *testing.T) {
			got := New(WithMaxPendingItems(1))
			require.NoError(t, apply.fn(got, apply.update, nil))
			assert.Equal(t, src.StateVector(), got.StateVector())
		})
	}
}

// A struct of many values is read by the checks of the pending cap alone when
// the update around it parks or spans client groups.
func TestUnit_LargeState_ManyValuesPassThePendingChecks(t *testing.T) {
	skipLarge(t)
	state := EncodeStateAsUpdateV2(pushedValues(), nil)
	other := New(WithClientID(2))
	text := other.GetText("t")
	other.Transact(func(txn *Transaction) {
		for range 10 {
			text.Insert(txn, 0, "x", nil)
		}
	})
	update, err := MergeUpdatesV2(state, EncodeStateAsUpdateV2(other, nil))
	require.NoError(t, err)
	for name, u := range map[string][]byte{"one group": state, "two groups": update} {
		t.Run(name, func(t *testing.T) {
			dec, err := newV2Decoder(u)
			require.NoError(t, err)
			walk := *dec
			rest := *dec.restDec
			walk.restDec = &rest
			_, err = v2StructCount(&walk, true)
			require.NoError(t, err, "the struct count")
			got := New()
			_, err = scanPendingGroupsV2(dec, StateVector{}, 0, nil, nil, 0, nil)
			require.NoError(t, err, "the first pass")
			require.NoError(t, ApplyUpdateV2(got, u, nil))
			assert.Equal(t, pastItemLimit, got.GetArray("a").Len())
		})
	}
}

func TestUnit_LargeState_ManyDeleteRanges(t *testing.T) {
	skipLarge(t)
	ds := newDeleteSet()
	for i := range pastItemLimit {
		ds.clients[1] = append(ds.clients[1], DeleteRange{Clock: uint64(2 * i), Len: 1})
	}
	v2 := newV2Encoder()
	v2.restEnc.WriteVarUint(0)
	encodeDeleteSetV2(v2, ds)
	v1 := encoding.NewEncoder()
	v1.WriteVarUint(0)
	encodeDeleteSet(v1, ds)

	for name, apply := range map[string]struct {
		update []byte
		fn     func(*Doc, []byte, any) error
	}{"V1": {v1.Bytes(), ApplyUpdateV1}, "V2": {v2.toBytes(), ApplyUpdateV2}} {
		t.Run(name, func(t *testing.T) {
			got := New(WithMaxPendingItems(pastItemLimit))
			require.NoError(t, apply.fn(got, apply.update, nil))
			assert.Equal(t, pastItemLimit, got.PendingStats().DeleteRanges)
			assert.ErrorIs(t, apply.fn(New(), apply.update, nil), ErrInvalidUpdate, "past the pending cap")
		})
	}
}

func TestUnit_LargeState_StateVectorOfManyClients(t *testing.T) {
	skipLarge(t)
	sv := make(StateVector, pastItemLimit)
	enc := encoding.NewEncoder()
	enc.WriteVarUint(uint64(pastItemLimit))
	for c := range pastItemLimit {
		sv[ClientID(c)] = 1
		enc.WriteVarUint(uint64(c))
		enc.WriteVarUint(1)
	}
	got, err := DecodeStateVectorV1(enc.Bytes())
	require.NoError(t, err)
	assert.True(t, len(got) == len(sv) && got[ClientID(pastItemLimit-1)] == 1)

	snap, err := DecodeSnapshot(append([]byte{0}, enc.Bytes()...))
	require.NoError(t, err)
	assert.Len(t, snap.StateVector, pastItemLimit)
}

// runLengthUpdate is a V2 update that claims structs one-clock deletions in a
// few bytes, then pad bytes its structs do not use.
func runLengthUpdate(structs, pad int) []byte {
	e := newV2Encoder()
	e.restEnc.WriteVarUint(1)
	e.restEnc.WriteVarUint(uint64(structs))
	e.writeClient(1)
	e.restEnc.WriteVarUint(0)
	for range structs {
		e.writeInfo(0)
		e.writeLen(1)
	}
	encodeDeleteSetV2(e, newDeleteSet())
	return append(e.toBytes(), make([]byte, pad)...)
}

func TestUnit_ItemLimit_BoundsWhatAnUpdateClaims(t *testing.T) {
	skipLarge(t)
	small := runLengthUpdate(pastItemLimit, 0)
	require.Less(t, len(small), 100)
	require.ErrorIs(t, ApplyUpdateV2(New(), small, nil), ErrInvalidUpdate)
	_, err := MergeUpdatesV2(small)
	require.ErrorIs(t, err, ErrInvalidUpdate)
	require.NoError(t, ApplyUpdateV2(New(), runLengthUpdate(int(minItemLimit), 0), nil))

	// A larger update may claim no more than its bytes.
	const size = int(minItemLimit) + 500
	within := runLengthUpdate(size, size-len(runLengthUpdate(size, 0)))
	require.Len(t, within, size)
	require.NoError(t, ApplyUpdateV2(New(), within, nil))
	require.ErrorIs(t, ApplyUpdateV2(New(), within[:size-1], nil), ErrInvalidUpdate)
}
