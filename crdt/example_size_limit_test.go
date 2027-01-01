package crdt_test

import (
	"fmt"

	"github.com/reearth/ygo/crdt"
)

// stateSize keeps an estimate of a document's encoded size between encodes.
type stateSize struct {
	bytes, structs int
}

// structBytes is allowed for each struct an update adds or splits: a deletion
// of a few bytes can split a run into three, each with a header of its own. It
// is an estimate, not a bound the encoding guarantees.
const structBytes = 40

func (s *stateSize) encode(doc *crdt.Doc) {
	s.bytes, s.structs = len(crdt.EncodeStateAsUpdateV1(doc, nil)), doc.StructCount()
}

func (s *stateSize) add(doc *crdt.Doc, update []byte) {
	n := doc.StructCount()
	s.bytes += len(update) + structBytes*max(0, n-s.structs)
	s.structs = n
}

// ExampleDoc_StructCount watches how large a document is after each remote
// update without encoding it each time.
func ExampleDoc_StructCount() {
	const maxBytes = 2000
	doc := crdt.New()

	// Runs after every apply that is not refused whole, also one that only
	// parked. Read the parked structs first: a concurrent apply that lands them
	// in between is then counted twice, not missed.
	doc.OnAfterTransaction(func(*crdt.Transaction) {
		parked := doc.PendingStats().Items
		fmt.Println("structs", parked+doc.StructCount(), "parked", parked)
	})

	// Parked content fires no OnCommit, so it is not in the estimate.
	var size stateSize
	encodes := 0
	doc.OnCommit(func(c crdt.CommittedUpdate) {
		size.add(doc, c.Update)
		if size.bytes > maxBytes {
			size.encode(doc)
			encodes++
		}
	})

	peer := crdt.New(crdt.WithClientID(1))
	text := peer.GetText("t")
	var updates [][]byte
	peer.OnUpdate(func(update []byte, _ any) { updates = append(updates, update) })
	for _, s := range []string{"a", "b", "c"} {
		peer.Transact(func(txn *crdt.Transaction) { text.Insert(txn, 0, s, nil) })
	}
	for _, i := range []int{0, 2, 1} { // the third arrives before the second
		if err := crdt.ApplyUpdateV1(doc, updates[i], nil); err != nil {
			panic(err)
		}
	}
	fmt.Println("estimate covers the state:", size.bytes >= len(crdt.EncodeStateAsUpdateV1(doc, nil)), "encodes:", encodes)
	// Output:
	// structs 1 parked 0
	// structs 2 parked 1
	// structs 3 parked 0
	// estimate covers the state: true encodes: 0
}
