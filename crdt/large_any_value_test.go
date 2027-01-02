package crdt

import (
	"bytes"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A value of any size a document takes must load again, however it is nested.
func TestUnit_LargeAnyValue_LoadsAgain(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("slow under the race detector; the coverage job runs it")
	}
	const n = 150_000
	list, object := make([]any, n), make(map[string]any, n)
	for i := range n {
		list[i] = int64(i)
		object[strconv.Itoa(i)] = int64(i)
	}
	for name, value := range map[string]any{
		"array":  list,
		"object": object,
		"nested": map[string]any{"rows": []any{list, object}},
	} {
		t.Run(name, func(t *testing.T) {
			src := New(WithClientID(1))
			m, arr := src.GetMap("m"), src.GetArray("a")
			src.Transact(func(txn *Transaction) {
				m.Set(txn, "k", value)
				arr.Push(txn, []any{value})
			})
			check := func(doc *Doc, err error) {
				t.Helper()
				require.NoError(t, err)
				got, _ := doc.GetMap("m").Get("k")
				assert.True(t, attrEqual(value, got), "the map value differs")
				assert.True(t, attrEqual(value, doc.GetArray("a").Get(0)), "the array value differs")
			}
			v1, v2 := EncodeStateAsUpdateV1(src, nil), EncodeStateAsUpdateV2(src, nil)
			for _, opts := range [][]DocOption{nil, {WithMaxPendingItems(1)}} {
				got := New(opts...)
				check(got, ApplyUpdateV1(got, v1, nil))
				got = New(opts...)
				check(got, ApplyUpdateV2(got, v2, nil))
			}
			check(CloneDoc(src))
			merged, err := MergeUpdatesV1(v1)
			require.NoError(t, err)
			got := New()
			check(got, ApplyUpdateV1(got, merged, nil))
			converted, err := UpdateV2ToV1(v2)
			require.NoError(t, err)
			if name == "array" { // an object's key order is not fixed
				assert.True(t, bytes.Equal(v1, converted))
			}
		})
	}
}
