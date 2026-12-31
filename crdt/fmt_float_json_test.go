package crdt

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A V2 update carries a number float32 holds exactly as a float32, whose
// shortest JSON text is another number.
func TestUnit_V2FloatsKeepTheirValueInV1(t *testing.T) {
	src := New(WithClientID(1))
	text := src.GetText("t")
	values := []any{float64(1 << 32), float64(float32(0.1)), float64(float32(math.Pi)), 0.1, 0.5}
	src.Transact(func(txn *Transaction) {
		text.Insert(txn, 0, "x", Attributes{"size": values[1]})
		text.InsertEmbed(txn, 1, map[string]any{"v": values, "one": values[0]}, nil)
	})
	want := EncodeStateAsUpdateV1(src, nil)

	viaV2 := New()
	require.NoError(t, ApplyUpdateV2(viaV2, EncodeStateAsUpdateV2(src, nil), nil))
	assert.Equal(t, want, EncodeStateAsUpdateV1(viaV2, nil))
	clone, err := CloneDoc(src)
	require.NoError(t, err)
	assert.Equal(t, want, EncodeStateAsUpdateV1(clone, nil))
}
