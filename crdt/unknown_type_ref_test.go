package crdt

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/encoding"
)

// unknownTypeRefUpdates returns a V1 and a V2 update of one struct, client 5's
// shared type with type ref 9 in the root map "m", which Yjs has no type for.
func unknownTypeRefUpdates(t *testing.T) (v1, v2 []byte) {
	t.Helper()
	enc := encoding.NewEncoder()
	enc.WriteVarUint(1)
	enc.WriteVarUint(1)
	enc.WriteVarUint(5)
	enc.WriteVarUint(0)
	enc.WriteUint8(wireType | flagHasParentSub)
	enc.WriteUint8(1)
	enc.WriteVarString("m")
	enc.WriteVarString("k")
	enc.WriteUint8(9)
	enc.WriteVarUint(0)
	v1 = enc.Bytes()

	// The same struct with type ref 1 (a YMap), its type-ref column rewritten.
	src := New(WithClientID(5))
	m := src.GetMap("m")
	src.Transact(func(txn *Transaction) { m.Set(txn, "k", NewMapPrelim()) })
	valid := EncodeStateAsUpdateV2(src, nil)
	dec := encoding.NewDecoder(valid)
	out := encoding.NewEncoder()
	flag, err := dec.ReadVarUint()
	require.NoError(t, err)
	out.WriteVarUint(flag)
	for column := range 9 {
		b, err := dec.ReadVarBytes()
		require.NoError(t, err)
		if column == 7 {
			require.Equal(t, []byte{1}, b, "the type-ref column holds one YMap ref")
			b = []byte{9}
		}
		out.WriteVarBytes(b)
	}
	return v1, append(out.Bytes(), dec.RemainingBytes()...)
}

// A struct with a type ref Yjs has no type for is refused, as Yjs
// readContentType refuses it, and an update under the pending cap that
// carries it changes nothing.
func TestUnit_ApplyUpdate_RefusesAnUnknownTypeRefBeforeAnyChange(t *testing.T) {
	v1, v2 := unknownTypeRefUpdates(t)
	for _, tc := range []struct {
		name   string
		update []byte
		apply  func(*Doc, []byte, any) error
	}{{"V1", v1, ApplyUpdateV1}, {"V2", v2, ApplyUpdateV2}} {
		t.Run(tc.name, func(t *testing.T) {
			doc := New()
			before := EncodeStateAsUpdateV1(doc, nil)
			updates := observed(doc)
			err := tc.apply(doc, tc.update, nil)
			if !errors.Is(err, ErrInvalidUpdate) || !strings.Contains(err.Error(), "unknown type ref") {
				t.Fatalf("err %v, want ErrInvalidUpdate naming the reason", err)
			}
			requireUnchanged(t, doc, before, "", updates)
			if _, ok := doc.GetMap("m").Get("k"); ok {
				t.Fatal("the map holds the refused struct")
			}
		})
	}
}

// A store that holds such a struct, written by a release that accepted it,
// still loads: the merge a store loads through writes the type as an array.
func TestUnit_MergeUpdatesV1_ReadsAnUnknownTypeRef(t *testing.T) {
	v1, _ := unknownTypeRefUpdates(t)
	merged, err := MergeUpdatesV1(v1)
	require.NoError(t, err)
	doc := New()
	require.NoError(t, ApplyUpdateV1(doc, merged, nil))
	v, ok := doc.GetMap("m").Get("k")
	require.True(t, ok)
	require.IsType(t, &YArray{}, v)
}
