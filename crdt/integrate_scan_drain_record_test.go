package crdt

import "testing"

// drainTrippingAt runs drainParked on doc in a remote transaction whose scans
// have left of the bound, with a drain that trips at once with tripLeft.
func drainTrippingAt(doc *Doc, left, tripLeft uint32, drain func(*Transaction)) {
	doc.Transact(func(txn *Transaction) {
		txn.Local = false
		txn.scanBounded, txn.scanLeft = true, left
		drainParked(txn, func(txn *Transaction) {
			if drain != nil {
				drain(txn)
			}
			panic(integrateScanBudgetExceeded{left: tripLeft})
		})
	})
}

// A drain that begins with none of the bound left keeps the queue's record of
// what its tripped item needs; one that begins with some records its own trip.
func TestUnit_IntegrateScan_DrainWithNothingLeftKeepsTheTripRecord(t *testing.T) {
	for _, tc := range []struct {
		name           string
		left, tripLeft uint32
		want           uint32
	}{
		{"nothing left", 0, 0, 7},
		{"some left", 5, 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := New()
			doc.store.pending = &pendingUpdate{missing: StateVector{}, tripped: true, scanLeft: 7}
			drainTrippingAt(doc, tc.left, tc.tripLeft, nil)
			p := doc.store.pending
			if p == nil || !p.tripped || p.scanLeft != tc.want {
				t.Fatalf("pending = %+v, want tripped with scanLeft %d", p, tc.want)
			}
		})
	}
}

// A drain that trips with no queue left to park records nothing and does not
// panic.
func TestUnit_IntegrateScan_DrainTripWithNoQueue(t *testing.T) {
	doc := New()
	doc.store.pending = &pendingUpdate{missing: StateVector{}}
	drainTrippingAt(doc, 4, 2, func(txn *Transaction) { txn.doc.store.pending = nil })
	if doc.store.pending != nil {
		t.Fatalf("pending = %+v, want none", doc.store.pending)
	}
}
