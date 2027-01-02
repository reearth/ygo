package crdt

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/encoding"
)

// TestUnit_LongDeletedStruct_V2 checks that a document holding a deleted or GC
// struct past 2^31-1, which V1 takes, can be cloned and written as V2. Two GC
// structs are joined into one on apply.
func TestUnit_LongDeletedStruct_V2(t *testing.T) {
	if math.MaxInt == math.MaxInt32 {
		t.Skip("a length is an int, 32 bits wide here")
	}
	for _, tag := range []byte{0, wireDeleted} {
		for _, clock := range []uint64{0, 5} { // at 5 the struct is parked
			longest := maxSafeInteger + 1 - clock
			for _, lengths := range [][]uint64{{1 << 31}, {longest - 1}, {longest}, {1 << 52, longest - 1<<52}} {
				t.Run(fmt.Sprintf("tag %d/clock %d/lengths %d", tag, clock, lengths), func(t *testing.T) {
					update := encoding.EncodeBytes(func(enc *encoding.Encoder) {
						enc.WriteVarUint(1) // clients
						enc.WriteVarUint(uint64(len(lengths)))
						enc.WriteVarUint(9)
						enc.WriteVarUint(clock)
						for _, length := range lengths {
							enc.WriteUint8(tag)
							if tag == wireDeleted {
								enc.WriteVarUint(1) // a named root follows
								enc.WriteVarString("body")
							}
							enc.WriteVarUint(length)
						}
						enc.WriteVarUint(0) // delete set
					})
					doc := New()
					require.NoError(t, ApplyUpdateV1(doc, update, nil))
					state := EncodeStateAsUpdateV1(doc, nil)

					clone, err := CloneDoc(doc)
					require.NoError(t, err)
					require.Equal(t, doc.PendingStats(), clone.PendingStats())
					require.Equal(t, state, EncodeStateAsUpdateV1(clone, nil))

					reloaded := New()
					require.NoError(t, ApplyUpdateV2(reloaded, EncodeStateAsUpdateV2(doc, nil), nil))
					require.Equal(t, doc.PendingStats(), reloaded.PendingStats())
					require.Equal(t, state, EncodeStateAsUpdateV1(reloaded, nil))

					v2, err := UpdateV1ToV2(update)
					require.NoError(t, err)
					v1, err := UpdateV2ToV1(v2)
					require.NoError(t, err)
					require.Equal(t, update, v1)
				})
			}
		}
	}
}
