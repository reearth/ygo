package crdt

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"unicode/utf8"
)

// buildCell constructs the shape a Jupyter notebook cell has — a Y.Map holding a
// Y.Text — which is the case these constructors exist for.
func buildCell(doc *Doc, arrName, text string) {
	cells := doc.GetArray(arrName)
	doc.Transact(func(txn *Transaction) {
		cell := NewMapPrelim()
		src := NewTextPrelim()
		src.Insert(txn, 0, text, nil)
		cell.Set(txn, "cell_type", "markdown")
		cell.Set(txn, "source", src)
		cell.Set(txn, "metadata", NewMapPrelim())
		cells.PushType(txn, cell)
	})
}

func TestPrelimMapStagesSetsUntilAttached(t *testing.T) {
	doc := New()
	root := doc.GetArray("root") // hoisted: GetArray locks the doc, Transact holds that lock
	m := NewMapPrelim()

	doc.Transact(func(txn *Transaction) {
		m.Set(txn, "a", "1")
		m.Set(txn, "b", "2")
	})
	// Staged, so the map reads back its own content — but nothing has
	// materialised into the document yet.
	if got := m.Keys(); len(got) != 2 {
		t.Fatalf("detached map has keys %v, want 2 (staged Sets must be readable)", got)
	}
	if v, ok := m.Get("a"); !ok || v != "1" {
		t.Fatalf(`detached Get("a") = %v, %v; want "1", true`, v, ok)
	}
	if !m.Has("b") {
		t.Fatal(`detached Has("b") = false, want true`)
	}
	if got := root.Len(); got != 0 {
		t.Fatalf("root has %d items before attach, want 0 (staging must not materialise)", got)
	}

	doc.Transact(func(txn *Transaction) { root.PushType(txn, m) })
	if got := len(m.Keys()); got != 2 {
		t.Fatalf("attached map has %d keys, want 2 (staged Sets must materialise)", got)
	}
}

func TestForEachAgreesAcrossTheAttachBoundary(t *testing.T) {
	// ForEach must report the same thing either side of attach, like the other
	// reads. Note both walks yield plain values only — a nested type is skipped
	// attached, so it is skipped detached too rather than inventing a
	// difference here.
	doc := New()
	root := doc.GetArray("root")
	arr := NewArrayPrelim()
	m := NewMapPrelim()
	doc.Transact(func(txn *Transaction) {
		arr.Push(txn, []any{"a", "b"})
		arr.PushType(txn, NewMapPrelim())
		arr.Push(txn, []any{"c"})
		m.Set(txn, "k1", "v1")
		m.Set(txn, "nested", NewArrayPrelim())
		m.Set(txn, "k2", "v2")
	})

	collectArr := func() string {
		var got []string
		arr.ForEach(func(i int, v any) { got = append(got, fmt.Sprintf("%d=%v", i, v)) })
		return fmt.Sprint(got)
	}
	collectMap := func() string {
		got := map[string]any{}
		m.ForEach(func(k string, v any) { got[k] = v })
		return fmt.Sprint(len(got), got["k1"], got["k2"], got["nested"])
	}

	arrBefore, mapBefore := collectArr(), collectMap()
	doc.Transact(func(txn *Transaction) {
		root.PushType(txn, arr)
		root.PushType(txn, m)
	})
	if after := collectArr(); after != arrBefore {
		t.Fatalf("array ForEach: %s detached, %s attached; want identical", arrBefore, after)
	}
	if after := collectMap(); after != mapBefore {
		t.Fatalf("map ForEach: %s detached, %s attached; want identical", mapBefore, after)
	}
	if arrBefore != "[0=a 1=b 2=c]" {
		t.Fatalf("array ForEach = %s, want [0=a 1=b 2=c]", arrBefore)
	}
}

func TestDetachedBoundariesMatchAttached(t *testing.T) {
	// Every mutation must behave identically on a staged array and an attached
	// one — the staged path may not invent its own boundary rules. Attached
	// semantics, verified empirically: Move lands the element AT toIndex; any
	// unresolvable index (negative or past the end) anchors at the tail for
	// Insert and Move's target; a negative fromIndex or Delete start resolves
	// to the first element; a fromIndex or Delete start past the end no-ops.
	ops := []struct {
		name string
		run  func(txn *Transaction, a *YArray)
	}{
		{"move interior forward", func(txn *Transaction, a *YArray) { a.Move(txn, 0, 1) }},
		{"move interior backward", func(txn *Transaction, a *YArray) { a.Move(txn, 2, 1) }},
		{"move to end", func(txn *Transaction, a *YArray) { a.Move(txn, 0, 3) }},
		{"move to negative", func(txn *Transaction, a *YArray) { a.Move(txn, 0, -1) }},
		{"move to past end", func(txn *Transaction, a *YArray) { a.Move(txn, 0, 99) }},
		{"move from negative", func(txn *Transaction, a *YArray) { a.Move(txn, -1, 1) }},
		{"move from past end", func(txn *Transaction, a *YArray) { a.Move(txn, 50, 0) }},
		{"move same index", func(txn *Transaction, a *YArray) { a.Move(txn, 1, 1) }},
		{"insert beyond end", func(txn *Transaction, a *YArray) { a.Insert(txn, 10, []any{"x"}) }},
		{"insert negative", func(txn *Transaction, a *YArray) { a.Insert(txn, -1, []any{"x"}) }},
		{"delete negative start", func(txn *Transaction, a *YArray) { a.Delete(txn, -1, 2) }},
		{"delete past end", func(txn *Transaction, a *YArray) { a.Delete(txn, 50, 1) }},
		{"delete over-length", func(txn *Transaction, a *YArray) { a.Delete(txn, 2, 99) }},
	}
	for _, op := range ops {
		attachedDoc := New()
		attached := attachedDoc.GetArray("a")
		attachedDoc.Transact(func(txn *Transaction) {
			attached.Push(txn, []any{"a", "b", "c"})
			op.run(txn, attached)
		})

		stagedDoc := New()
		root := stagedDoc.GetArray("root")
		staged := NewArrayPrelim()
		stagedDoc.Transact(func(txn *Transaction) {
			staged.Push(txn, []any{"a", "b", "c"})
			op.run(txn, staged)
			root.PushType(txn, staged)
		})

		want, got := fmt.Sprint(attached.ToSlice()), fmt.Sprint(staged.ToSlice())
		if got != want {
			t.Errorf("%s: attached %s, staged %s — boundary semantics must agree", op.name, want, got)
		}
	}

	// Reads at the same boundaries, plus a missing-key delete.
	doc := New()
	arr := NewArrayPrelim()
	m := NewMapPrelim()
	doc.Transact(func(txn *Transaction) {
		arr.Push(txn, []any{"a"})
		m.Set(txn, "k", "v")
		m.Delete(txn, "missing") // no-op, like an attached map
	})
	if got := arr.Get(99); got != nil {
		t.Errorf("detached Get(99) = %v, want nil", got)
	}
	if got := arr.Get(-1); got != nil {
		t.Errorf("detached Get(-1) = %v, want nil", got)
	}
	if v, ok := m.Get("missing"); ok || v != nil {
		t.Errorf(`detached Get("missing") = %v, %v; want nil, false`, v, ok)
	}
	if m.Has("missing") {
		t.Error(`detached Has("missing") = true, want false`)
	}
	if got := m.Keys(); len(got) != 1 || got[0] != "k" {
		t.Errorf("Delete of a missing key disturbed the staged entries: %v", got)
	}
}

func TestDetachedMoveEmitsNoContentMove(t *testing.T) {
	// Reordering staged content must not put ContentMove (a ygo wire
	// extension, see #207) on the wire: other implementations mis-parse it,
	// usually silently. Under the previous replay model this move materialised
	// as a real Move at attach, and pycrdt read the pre-move order while ygo
	// read the moved one.
	doc := New()
	root := doc.GetArray("root")
	inner := NewArrayPrelim()
	doc.Transact(func(txn *Transaction) {
		inner.Push(txn, []any{"a", "b", "c"})
		inner.Move(txn, 0, 3)
		root.PushType(txn, inner)
	})

	dst := New()
	if err := dst.ApplyUpdate(doc.EncodeStateAsUpdate()); err != nil {
		t.Fatalf("ApplyUpdate: %v", err)
	}
	decoded, ok := dst.GetArray("root").Get(0).(*YArray)
	if !ok {
		t.Fatalf("root[0] is %T, want *YArray", dst.GetArray("root").Get(0))
	}
	for item := decoded.start; item != nil; item = item.Right {
		if _, isMove := item.Content.(*ContentMove); isMove {
			t.Fatal("a detached Move emitted ContentMove; staged content must reorder instead")
		}
	}
	if got := fmt.Sprint(decoded.ToSlice()); got != "[b c a]" {
		t.Fatalf("decoded order = %s, want [b c a]", got)
	}
}

func TestDetachedReadsUnwrapStagedNestedTypes(t *testing.T) {
	// A staged nested type reads back as its live handle, and renders through
	// ToJSON, exactly as it would once attached.
	doc := New()
	outer := NewMapPrelim()
	inner := NewMapPrelim()
	list := NewArrayPrelim()
	el := NewYXmlElement("div")
	xtext := NewYXmlText()
	arr := NewArrayPrelim()
	// arrInner is a separate handle for the array read: this test originally
	// staged `inner` on BOTH outer and arr, which is exactly the
	// double-staging #222 now rejects at the call site (had both containers
	// been attached, the second attach would have panicked in flushPrelim).
	arrInner := NewMapPrelim()
	doc.Transact(func(txn *Transaction) {
		inner.Set(txn, "deep", "value")
		list.Push(txn, []any{1.0, 2.0})
		outer.Set(txn, "inner", inner)
		outer.Set(txn, "list", list)
		outer.Set(txn, "el", el)
		outer.Set(txn, "xtext", xtext)
		arrInner.Set(txn, "deep", "value")
		arr.PushType(txn, arrInner)
	})

	if got, ok := outer.Get("inner"); !ok || got != any(inner) {
		t.Fatalf(`detached Get("inner") = %v, %v; want the staged *YMap handle`, got, ok)
	}
	if got := arr.Get(0); got != any(arrInner) {
		t.Fatalf("detached array Get(0) = %v, want the staged *YMap handle", got)
	}

	b, err := outer.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("detached ToJSON %s: %v", b, err)
	}
	nested, isMap := got["inner"].(map[string]any)
	if !isMap || nested["deep"] != "value" {
		t.Fatalf("inner rendered as %v, want {deep: value}", got["inner"])
	}
	if items, isArr := got["list"].([]any); !isArr || len(items) != 2 {
		t.Fatalf("list rendered as %v, want two items", got["list"])
	}
	if s, isStr := got["el"].(string); !isStr || s == "" {
		t.Fatalf("el rendered as %v, want XML markup", got["el"])
	}
	if _, isStr := got["xtext"].(string); !isStr {
		t.Fatalf("xtext rendered as %v, want a string", got["xtext"])
	}
}

func TestPrelimReadsSurviveTheAttachBoundary(t *testing.T) {
	// The same reads must answer identically either side of attach — the point
	// of staging state rather than buffering calls.
	doc := New()
	root := doc.GetArray("root")
	cell := NewMapPrelim()
	body := NewTextPrelim()
	inner := NewArrayPrelim()
	doc.Transact(func(txn *Transaction) {
		body.Insert(txn, 0, "note", nil)
		inner.Push(txn, []any{"x", "y"})
		cell.Set(txn, "source", body)
		cell.Set(txn, "outputs", inner)
		cell.Set(txn, "cell_type", "markdown")
	})

	before, err := cell.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	doc.Transact(func(txn *Transaction) { root.PushType(txn, cell) })
	after, err := cell.ToJSON()
	if err != nil {
		t.Fatal(err)
	}

	var b, a map[string]any
	if err := json.Unmarshal(before, &b); err != nil {
		t.Fatalf("detached ToJSON %s: %v", before, err)
	}
	if err := json.Unmarshal(after, &a); err != nil {
		t.Fatal(err)
	}
	// YText stages deferred ops (matching Yjs's Y.Text._pending), so its
	// detached content is not readable; the map and array staging is.
	if b["cell_type"] != "markdown" {
		t.Fatalf("detached cell_type = %v, want markdown", b["cell_type"])
	}
	if got, want := fmt.Sprint(b["outputs"]), fmt.Sprint(a["outputs"]); got != want {
		t.Fatalf("outputs read %s detached and %s attached; want identical", got, want)
	}
	if a["source"] != "note" {
		t.Fatalf("attached source = %v, want note", a["source"])
	}
}

func TestPrelimTextBuffersInsertUntilAttached(t *testing.T) {
	doc := New()
	root := doc.GetArray("root")
	txt := NewTextPrelim()
	doc.Transact(func(txn *Transaction) {
		txt.Insert(txn, 0, "hello", nil)
		root.PushType(txn, txt)
	})
	b, err := txt.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `"hello"` {
		t.Fatalf("text = %s, want \"hello\"", b)
	}
}

func TestMapGetReturnsLiveNestedHandles(t *testing.T) {
	doc := New()
	buildCell(doc, "cells", "coach note")

	cell, ok := doc.GetArray("cells").Get(0).(*YMap)
	if !ok {
		t.Fatalf("cells[0] is %T, want *YMap", doc.GetArray("cells").Get(0))
	}
	// The regression this fixes: these read back as (nil, false) before the
	// ContentType branch in Get.
	src, ok := cell.Get("source")
	if !ok {
		t.Fatal(`Get("source") not ok — nested types must be reachable`)
	}
	if _, isText := src.(*YText); !isText {
		t.Fatalf("source is %T, want *YText (a real nested type, not a blob)", src)
	}
	meta, ok := cell.Get("metadata")
	if !ok {
		t.Fatal(`Get("metadata") not ok`)
	}
	if _, isMap := meta.(*YMap); !isMap {
		t.Fatalf("metadata is %T, want *YMap", meta)
	}
	if ct, _ := cell.Get("cell_type"); ct != "markdown" {
		t.Fatalf("cell_type = %v, want markdown (scalars must still work)", ct)
	}
}

func TestNestedPrelimRoundTripsThroughAnUpdate(t *testing.T) {
	src := New()
	buildCell(src, "cells", "coach note")

	dst := New()
	if err := dst.ApplyUpdate(src.EncodeStateAsUpdate()); err != nil {
		t.Fatalf("ApplyUpdate: %v", err)
	}

	got, err := dst.GetArray("cells").ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	var cells []map[string]any
	if err := json.Unmarshal(got, &cells); err != nil {
		t.Fatalf("decoding %s: %v", got, err)
	}
	if len(cells) != 1 {
		t.Fatalf("got %d cells, want 1", len(cells))
	}
	if cells[0]["source"] != "coach note" {
		t.Fatalf("source = %v, want \"coach note\"", cells[0]["source"])
	}
	if cells[0]["cell_type"] != "markdown" {
		t.Fatalf("cell_type = %v, want markdown", cells[0]["cell_type"])
	}
}

func TestChildClocksLandAboveTheContainerClock(t *testing.T) {
	// The ordering requirement the buffering exists for: a child item created
	// BEFORE its container would carry a lower clock, which genuine Yjs never
	// produces and Y.applyUpdate cannot decode. Proven by round-tripping through
	// the wire format, which is where such an update would fail.
	src := New()
	buildCell(src, "cells", "x")
	update := src.EncodeStateAsUpdate()

	dst := New()
	if err := dst.ApplyUpdate(update); err != nil {
		t.Fatalf("update did not decode — child/container clock ordering is wrong: %v", err)
	}
	if got := dst.GetArray("cells").Len(); got != 1 {
		t.Fatalf("decoded %d cells, want 1", got)
	}
}

func TestPushTypeRejectsAnAttachedType(t *testing.T) {
	doc := New()
	a, b := doc.GetArray("a"), doc.GetArray("b")
	m := NewMapPrelim()
	doc.Transact(func(txn *Transaction) { a.PushType(txn, m) })

	defer func() {
		if recover() == nil {
			t.Fatal("PushType accepted an already-attached type; want panic")
		}
	}()
	doc.Transact(func(txn *Transaction) { b.PushType(txn, m) })
}

func TestPushTypeAppendsAfterExistingItems(t *testing.T) {
	// A notebook is many cells, so consecutive PushType calls must anchor each
	// new item after the previous physical tail — the non-empty-array path in
	// PushType, which the single-cell tests never reach.
	src := New()
	cells := src.GetArray("cells")
	src.Transact(func(txn *Transaction) {
		for _, text := range []string{"first", "second", "third"} {
			cell := NewMapPrelim()
			body := NewTextPrelim()
			body.Insert(txn, 0, text, nil)
			cell.Set(txn, "source", body)
			cells.PushType(txn, cell)
		}
	})

	dst := New()
	if err := dst.ApplyUpdate(src.EncodeStateAsUpdate()); err != nil {
		t.Fatalf("ApplyUpdate: %v", err)
	}
	got, err := dst.GetArray("cells").ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(got, &decoded); err != nil {
		t.Fatalf("decoding %s: %v", got, err)
	}
	if len(decoded) != 3 {
		t.Fatalf("got %d cells, want 3", len(decoded))
	}
	for i, want := range []string{"first", "second", "third"} {
		if decoded[i]["source"] != want {
			t.Fatalf("cells[%d].source = %v, want %q (push order must hold)", i, decoded[i]["source"], want)
		}
	}
}

func TestPrelimArrayStagesMutationsUntilAttached(t *testing.T) {
	// Insert, Delete and Move on a detached array must edit the staged content
	// rather than materialise, like Push — otherwise their items would carry
	// clocks below the container's. Verified end to end through a decode.
	doc := New()
	root := doc.GetArray("root")
	arr := NewArrayPrelim()
	doc.Transact(func(txn *Transaction) {
		arr.Push(txn, []any{"b", "d"})
		arr.Insert(txn, 0, []any{"a"})
		arr.Insert(txn, 2, []any{"c"}) // a b c d
		arr.Delete(txn, 3, 1)          // a b c
		arr.Move(txn, 0, 3)            // b c a
	})
	// Staged, so the array reads back its own content; nothing has
	// materialised into the document yet.
	if got := arr.Len(); got != 3 {
		t.Fatalf("detached array has len %d, want 3 (staged mutations must be readable)", got)
	}
	if got := arr.Get(0); got != "b" {
		t.Fatalf("detached Get(0) = %v, want b", got)
	}
	if got := root.Len(); got != 0 {
		t.Fatalf("root has %d items before attach, want 0 (staging must not materialise)", got)
	}

	doc.Transact(func(txn *Transaction) { root.PushType(txn, arr) })
	want := []any{"b", "c", "a"}
	assertSlice := func(label string, a *YArray) {
		t.Helper()
		got := a.ToSlice()
		if len(got) != len(want) {
			t.Fatalf("%s = %v, want %v", label, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s = %v, want %v", label, got, want)
			}
		}
	}
	assertSlice("attached array", arr)

	dst := New()
	if err := dst.ApplyUpdate(doc.EncodeStateAsUpdate()); err != nil {
		t.Fatalf("ApplyUpdate: %v", err)
	}
	inner, ok := dst.GetArray("root").Get(0).(*YArray)
	if !ok {
		t.Fatalf("root[0] is %T, want *YArray", dst.GetArray("root").Get(0))
	}
	assertSlice("decoded array", inner)
}

func TestPushTypeStagesWhenArrayDetached(t *testing.T) {
	// A nested type pushed into a DETACHED array must stage like every other
	// mutation, or the child materialises with a clock below the container's —
	// an update ygo silently decodes to an empty root and real Yjs rejects.
	doc := New()
	root := doc.GetArray("root")
	outer := NewArrayPrelim()
	inner := NewMapPrelim()
	doc.Transact(func(txn *Transaction) {
		inner.Set(txn, "k", "v")
		outer.PushType(txn, inner)
		root.PushType(txn, outer)
	})

	dst := New()
	if err := dst.ApplyUpdate(doc.EncodeStateAsUpdate()); err != nil {
		t.Fatalf("ApplyUpdate: %v", err)
	}
	got, err := dst.GetArray("root").ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `[[{"k":"v"}]]` {
		t.Fatalf("decoded root = %s, want [[{\"k\":\"v\"}]]", got)
	}
}

func TestSetRejectsAnAttachedType(t *testing.T) {
	// An attached type stored again would fall through to ContentAny and only
	// blow up at encode time — inside Doc.Transact when an OnUpdate hook is
	// registered. Reject it loudly at Set, like PushType already does.
	doc := New()
	m := doc.GetMap("m")
	child := NewTextPrelim()
	doc.Transact(func(txn *Transaction) { m.Set(txn, "a", child) })

	defer func() {
		if recover() == nil {
			t.Fatal("Set accepted an already-attached type; want panic")
		}
	}()
	doc.Transact(func(txn *Transaction) { m.Set(txn, "b", child) })
}

func TestPushRejectsASharedType(t *testing.T) {
	// Push(txn, []any{prelim}) is the literal translation of Yjs's
	// cells.push([cell]) — it must fail loudly and point at PushType, not
	// store a blob that panics the encoder later.
	doc := New()
	root := doc.GetArray("root")
	defer func() {
		if recover() == nil {
			t.Fatal("Push accepted a shared type as a plain value; want panic")
		}
	}()
	doc.Transact(func(txn *Transaction) { root.Push(txn, []any{NewMapPrelim()}) })
}

func TestInsertRejectsASharedType(t *testing.T) {
	doc := New()
	root := doc.GetArray("root")
	defer func() {
		if recover() == nil {
			t.Fatal("Insert accepted a shared type as a plain value; want panic")
		}
	}()
	doc.Transact(func(txn *Transaction) { root.Insert(txn, 0, []any{NewTextPrelim()}) })
}

func TestPrelimMapDeleteStagesUntilAttached(t *testing.T) {
	// Delete on a detached map must drop the staged entry, or the staged Set
	// replays at attach and resurrects the deleted key. Yjs yields {} here.
	doc := New()
	root := doc.GetArray("root")
	m := NewMapPrelim()
	doc.Transact(func(txn *Transaction) {
		m.Set(txn, "a", "1")
		m.Delete(txn, "a")
	})
	doc.Transact(func(txn *Transaction) { root.PushType(txn, m) })
	if got := len(m.Keys()); got != 0 {
		t.Fatalf("attached map has %d keys, want 0 (buffered Delete must replay after Set)", got)
	}

	dst := New()
	if err := dst.ApplyUpdate(doc.EncodeStateAsUpdate()); err != nil {
		t.Fatalf("ApplyUpdate: %v", err)
	}
	got, err := dst.GetArray("root").ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `[{}]` {
		t.Fatalf("decoded root = %s, want [{}]", got)
	}
}

func TestPrelimArrayNestsInsideAMap(t *testing.T) {
	doc := New()
	root := doc.GetArray("root")
	outer := NewMapPrelim()
	doc.Transact(func(txn *Transaction) {
		inner := NewArrayPrelim()
		inner.Push(txn, []any{"one", "two"})
		outer.Set(txn, "outputs", inner)
		root.PushType(txn, outer)
	})
	v, ok := outer.Get("outputs")
	if !ok {
		t.Fatal(`Get("outputs") not ok`)
	}
	arr, isArr := v.(*YArray)
	if !isArr {
		t.Fatalf("outputs is %T, want *YArray", v)
	}
	if arr.Len() != 2 {
		t.Fatalf("outputs len = %d, want 2", arr.Len())
	}
}

// FuzzPrelimNestedRoundTrip builds arbitrary nested prelim shapes, attaches
// them, and requires the encoded update to decode into an equivalent document.
// The property under test is wire-ordering: a child materialised before its
// container carries a lower clock, which genuine Yjs never emits and
// Y.applyUpdate cannot decode — so a failure here surfaces as a decode error.
func FuzzPrelimNestedRoundTrip(f *testing.F) {
	f.Add("hello", "markdown", 2)
	f.Add("", "code", 0)
	f.Add("multi\nline\ttext", "raw", 5)

	f.Fuzz(func(t *testing.T, text, kind string, n int) {
		if n < 0 || n > 32 {
			t.Skip()
		}
		// Skip non-UTF-8 inputs: ygo rejects them at the mutator boundary by design
		// (#209), so feeding them here would assert the guard, not the round trip.
		if !utf8.ValidString(text) || !utf8.ValidString(kind) {
			t.Skip()
		}
		src := New()
		cells := src.GetArray("cells")
		src.Transact(func(txn *Transaction) {
			cell := NewMapPrelim()
			body := NewTextPrelim()
			body.Insert(txn, 0, text, nil)
			cell.Set(txn, "cell_type", kind)
			cell.Set(txn, "source", body)

			outputs := NewArrayPrelim()
			for i := 0; i < n; i++ {
				outputs.Push(txn, []any{"o"})
			}
			cell.Set(txn, "outputs", outputs)
			cells.PushType(txn, cell)
		})

		dst := New()
		if err := dst.ApplyUpdate(src.EncodeStateAsUpdate()); err != nil {
			t.Fatalf("update failed to decode (child/container clock ordering): %v", err)
		}
		if got := dst.GetArray("cells").Len(); got != 1 {
			t.Fatalf("decoded %d cells, want 1", got)
		}
	})
}

// TestUnit_NewXmlFragmentPrelim_NestedInMap: a detached fragment stages its children (readable
// before attach), attaches under a map key, reads back as a live *YXmlFragment, and arrives whole
// in another document through an update.
func TestUnit_NewXmlFragmentPrelim_NestedInMap(t *testing.T) {
	doc := New()
	slides := doc.GetMap("slides")
	doc.Transact(func(txn *Transaction) {
		el := NewMapPrelim()
		body := NewXmlFragmentPrelim()
		p := NewYXmlElement("paragraph")
		p.SetAttributeValue(txn, "blockId", "b1")
		text := NewYXmlText()
		text.Insert(txn, 0, "hello", nil)
		p.InsertText(txn, 0, text)
		body.InsertElement(txn, 0, p)
		if n := len(body.Children()); n != 1 {
			t.Fatalf("detached children = %d, want 1", n)
		}
		el.Set(txn, "body", body)
		slides.Set(txn, "s1", el)
	})
	const want = `<paragraph blockId="b1">hello</paragraph>`
	read := func(d *Doc) string {
		t.Helper()
		el, ok := d.GetMap("slides").Get("s1")
		if !ok {
			t.Fatal("s1 missing")
		}
		body, ok := el.(*YMap).Get("body")
		if !ok {
			t.Fatal("body missing")
		}
		f, ok := body.(*YXmlFragment)
		if !ok {
			t.Fatalf("body is %T, want *YXmlFragment", body)
		}
		return f.ToXML()
	}
	if got := read(doc); got != want {
		t.Fatalf("live = %q, want %q", got, want)
	}
	dst := New()
	if err := dst.ApplyUpdate(doc.EncodeStateAsUpdate()); err != nil {
		t.Fatal(err)
	}
	if got := read(dst); got != want {
		t.Fatalf("replayed = %q, want %q", got, want)
	}
}

// A fragment pushed or inserted into an array reads back as a live fragment
// through V1 and V2.
func TestUnit_NewXmlFragmentPrelim_NestedInArray(t *testing.T) {
	doc := New()
	arr := doc.GetArray("bodies")
	doc.Transact(func(txn *Transaction) {
		for i, tag := range []string{"a", "b"} {
			f := NewXmlFragmentPrelim()
			f.InsertElement(txn, 0, NewYXmlElement(tag))
			if i == 0 {
				arr.PushType(txn, f)
			} else {
				arr.InsertType(txn, 0, f)
			}
		}
	})
	read := func(d *Doc) []string {
		t.Helper()
		a := d.GetArray("bodies")
		out := make([]string, 0, a.Len())
		for i := 0; i < a.Len(); i++ {
			v := a.Get(i)
			f, ok := v.(*YXmlFragment)
			if !ok {
				t.Fatalf("index %d is %T, want *YXmlFragment", i, v)
			}
			out = append(out, f.ToXML())
		}
		return out
	}
	want := []string{"<b></b>", "<a></a>"}
	if got := read(doc); !slices.Equal(got, want) {
		t.Fatalf("live = %q, want %q", got, want)
	}
	v1 := New()
	if err := v1.ApplyUpdate(doc.EncodeStateAsUpdate()); err != nil {
		t.Fatal(err)
	}
	if got := read(v1); !slices.Equal(got, want) {
		t.Fatalf("V1 replay = %q, want %q", got, want)
	}
	v2 := New()
	if err := ApplyUpdateV2(v2, EncodeStateAsUpdateV2(doc, nil), nil); err != nil {
		t.Fatal(err)
	}
	if got := read(v2); !slices.Equal(got, want) {
		t.Fatalf("V2 replay = %q, want %q", got, want)
	}
}

// A fragment attaches once, whichever family of container claims it first.
func TestUnit_NewXmlFragmentPrelim_AttachesOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		want  string
		first func(txn *Transaction, f *YXmlFragment)
		again func(txn *Transaction, f *YXmlFragment)
	}{
		{"two detached maps", "Set",
			func(txn *Transaction, f *YXmlFragment) { NewMapPrelim().Set(txn, "k", f) },
			func(txn *Transaction, f *YXmlFragment) { NewMapPrelim().Set(txn, "k", f) }},
		{"detached map then detached array", "PushType",
			func(txn *Transaction, f *YXmlFragment) { NewMapPrelim().Set(txn, "k", f) },
			func(txn *Transaction, f *YXmlFragment) { NewArrayPrelim().PushType(txn, f) }},
		{"detached element then detached map", "staged on another container",
			func(txn *Transaction, f *YXmlFragment) { NewYXmlElement("p").Insert(txn, 0, f) },
			func(txn *Transaction, f *YXmlFragment) { NewMapPrelim().Set(txn, "k", f) }},
		{"detached map then attached fragment", "staged on another parent",
			func(txn *Transaction, f *YXmlFragment) { NewMapPrelim().Set(txn, "k", f) },
			func(txn *Transaction, f *YXmlFragment) { txn.GetXmlFragment("x").Insert(txn, 0, f) }},
		{"attached map then attached array", "requires a detached type",
			func(txn *Transaction, f *YXmlFragment) { txn.GetMap("m").Set(txn, "k", f) },
			func(txn *Transaction, f *YXmlFragment) { txn.GetArray("a").PushType(txn, f) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := newTestDoc(1)
			f := NewXmlFragmentPrelim()
			doc.Transact(func(txn *Transaction) {
				tc.first(txn, f)
				mustPanicContaining(t, tc.want, func() { tc.again(txn, f) })
			})
		})
	}
}
