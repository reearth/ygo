package crdt

import (
	"errors"
	"math"
	"math/rand/v2"
	"reflect"
	"testing"
	"time"
)

// The pending cap's check costs a keystroke no allocation in V1 and V2, and
// leaves the V2 decoder where the apply begins to read.
func TestUnit_PendingBudget_CheckBeforeApplyAllocatesNothingForAKeystroke(t *testing.T) {
	base := New(WithClientID(1))
	text := base.GetText("t")
	base.Transact(func(txn *Transaction) { text.Insert(txn, 0, "hello world", nil) })
	state := EncodeStateAsUpdateV1(base, nil)
	sv := base.StateVector()
	base.Transact(func(txn *Transaction) { text.Insert(txn, 3, "x", nil) })
	keystroke := EncodeStateAsUpdateV1(base, sv)
	keystrokeV2, err := UpdateV1ToV2(keystroke)
	if err != nil {
		t.Fatal(err)
	}
	doc := New()
	if err := ApplyUpdateV1(doc, state, nil); err != nil {
		t.Fatal(err)
	}
	docSV := doc.StateVector()

	v1 := newPendingBudget(doc, docSV, keystroke, false)
	if n := testing.AllocsPerRun(100, func() {
		if err := v1.checkBeforeApply(len(keystroke)); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Fatalf("the V1 check allocated %v times", n)
	}
	// A room too small for the cheap bound takes the exact check, which
	// allocates only its state vector.
	walked := v1
	walked.remaining = len(keystroke)/2 - 1
	if n := testing.AllocsPerRun(100, func() {
		if !walked.mayParkPastRoom(len(keystroke)) {
			t.Fatal("the cheap bound passed; the check was not taken")
		}
		fresh := walked
		if err := fresh.checkBeforeApply(len(keystroke)); err != nil {
			t.Fatal(err)
		}
	}); n > 2 {
		t.Fatalf("the V1 check allocated %v times", n)
	}

	dec, err := newV2Decoder(keystrokeV2)
	if err != nil {
		t.Fatal(err)
	}
	initial := *dec
	v2 := newPendingBudget(doc, docSV, keystrokeV2, true)
	v2.v2Start, v2.v2Rest = &initial, *dec.restDec
	if n := testing.AllocsPerRun(100, func() {
		if err := v2.checkBeforeApply(len(keystrokeV2)); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Fatalf("the V2 check allocated %v times", n)
	}
	if start := v2.v2Rest; len(dec.restDec.RemainingBytes()) != len(start.RemainingBytes()) {
		t.Fatal("the V2 check moved the apply's decoder")
	}
	// The exact check too reads copies, never the column cursors every pass
	// starts from.
	columns := initial
	exact := v2
	exact.remaining = 0 // the keystroke parks nothing, so it passes only the exact check
	if !exact.mayParkPastRoom(len(keystrokeV2)) {
		t.Fatal("the cheap bound passed; the exact V2 check was not taken")
	}
	if err := exact.checkBeforeApply(len(keystrokeV2)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(columns, initial) || !reflect.DeepEqual(columns, *dec) {
		t.Fatal("the V2 checks moved the column cursors")
	}
	if err := ApplyUpdateV2(doc, keystrokeV2, nil); err != nil {
		t.Fatal(err)
	}
	if got := doc.GetText("t").ToString(); got != "helxlo world" {
		t.Fatalf("the text is %q", got)
	}

	// A document without the keystroke's origin parks it, and no room is left.
	gap := New()
	refused := newPendingBudget(gap, gap.StateVector(), keystroke, false)
	refused.remaining = 0
	if err := refused.checkBeforeApply(len(keystroke)); !errors.Is(err, ErrInvalidUpdate) {
		t.Fatalf("the V1 check let a keystroke park past the cap: err %v, want ErrInvalidUpdate", err)
	}
	gapDec, err := newV2Decoder(keystrokeV2)
	if err != nil {
		t.Fatal(err)
	}
	gapStart := *gapDec
	refusedV2 := newPendingBudget(gap, gap.StateVector(), keystrokeV2, true)
	refusedV2.v2Start, refusedV2.v2Rest = &gapStart, *gapDec.restDec
	refusedV2.remaining = 0
	if err := refusedV2.checkBeforeApply(len(keystrokeV2)); !errors.Is(err, ErrInvalidUpdate) {
		t.Fatalf("the V2 check let a keystroke park past the cap: err %v, want ErrInvalidUpdate", err)
	}
}

// The lenient readers read each struct as the validating scanner does and end
// where it ends.
func TestUnit_PendingBudget_LenientReadersAndStructCountMatchTheScanner(t *testing.T) {
	type read struct {
		length  uint64
		skip    bool
		deps    [3]ID
		numDeps int
	}
	// scan reads every struct of the update through next, after header reads
	// the group framing.
	scan := func(header func() uint64, client func() ClientID, next func() read) (reads []read, want int) {
		clients := header()
		for range clients {
			n := header()
			want += int(n)
			client()
			header()
			for range n {
				reads = append(reads, next())
			}
		}
		return reads, want
	}
	count := func(t *testing.T, v1 []byte) {
		t.Helper()
		v2, err := UpdateV1ToV2(v1)
		if err != nil {
			t.Fatal(err)
		}
		for _, isV2 := range []bool{false, true} {
			update := v1
			if isV2 {
				update = v2
			}
			full := newPendingScanner(update, isV2)
			wantReads, want := scan(full.uint, full.client, func() read {
				l, s, d, n := full.item()
				return read{l, s, d, n}
			})
			if full.err != nil {
				t.Fatal(full.err)
			}
			lenient := newPendingScanner(update, isV2)
			lenient.lenient = true
			gotReads, _ := scan(lenient.uint, lenient.client, func() read {
				l, s, d, n := lenient.item()
				return read{l, s, d, n}
			})
			if lenient.err != nil || !reflect.DeepEqual(gotReads, wantReads) {
				t.Fatalf("V2 %v: the lenient scanner read %v (err %v); the scanner reads %v", isV2, gotReads, lenient.err, wantReads)
			}
			if !isV2 {
				if got, want := lenient.rest.Remaining(), full.rest.Remaining(); got != want {
					t.Fatalf("the lenient scanner ends %d bytes before the end, the scanner %d", got, want)
				}
				f := v1Frame{buf: update}
				frameReads, _ := scan(f.uint, func() ClientID { return ClientID(f.uint()) }, func() read {
					l, s, d, n := f.item()
					return read{l, s, d, n}
				})
				if f.err != nil || !reflect.DeepEqual(frameReads, wantReads) {
					t.Fatalf("the V1 frame read %v (err %v); the scanner reads %v", frameReads, f.err, wantReads)
				}
				if got, want := len(update)-f.p, full.rest.Remaining(); got != want {
					t.Fatalf("the V1 frame ends %d bytes before the end, the scanner %d", got, want)
				}
				continue
			}
			d, err := newV2Decoder(update)
			if err != nil {
				t.Fatal(err)
			}
			f := v2Frame{d: d}
			frameReads, _ := scan(f.uint, f.client, func() read {
				l, s, deps, n := f.item()
				return read{l, s, deps, n}
			})
			if f.err != nil || !reflect.DeepEqual(frameReads, wantReads) {
				t.Fatalf("the V2 frame read %v (err %v); the scanner reads %v", frameReads, f.err, wantReads)
			}
			if got, want := d.restDec.Remaining(), full.rest.Remaining(); got != want {
				t.Fatalf("the V2 frame ends %d bytes before the end, the scanner %d", got, want)
			}
			if d, err = newV2Decoder(update); err != nil {
				t.Fatal(err)
			}
			if got, err := v2StructCount(d, false); err != nil || got != want {
				t.Fatalf("v2StructCount = %d, %v; the scan reads %d structs", got, err, want)
			}
			d, err = newV2Decoder(update)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := v2StructCount(d, true); err != nil || got != want {
				t.Fatalf("v2StructCount to the end = %d, %v; the scan reads %d structs", got, err, want)
			}
			walked, errWalked := decodeDeleteSetV2(d)
			scanned, errScanned := decodeDeleteSetV2(full.v2)
			if errWalked != nil || errScanned != nil {
				t.Fatalf("the delete set does not read: %v, %v", errWalked, errScanned)
			}
			if !reflect.DeepEqual(walked.clients, scanned.clients) {
				t.Fatalf("the delete set read after the walk is %v, after the full scan %v", walked.clients, scanned.clients)
			}
		}
	}
	rng := rand.New(rand.NewPCG(340, 2526))
	for range 300 {
		_, update := gappedUpdate(t, rng)
		count(t, update)
	}

	// V2 writes the highest client first, so the walk steps over client 2's
	// rest content to reach client 1's header.
	doc := New(WithClientID(2))
	text, arr, m := doc.GetText("t"), doc.GetArray("a"), doc.GetMap("m")
	doc.Transact(func(txn *Transaction) {
		text.Insert(txn, 0, "hello", nil)
		text.InsertEmbed(txn, 5, map[string]any{"image": "x.png"}, nil)
		text.Format(txn, 0, 3, map[string]any{"bold": true, "link": map[string]any{"href": "a"}})
		arr.Insert(txn, 0, []any{1, "two", []byte{3}, map[string]any{"four": 4.5}, nil, true})
		m.Set(txn, "bin", []byte{1, 2, 3})
		m.Set(txn, "sub", New())
		m.Set(txn, "nested", NewMapPrelim())
		arr.Insert(txn, 1, []any{7, 8})
	})
	doc.Transact(func(txn *Transaction) { text.Delete(txn, 1, 2) })
	second := New(WithClientID(1))
	if err := ApplyUpdateV1(second, EncodeStateAsUpdateV1(doc, nil), nil); err != nil {
		t.Fatal(err)
	}
	secondText := second.GetText("t")
	second.Transact(func(txn *Transaction) { secondText.Insert(txn, 0, "z", nil) })
	count(t, EncodeStateAsUpdateV1(second, nil))
}

// emptyJSONUpdateV2 is a V2 update of structs ready to integrate, each a
// ContentJSON of n empty values, which the lengths column holds in a few bytes,
// and of ranges delete ranges for a client nobody has.
func emptyJSONUpdateV2(structs, n, ranges int) []byte {
	e2 := newV2Encoder()
	e2.restEnc.WriteVarUint(1)
	e2.restEnc.WriteVarUint(uint64(structs))
	e2.writeClient(1)
	e2.restEnc.WriteVarUint(0)
	for range structs {
		e2.writeInfo(wireJSON)
		e2.writeParentInfo(true)
		e2.writeString("t")
		e2.writeLen(n)
		for range n {
			e2.writeString("")
		}
	}
	ds := newDeleteSet()
	for i := range ranges {
		ds.add(ID{Client: 99, Clock: uint64(2 * i)}, 1)
	}
	encodeDeleteSetV2(e2, ds)
	return e2.toBytes()
}

// The cap checks stop at an empty JSON value, as the apply does, rather than
// walking every value the lengths column repeats for free: the item check
// when the structs pass the room only by its exact check, and the parked
// delete check when the delete set is what takes it past the room.
func TestUnit_PendingBudget_EmptyJSONValueStopsTheCheck(t *testing.T) {
	for _, tc := range []struct {
		name          string
		limit, ranges int
	}{
		{"items", 1, 0},
		{"parked deletes", 64, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cost := func(n int) time.Duration {
				update := emptyJSONUpdateV2(32, n, tc.ranges)
				best := time.Duration(math.MaxInt64)
				for range 5 {
					doc := New(WithMaxPendingItems(tc.limit))
					start := time.Now()
					err := ApplyUpdateV2(doc, update, nil)
					best = min(best, time.Since(start))
					if !errors.Is(err, ErrInvalidUpdate) {
						t.Fatalf("err = %v", err)
					}
				}
				return best
			}
			small, large := cost(1<<10), cost(1<<18)
			if large > 8*small+time.Millisecond {
				t.Fatalf("256 times the values cost %v against %v", large, small)
			}
		})
	}
}
