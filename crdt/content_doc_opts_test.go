package crdt

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

// Yjs 13.6.32 writes a gc-enabled subdocument's opts as an empty object. The
// expected updates come from Yjs for a parent with client 1 that sets m.child
// to a Doc with guid "child".
func TestCompat_ContentDoc_DefaultGCOptsMatchYjs13632(t *testing.T) {
	want := map[string]string{
		"V1": "010101002901016d056368696c64056368696c64760000",
		"V2": "00000101000001290f0b6d6368696c646368696c6401450001010000010100760000",
	}
	doc := New(WithClientID(1), WithGC(true))
	m := doc.GetMap("m")
	doc.Transact(func(txn *Transaction) {
		m.Set(txn, "child", New(WithGUID("child"), WithGC(true), WithCollectionID("workspace")))
	})
	for name, encode := range map[string]func(*Doc, StateVector) []byte{
		"V1": EncodeStateAsUpdateV1,
		"V2": EncodeStateAsUpdateV2,
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, want[name], hex.EncodeToString(encode(doc, nil)))
		})
	}
}

// Yjs 13.6.32 writes gc:false, autoLoad and meta in that order when they are
// set. ygo reads each update and writes it back byte for byte.
func TestCompat_ContentDoc_ExplicitOptsMatchYjs13632(t *testing.T) {
	for _, tc := range []struct {
		name   string
		raw    string
		apply  func(*Doc, []byte, any) error
		encode func(*Doc, StateVector) []byte
	}{
		{"V1", "010101002901016d056368696c640a6368696c642d6d657461760302676379086175746f4c6f616478046d657461760106736f7572636577076669787475726500", ApplyUpdateV1, EncodeStateAsUpdateV1},
		{"V2", "000001010000012914106d6368696c646368696c642d6d65746101050a01010000010100760302676379086175746f4c6f616478046d657461760106736f7572636577076669787475726500", ApplyUpdateV2, EncodeStateAsUpdateV2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := New(WithClientID(2))
			require.NoError(t, tc.apply(doc, mustHex(t, tc.raw), nil))
			require.Equal(t, tc.raw, hex.EncodeToString(tc.encode(doc, nil)))
		})
	}
}

// A collectionId key that an earlier ygo wrote still decodes.
func TestUnit_ContentDoc_ReadsLegacyCollectionID(t *testing.T) {
	d := newSubdocFromOpts("g", map[string]any{"collectionId": "workspace"}, nil)
	require.Equal(t, "workspace", d.CollectionID())
}

// A subdocument's meta is written back as Yjs 13.6.30 wrote it: object keys in
// insertion order, nested objects included, and undefined kept as undefined.
// Each update is one Yjs client setting m.s to a Doc with that meta.
func TestCompat_ContentDoc_MetaReencodesAsYjs(t *testing.T) {
	fixtures := map[string][2]string{
		"keys out of order": {
			"010107002901016d01732464333365386231372d326136622d343162312d613036382d3139643736386437633430647601046d657461760201627d01016177017800",
			"00000107000001292a266d7364333365386231372d326136622d343162312d613036382d313964373638643763343064410024010100000101007601046d657461760201627d01016177017800",
		},
		"nested object": {
			"010107002901016d01732433656432613333322d316261302d343064612d386662612d3939653065393939376436647601046d6574617601017a760201797d01017875027d02760201717801707e00",
			"00000107000001292a266d7333656432613333322d316261302d343064612d386662612d393965306539393937643664410024010100000101007601046d6574617601017a760201797d01017875027d02760201717801707e00",
		},
		"undefined value": {
			"010107002901016d01732465656539633962612d336430632d343639642d396561302d6166313861626333633130387601046d657461760201617f01627c3fc0000000",
			"00000107000001292a266d7365656539633962612d336430632d343639642d396561302d616631386162633363313038410024010100000101007601046d657461760201617f01627c3fc0000000",
		},
	}
	for name, fx := range fixtures {
		t.Run(name, func(t *testing.T) {
			v1, err := hex.DecodeString(fx[0])
			require.NoError(t, err)
			v2, err := hex.DecodeString(fx[1])
			require.NoError(t, err)

			d1 := New()
			require.NoError(t, ApplyUpdateV1(d1, v1, nil))
			require.Equal(t, fx[0], hex.EncodeToString(EncodeStateAsUpdateV1(d1, nil)))
			require.Equal(t, fx[1], hex.EncodeToString(EncodeStateAsUpdateV2(d1, nil)))

			d2 := New()
			require.NoError(t, ApplyUpdateV2(d2, v2, nil))
			require.Equal(t, fx[1], hex.EncodeToString(EncodeStateAsUpdateV2(d2, nil)))
			require.Equal(t, fx[0], hex.EncodeToString(EncodeStateAsUpdateV1(d2, nil)))
		})
	}
}
