package crdt

import (
	"strings"
	"testing"

	"github.com/reearth/ygo/encoding"
)

// tripChar is one character of client at clock, typed after origin.
type tripChar struct {
	client ClientID
	clock  uint64
	origin ID
	s      string
}

// tripCharsUpdate encodes chars as a V1 update, one group per character, in order.
func tripCharsUpdate(chars ...tripChar) []byte {
	enc := encoding.NewEncoder()
	enc.WriteVarUint(uint64(len(chars)))
	for _, c := range chars {
		enc.WriteVarUint(1)
		enc.WriteVarUint(uint64(c.client))
		enc.WriteVarUint(c.clock)
		enc.WriteUint8(wireString | flagHasOrigin)
		enc.WriteVarUint(uint64(c.origin.Client))
		enc.WriteVarUint(c.origin.Clock)
		enc.WriteVarString(c.s)
	}
	enc.WriteVarUint(0)
	return append([]byte(nil), enc.Bytes()...)
}

// A parked item that fits the bound integrates on a later bounded apply, even
// when the apply that filled its gap left its drain none of the bound.
func TestUnit_IntegrateScan_ItemReadiedByATrippedApplyIntegratesLater(t *testing.T) {
	const l, bound = 200, 100
	state := EncodeStateAsUpdateV1(chainedList(t, l), nil)
	fits := tripCharsUpdate(tripChar{20, 1, ID{5, 95}, "y"}) // waits on client 20's clock 0; scans about 10
	tooBig := originAtTheStartFrom(1, 1)                     // waits on client 9's clock 0; scans 199
	fillsGapThenTrips := tripCharsUpdate(
		tripChar{20, 0, ID{6, 99}, "g"}, // fills the first item's gap
		tripChar{7, 0, ID{5, 0}, "z"},   // scans 199
	)
	for _, form := range applyForms {
		t.Run(form.name, func(t *testing.T) {
			doc := boundTo(t, state, bound)
			for _, u := range [][]byte{fits, tooBig, editFrom(9)} {
				if err := form.apply(doc, u, fromAClient); err != nil {
					t.Fatal(err)
				}
			}
			if err := form.apply(doc, fillsGapThenTrips, fromAClient); err == nil {
				t.Fatal("the apply that fills the gap passes the bound, want ErrIntegrateScanBudget")
			}
			for i := range 3 {
				if err := form.apply(doc, editFrom(ClientID(100+i)), fromAClient); err != nil {
					t.Fatal(err)
				}
			}
			if !strings.Contains(doc.GetText("t").ToString(), "y") {
				t.Fatalf("the item that fits the bound is still parked with %d others", len(doc.store.pending.items)-1)
			}
		})
	}
}

// An item too big for the bound does not keep an independent item that fits
// parked: a later apply with the same bound integrates the one that fits.
func TestUnit_IntegrateScan_OversizedItemDoesNotBlockOneThatFits(t *testing.T) {
	const l, bound = 200, 100
	state := EncodeStateAsUpdateV1(chainedList(t, l), nil)
	for _, form := range applyForms {
		t.Run(form.name, func(t *testing.T) {
			doc := boundTo(t, state, bound)
			for _, u := range [][]byte{
				originAtTheStartFrom(1, 1),                       // waits on client 9's clock 0; scans 199
				tripCharsUpdate(tripChar{20, 1, ID{5, 95}, "y"}), // waits on client 20's clock 0; scans about 10
				editFrom(9), // readies the first
				tripCharsUpdate(tripChar{20, 0, ID{6, 99}, "g"}), // readies the second
			} {
				if err := form.apply(doc, u, fromAClient); err != nil {
					t.Fatal(err)
				}
			}
			for i := range 3 {
				if err := form.apply(doc, editFrom(ClientID(100+i)), fromAClient); err != nil {
					t.Fatal(err)
				}
			}
			if !strings.Contains(doc.GetText("t").ToString(), "y") {
				t.Fatalf("the item that fits the bound is still parked with %d others", len(doc.store.pending.items)-1)
			}
			if got := len(doc.store.pending.items); got != 1 {
				t.Fatalf("%d items parked, want only the one too big for the bound", got)
			}
		})
	}
}

// An item the drain did not reach before it tripped on another is tried by a
// later apply with the same bound.
func TestUnit_IntegrateScan_ItemADrainDidNotReachIsTriedLater(t *testing.T) {
	const l, bound = 200, 100
	state := EncodeStateAsUpdateV1(chainedList(t, l), nil)
	for _, form := range applyForms {
		t.Run(form.name, func(t *testing.T) {
			doc := boundTo(t, state, bound)
			for _, u := range [][]byte{
				originAtTheStartFrom(1, 1),                      // waits on client 9's clock 0; scans 199
				tripCharsUpdate(tripChar{21, 0, ID{9, 0}, "y"}), // waits on client 9's clock 0; scans nothing
				tripCharsUpdate(tripChar{9, 0, ID{6, 99}, "q"}), // readies both; the drain trips on the first
			} {
				if err := form.apply(doc, u, fromAClient); err != nil {
					t.Fatal(err)
				}
			}
			if err := form.apply(doc, editFrom(100), fromAClient); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(doc.GetText("t").ToString(), "y") {
				t.Fatalf("the item the drain did not reach is still parked with %d others", len(doc.store.pending.items)-1)
			}
		})
	}
}

// A drain removes a parked item that a resend already integrated, though the
// bound once stopped its scan.
func TestUnit_IntegrateScan_DrainDropsAnItemAResendCovered(t *testing.T) {
	const l, bound = 200, 100
	state := EncodeStateAsUpdateV1(chainedList(t, l), nil)
	for _, form := range applyForms {
		t.Run(form.name, func(t *testing.T) {
			doc := boundTo(t, state, bound)
			for _, u := range [][]byte{originAtTheStartFrom(1, 1), editFrom(9)} {
				if err := form.apply(doc, u, fromAClient); err != nil {
					t.Fatal(err)
				}
			}
			scanBounds.Store(doc, 2*bound) // a resend that fits, leaving its drain too little
			if err := form.apply(doc, originAtTheStartFrom(1, 1), fromAClient); err != nil {
				t.Fatal(err)
			}
			scanBounds.Store(doc, bound)
			for _, u := range [][]byte{tripCharsUpdate(tripChar{20, 1, ID{6, 99}, "y"}), editFrom(20)} {
				if err := form.apply(doc, u, fromAClient); err != nil {
					t.Fatal(err)
				}
			}
			if p := doc.store.pending; p != nil {
				t.Fatalf("%d items still parked, want none", len(p.items))
			}
		})
	}
}

// A parked item the bound stopped resolves on a later same-bound apply once
// the GC collects its parent, though no clock it waits on advances.
func TestUnit_IntegrateScan_ItemWhoseParentIsCollectedResolves(t *testing.T) {
	const l, bound = 200, 100
	a, b := New(WithClientID(5)), New(WithClientID(6))
	am := a.GetMap("m")
	a.Transact(func(txn *Transaction) { am.Set(txn, "k", NewTextPrelim()) })
	if err := ApplyUpdateV1(b, EncodeStateAsUpdateV1(a, nil), nil); err != nil {
		t.Fatal(err)
	}
	nested := func(d *Doc) *YText { v, _ := d.GetMap("m").Get("k"); return v.(*YText) }
	for i := range l {
		from, to := a, b
		if i%2 == 1 {
			from, to = b, a
		}
		sv := to.StateVector()
		text := nested(from)
		from.Transact(func(txn *Transaction) { text.Insert(txn, text.Len(), "c", nil) })
		if err := ApplyUpdateV1(to, EncodeStateAsUpdateV1(from, sv), nil); err != nil {
			t.Fatal(err)
		}
	}
	state := EncodeStateAsUpdateV1(a, nil)
	sv := a.StateVector()
	a.Transact(func(txn *Transaction) { am.Delete(txn, "k") })
	deleteParent := EncodeStateAsUpdateV1(a, sv)

	for _, form := range applyForms {
		t.Run(form.name, func(t *testing.T) {
			doc := boundTo(t, state, bound)
			for _, u := range [][]byte{
				tripCharsUpdate(tripChar{9, 1, ID{5, 1}, "x"}),  // waits on client 9's clock 0; scans 199
				tripCharsUpdate(tripChar{9, 0, ID{6, 99}, "q"}), // readies it; the drain trips
				editFrom(100), // tries it again: still too big
				deleteParent,  // the GC collects its parent
				editFrom(101),
			} {
				if err := form.apply(doc, u, fromAClient); err != nil {
					t.Fatal(err)
				}
			}
			if p := doc.store.pending; p != nil {
				t.Fatalf("%d items still parked, want none", len(p.items))
			}
		})
	}
}

// A drain that trips with no queue left to park records nothing and does not
// panic.
func TestUnit_IntegrateScan_DrainTripWithNoQueue(t *testing.T) {
	doc := New()
	doc.store.pending = &pendingUpdate{missing: StateVector{}}
	doc.Transact(func(txn *Transaction) {
		txn.Local = false
		txn.scanBounded, txn.scanLeft = true, 4
		drainParked(txn, func(txn *Transaction) {
			txn.doc.store.pending = nil
			panic(integrateScanBudgetExceeded{left: 2})
		})
	})
	if doc.store.pending != nil {
		t.Fatalf("pending = %+v, want none", doc.store.pending)
	}
}
