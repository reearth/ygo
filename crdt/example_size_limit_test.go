package crdt_test

import (
	"fmt"
	"sync"

	"github.com/reearth/ygo/crdt"
)

// sizeWatch estimates a document's encoded size from its commits, and encodes
// the document only when the estimate passes limit.
type sizeWatch struct {
	doc   *crdt.Doc
	limit int
	over  func(bytes int) // called with the exact size; must not edit doc

	mu             sync.Mutex // OnCommit callbacks can run concurrently
	bytes, structs int        // the estimate, and StructCount when it was made
	next           int        // the estimate that causes the next encode
	encodes        int
}

// structBytes is allowed for each struct an update adds or splits: a deletion
// of a few bytes can split a run into three, each with a header of its own. It
// is an estimate, not a bound the encoding guarantees.
const structBytes = 40

// watchSize starts from doc's size now, so doc may already hold content.
func watchSize(doc *crdt.Doc, limit int, over func(bytes int)) *sizeWatch {
	w := &sizeWatch{doc: doc, limit: limit, over: over}
	w.mu.Lock()
	defer w.mu.Unlock()
	doc.OnCommit(func(c crdt.CommittedUpdate) { w.add(c.Update) })
	w.encode()
	return w
}

func (w *sizeWatch) add(update []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := w.doc.StructCount()
	w.bytes += len(update) + structBytes*max(0, n-w.structs)
	w.structs = n
	if w.bytes > w.next {
		w.encode()
	}
}

func (w *sizeWatch) encode() {
	// Counted first: a commit in between is then counted twice, not missed.
	w.structs = w.doc.StructCount()
	w.bytes = len(crdt.EncodeStateAsUpdateV1(w.doc, nil))
	w.encodes++
	// Near or past the limit, wait for a tenth of it more before the next encode,
	// so a report can come that much late.
	w.next = max(w.limit, w.bytes+w.limit/10)
	if w.bytes > w.limit {
		w.over(w.bytes)
	}
}

// ExampleDoc_StructCount watches how large a document is as remote updates
// arrive, without encoding it after each one.
func ExampleDoc_StructCount() {
	doc := crdt.New()

	// Runs after every apply that is not refused whole, also one that only
	// parked. Read the parked structs first: a concurrent apply that lands them
	// in between is then counted twice, not missed.
	doc.OnAfterTransaction(func(*crdt.Transaction) {
		parked := doc.PendingStats().Items
		fmt.Println("structs", parked+doc.StructCount(), "parked", parked)
	})
	// Parked content fires no OnCommit, so the estimate leaves it out until it
	// lands.
	watchSize(doc, 1000, func(int) { fmt.Println("over 1000 bytes") })

	peer := crdt.New(crdt.WithClientID(1))
	text := peer.GetText("t")
	var updates [][]byte
	peer.OnUpdate(func(update []byte, _ any) { updates = append(updates, update) })
	for _, s := range []string{"a", "b", string(make([]byte, 1000))} {
		peer.Transact(func(txn *crdt.Transaction) { text.Insert(txn, 0, s, nil) })
	}
	for _, i := range []int{0, 2, 1} { // the third arrives before the second
		if err := crdt.ApplyUpdateV1(doc, updates[i], nil); err != nil {
			panic(err)
		}
	}
	// Output:
	// structs 1 parked 0
	// structs 2 parked 1
	// structs 3 parked 0
	// over 1000 bytes
}
