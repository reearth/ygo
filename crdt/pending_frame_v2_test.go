package crdt

import (
	"reflect"
	"testing"
)

// A V2 type ref past a byte names no type, as readTypeRef reads it, so the
// frame reads no key for it even where it truncates to a named ref.
func TestUnit_V2Frame_TypeRefPastAByteReadsNoKey(t *testing.T) {
	for _, ref := range []uint64{259, 261, 3} {
		e2 := newV2Encoder()
		e2.typeRefEnc.Write(ref)
		e2.writeKey("k")
		dec, err := newV2Decoder(e2.toBytes())
		if err != nil {
			t.Fatal(err)
		}
		keys := dec.keyClockDec
		f := v2Frame{d: dec}
		f.content(wireType)
		if f.err != nil {
			t.Fatalf("ref %d: %v", ref, f.err)
		}
		if moved := !reflect.DeepEqual(keys, dec.keyClockDec); moved != (ref == 3) {
			t.Fatalf("ref %d: the frame read a key: %v, want %v", ref, moved, ref == 3)
		}
	}
}
