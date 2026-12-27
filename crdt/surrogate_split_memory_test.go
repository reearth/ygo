package crdt

import (
	"math/rand"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/encoding"
)

func heapInUse() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// Every cut inside a surrogate pair copies the rest of the run. The piece cut
// from that copy next must not keep it alive, or n cuts hold n copies.
func TestUnit_SurrogateSplits_RetainLinearMemory(t *testing.T) {
	const (
		repeats = 8192
		client  = ClientID(7)
		limit   = 32 << 20
	)
	src := New(WithClientID(client))
	txt := src.GetText("t")
	src.Transact(func(txn *Transaction) { txt.Insert(txn, 0, strings.Repeat("😀a", repeats), nil) })
	state := EncodeStateAsUpdateV1(src, nil)

	// Deletes the first half of each emoji.
	deletes := encoding.NewEncoder()
	deletes.WriteVarUint(0) // no structs
	deletes.WriteVarUint(1)
	deletes.WriteVarUint(uint64(client))
	deletes.WriteVarUint(repeats)
	for i := range uint64(repeats) {
		deletes.WriteVarUint(3 * i)
		deletes.WriteVarUint(1)
	}

	// Inserts inside each emoji and after each "a". The lower client keeps each
	// insert next to its origin.
	inserts := encoding.NewEncoder()
	inserts.WriteVarUint(1)
	inserts.WriteVarUint(2 * repeats)
	inserts.WriteVarUint(2) // client
	inserts.WriteVarUint(0) // clock
	for i := range uint64(repeats) {
		for _, origin := range []uint64{3 * i, 3*i + 2} {
			inserts.WriteUint8(wireString | flagHasOrigin)
			inserts.WriteVarUint(uint64(client))
			inserts.WriteVarUint(origin)
			inserts.WriteVarString("x")
		}
	}
	inserts.WriteVarUint(0) // no deletes

	for name, update := range map[string][]byte{"deletes": deletes.Bytes(), "inserts": inserts.Bytes()} {
		t.Run(name, func(t *testing.T) {
			doc := New(WithClientID(1))
			require.NoError(t, ApplyUpdateV1(doc, state, nil))
			before := heapInUse()
			require.NoError(t, ApplyUpdateV1(doc, update, nil))
			after := heapInUse()
			require.Greater(t, len(doc.store.clients[client]), repeats, "the update must split the run")
			if after > before {
				t.Logf("%d-byte update retains %d KiB", len(update), (after-before)>>10)
				assert.Less(t, after-before, uint64(limit))
			}
			runtime.KeepAlive(doc)
		})
	}
}

// Random cuts give the text splitUTF16 gives, whichever pieces share memory.
func TestUnit_ContentStringSplice_MatchesSplitUTF16(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	runes := []rune("aé€😀👍")
	for range 200 {
		var sb strings.Builder
		for range 1 + rng.Intn(60) {
			sb.WriteRune(runes[rng.Intn(len(runes))])
		}
		pieces := []*ContentString{NewContentString(sb.String())}
		for range 40 {
			c := pieces[rng.Intn(len(pieces))]
			if c.Len() < 2 {
				continue
			}
			offset := 1 + rng.Intn(c.Len()-1)
			length := c.Len()
			left, right := splitUTF16(c.Str, offset)
			r := c.Splice(offset).(*ContentString)
			require.Equal(t, left, c.Str)
			require.Equal(t, right, r.Str)
			require.Equal(t, offset, c.Len())
			require.Equal(t, length-offset, r.Len())
			require.Equal(t, utf16Len(r.Str), r.Len())
			for _, piece := range []*ContentString{c, r} {
				if piece.buf != nil {
					require.LessOrEqual(t, piece.buf.copied, 2*len(piece.Str))
				}
			}
			pieces = append(pieces, r)
		}
	}
}
