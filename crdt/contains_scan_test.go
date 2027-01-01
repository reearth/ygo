package crdt

import (
	"bytes"
	"encoding/hex"
	"maps"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/encoding"
)

// structEndsByDecode is scanStructEndsV1 by building every struct.
func structEndsByDecode(update []byte) (StateVector, DeleteSet, error) {
	structs, ds, err := decodeStructsV1(newScratchDoc(), update)
	ends := make(StateVector)
	for client, items := range structs {
		ends[client] = 0
		if n := len(items); n > 0 {
			ends[client] = items[n-1].ID.Clock + uint64(items[n-1].Content.Len())
		}
	}
	return ends, ds, err
}

func scanSeedUpdates() [][]byte {
	d := New(WithClientID(7), WithGC(false))
	txt, m, a, x := d.GetText("t"), d.GetMap("m"), d.GetArray("a"), d.GetXmlFragment("x")
	d.Transact(func(txn *Transaction) {
		txt.Insert(txn, 0, "h\U0001F600llo", nil)
		txt.Format(txn, 0, 1, Attributes{"bold": true})
		txt.InsertEmbed(txn, 1, map[string]any{"a": 1.5}, nil)
		txt.Delete(txn, 4, 1)
		m.Set(txn, "k", map[string]any{"n": []any{1, 1.5, "s", nil, []byte{1}}})
		m.Set(txn, "k", "v")
		m.Set(txn, "sub", New(WithGUID("g")))
		a.Insert(txn, 0, []any{1, "two", true})
		x.Insert(txn, 0, NewYXmlElement("p"))
	})
	d.Transact(func(txn *Transaction) { a.Move(txn, 0, 2) })
	json := encoding.EncodeBytes(func(e *encoding.Encoder) {
		for _, v := range []uint64{1, 3, 5, 0} {
			e.WriteVarUint(v)
		}
		e.WriteUint8(wireJSON)
		e.WriteUint8(1)
		e.WriteVarString("r")
		e.WriteVarUint(2)
		e.WriteVarString(`{"a":1}`)
		e.WriteVarString("undefined")
		e.WriteUint8(10)
		e.WriteVarUint(3)
		e.WriteUint8(0)
		e.WriteVarUint(2)
		e.WriteVarUint(0)
	})
	return [][]byte{EncodeStateAsUpdateV1(d, nil), json}
}

// The scan accepts what the decoder accepts and reads the same clocks and
// deletions, so the containment answer is that of a full decode.
func TestUnit_ScanStructEndsV1_MatchesTheDecoder(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	valid := 0
	for _, seed := range scanSeedUpdates() {
		for range 60_000 {
			u := bytes.Clone(seed)
			for range rng.Intn(3) {
				switch i := rng.Intn(len(u)); rng.Intn(3) {
				case 0:
					u[i] = byte(rng.Intn(256))
				case 1:
					u = append(u[:i:i], u[i+1:]...)
				default:
					u = append(u[:i:i], append([]byte{byte(rng.Intn(256))}, u[i:]...)...)
				}
			}
			want, wantDS, wantErr := structEndsByDecode(u)
			got, gotDS, gotErr := scanStructEndsV1(u)
			require.Equal(t, wantErr == nil, gotErr == nil, "%x: decode %v, scan %v", u, wantErr, gotErr)
			if wantErr != nil {
				require.ErrorIs(t, gotErr, ErrInvalidUpdate)
				continue
			}
			valid++
			require.True(t, maps.Equal(want, got), "%x: %v, %v", u, want, got)
			require.Equal(t, wantDS.clients, gotDS.clients)
		}
	}
	require.Greater(t, valid, 10_000)
}

func TestUnit_DocContainsUpdateV1_BuildsNoValues(t *testing.T) {
	d := New(WithClientID(7))
	a := d.GetArray("a")
	vals := make([]any, 20_000)
	for i := range vals {
		vals[i] = map[string]any{}
	}
	d.Transact(func(txn *Transaction) { a.Insert(txn, 0, vals) })
	u := EncodeStateAsUpdateV1(d, nil)
	allocs := testing.AllocsPerRun(5, func() {
		held, err := DocContainsUpdateV1(d, u)
		require.NoError(t, err)
		require.True(t, held)
	})
	require.Less(t, allocs, 50.0)
}

// A move whose target clock passes 2^53-1 is refused, as the decoder does.
func TestUnit_ScanStructEndsV1_RefusesAMoveTargetPastTheClockBound(t *testing.T) {
	u, err := hex.DecodeString("010102000b0002020280808080808080400200")
	require.NoError(t, err)
	_, _, err = decodeStructsV1(newScratchDoc(), u)
	require.ErrorIs(t, err, ErrInvalidUpdate)
	_, err = DocContainsUpdateV1(New(), u)
	require.ErrorIs(t, err, ErrInvalidUpdate)
}
