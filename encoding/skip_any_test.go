package encoding

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/internal/anycodec"
)

func TestUnit_SkipAny_ConsumesAndValidatesLikeReadAny(t *testing.T) {
	values := []any{nil, true, false, int64(123456), float32(1.5), float64(1.25), BigInt(55), "Ключ 🐷", []byte{1, 2}, []any{1, "s", map[string]any{"nested": []any{true, nil}}}}
	for _, value := range values {
		enc := NewEncoder()
		enc.WriteAny(value)
		enc.WriteUint8(42)
		data := enc.Bytes()
		for length := 0; length <= len(data); length++ {
			a := NewDecoder(data[:length])
			_, want := a.ReadAny()
			consumed, err := anycodec.Skip(data[:length])
			require.Equal(t, want, err)
			require.Equal(t, a.Remaining(), length-consumed)
		}
		var err error
		allocs := testing.AllocsPerRun(1, func() { _, err = anycodec.Skip(data) })
		require.NoError(t, err)
		require.Zero(t, allocs, "skip must not materialize nested values")
	}
	for _, data := range [][]byte{
		{0},                    // unknown tag
		{119, 1, 0xff},         // invalid UTF-8 value
		{118, 1, 1, 0xff, 126}, // invalid UTF-8 map key
	} {
		_, want := NewDecoder(data).ReadAny()
		require.Error(t, want)
		_, err := anycodec.Skip(data)
		require.Equal(t, want, err)
	}
	enc := NewEncoder()
	for i := 0; i < maxAnyDepth+2; i++ {
		enc.WriteUint8(117)
		enc.WriteVarUint(1)
	}
	enc.WriteUint8(126)
	_, err := anycodec.Skip(enc.Bytes())
	require.ErrorIs(t, err, ErrDepthExceeded)
}

// A claimed count is refused unless the bytes left can hold it, and sizes no
// more than a bounded allocation until its elements are read.
func TestUnit_Any_CountIsBoundedByTheBytesLeft(t *testing.T) {
	for _, tt := range []struct {
		name            string
		tag             byte
		bytesPerElement int
	}{{"array", 117, 1}, {"object", 118, 2}} {
		t.Run(tt.name, func(t *testing.T) {
			const n = 1 << 20
			claim := func(bytes int) []byte {
				enc := NewEncoder()
				enc.WriteUint8(tt.tag)
				enc.WriteVarUint(n)
				// Tag 0 is unknown, so only a count let through reaches it.
				return append(append(enc.Bytes(), 1, 'k'), make([]byte, bytes-2)...)
			}
			for name, read := range map[string]func([]byte) error{
				"ReadAny": func(b []byte) error { _, err := NewDecoder(b).ReadAny(); return err },
				"Skip":    func(b []byte) error { _, err := anycodec.Skip(b); return err },
			} {
				require.ErrorIs(t, read(claim(n*tt.bytesPerElement-1)), ErrUnexpectedEOF, name)
				data := claim(n * tt.bytesPerElement)
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				err := read(data)
				runtime.ReadMemStats(&after)
				require.ErrorIs(t, err, ErrUnknownTag, name)
				require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(12<<20), name)
			}
		})
	}
}
