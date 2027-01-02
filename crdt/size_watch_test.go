package crdt_test

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
)

// Tests the pattern ExampleDoc_StructCount shows.
func TestUnit_SizeWatch_CoversTheStateWithFewEncodes(t *testing.T) {
	doc := crdt.New(crdt.WithClientID(1))
	text := doc.GetText("t")
	doc.Transact(func(txn *crdt.Transaction) { text.Insert(txn, 0, string(make([]byte, 4000)), nil) })
	var mu sync.Mutex
	reports := 0
	w := watchSize(doc, 20_000, func(int) { mu.Lock(); reports++; mu.Unlock() })
	require.GreaterOrEqual(t, w.bytes, 4000, "starts from what the document holds")

	for i := range 2000 { // splits the run at each deletion
		doc.Transact(func(txn *crdt.Transaction) { text.Delete(txn, i, 1) })
		if i%100 == 0 {
			require.GreaterOrEqual(t, w.bytes, len(crdt.EncodeStateAsUpdateV1(doc, nil)))
		}
	}
	var wg sync.WaitGroup
	for c := range 4 {
		peer := crdt.New(crdt.WithClientID(crdt.ClientID(c + 2)))
		pt := peer.GetText("t")
		peer.OnUpdate(func(u []byte, _ any) { assert.NoError(t, crdt.ApplyUpdateV1(doc, u, nil)) })
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				peer.Transact(func(txn *crdt.Transaction) { pt.Insert(txn, 0, "x", nil) })
			}
		}()
	}
	wg.Wait()
	assert.GreaterOrEqual(t, w.bytes, len(crdt.EncodeStateAsUpdateV1(doc, nil)))
	assert.NotZero(t, reports, "the state passed the limit")
	assert.Less(t, w.encodes, 150, "2,800 commits")
	t.Log("encodes", w.encodes, "estimate", w.bytes)
}
