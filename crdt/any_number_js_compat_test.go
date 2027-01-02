package crdt_test

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
)

// anyNumberFixture is one row of testdata/anynumber_yjs_fixtures.json, which
// testutil/gen_fixtures_anynumber.js writes from the pinned yjs: a document
// with clientID 1 pushes one Number into the YArray "a".
type anyNumberFixture struct {
	Name string `json:"name"`
	V1   string `json:"v1"`
	V2   string `json:"v2"`
	JSON string `json:"json"`
}

func loadAnyNumberFixtures(t *testing.T) []anyNumberFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "anynumber_yjs_fixtures.json"))
	require.NoError(t, err, "run `make fixtures`")
	var fixtures []anyNumberFixture
	require.NoError(t, json.Unmarshal(raw, &fixtures))
	require.NotEmpty(t, fixtures)
	return fixtures
}

// A document that applies the update Yjs wrote prints the array as Yjs does
// and writes the same update again.
func TestCompat_AnyNumbers_ReadYjsBytes(t *testing.T) {
	for _, fx := range loadAnyNumberFixtures(t) {
		for _, version := range []struct {
			name   string
			hexed  string
			apply  func(*crdt.Doc, []byte, any) error
			encode func(*crdt.Doc, crdt.StateVector) []byte
		}{
			{"V1", fx.V1, crdt.ApplyUpdateV1, crdt.EncodeStateAsUpdateV1},
			{"V2", fx.V2, crdt.ApplyUpdateV2, crdt.EncodeStateAsUpdateV2},
		} {
			t.Run(fx.Name+"/"+version.name, func(t *testing.T) {
				update, err := hex.DecodeString(version.hexed)
				require.NoError(t, err)
				doc := crdt.New()
				require.NoError(t, version.apply(doc, update, nil))
				js, err := doc.GetArray("a").ToJSON()
				require.NoError(t, err)
				assert.Equal(t, fx.JSON, string(js))
				assert.Equal(t, version.hexed, hex.EncodeToString(version.encode(doc, nil)), "re-encoded")
			})
		}
	}
}
