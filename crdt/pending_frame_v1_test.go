package crdt

import (
	"testing"

	"github.com/reearth/ygo/encoding"
)

// The frame reads a VarUint as the apply's decoder does, with its overflow limit.
func TestUnit_V1Frame_VarUintRefusesWhatTheDecoderRefuses(t *testing.T) {
	cases := [][]byte{{0x05}, {0x80, 0x01}, {0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f}, {0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}, {0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}, {0x80}, {}}
	for _, c := range cases {
		want, werr := encoding.NewDecoder(c).ReadVarUint()
		f := v1Frame{buf: c}
		got := f.uint()
		if got != want || (werr == nil) != (f.err == nil) || (werr != nil && werr.Error() != f.err.Error()) {
			t.Errorf("%x: frame %d %v, decoder %d %v", c, got, f.err, want, werr)
		}
	}
}
