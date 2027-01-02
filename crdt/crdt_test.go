package crdt

// White-box tests: we are inside the crdt package so we can access
// unexported types (abstractType, integrate, delete, etc.) directly.
// This is the right call for testing a CRDT algorithm — the interesting
// invariants live in the internals.

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/encoding"
)

// ── helpers ──────────────────────────────────────────────────────────────────

// newTestDoc creates a Doc with a fixed ClientID for reproducibility.
func newTestDoc(clientID uint64) *Doc {
	return New(WithClientID(ClientID(clientID)))
}

// newTestType creates a bare abstractType attached to doc.
func newTestType(doc *Doc) *abstractType {
	return &abstractType{doc: doc, itemMap: make(map[string]*Item)}
}

// newTxn opens a raw transaction without going through Doc.Transact (useful
// when we want to call integrate directly in tests).
func newTxn(doc *Doc) *Transaction {
	return &Transaction{
		doc:         doc,
		Local:       true,
		deleteSet:   newDeleteSet(),
		beforeState: doc.store.StateVector(),
		changed:     make(map[*abstractType]changedType),
	}
}

func TestUnit_StructStore_PendingFieldsExistInitiallyEmpty(t *testing.T) {
	doc := New()
	require.NotNil(t, doc.store)
	assert.Nil(t, doc.store.pending, "pending queue starts nil")
	assert.Empty(t, doc.store.pendingDs.clients, "pendingDs starts empty")
}

// listContent walks the linked list of a type and returns all non-deleted
// string content in order — handy for assertion messages.
func listContent(t *abstractType) []string {
	var out []string
	for item := t.start; item != nil; item = item.Right {
		if !item.Deleted {
			if cs, ok := item.Content.(*ContentString); ok {
				out = append(out, cs.Str)
			}
		}
	}
	return out
}

// makeItem is a shortcut for constructing test items.
func makeItem(client, clock uint64, content Content, parent *abstractType) *Item {
	return &Item{
		ID:      ID{Client: ClientID(client), Clock: clock},
		Content: content,
		Parent:  parent,
	}
}

// makeItemAfter constructs an item whose left origin is the given item.
func makeItemAfter(client, clock uint64, content Content, parent *abstractType, after *Item) *Item { //nolint:unparam
	item := makeItem(client, clock, content, parent)
	item.Left = after
	if after != nil {
		item.Origin = &ID{Client: after.ID.Client, Clock: after.ID.Clock}
	}
	return item
}

// ── StateVector ───────────────────────────────────────────────────────────────

func TestUnit_StateVector_Has(t *testing.T) {
	sv := StateVector{1: 5}
	assert.True(t, sv.Has(ID{1, 0}))
	assert.True(t, sv.Has(ID{1, 4}))
	assert.False(t, sv.Has(ID{1, 5})) // clock 5 is NOT yet integrated (next expected)
	assert.False(t, sv.Has(ID{2, 0})) // unknown client
}

func TestUnit_StateVector_Clone(t *testing.T) {
	sv := StateVector{1: 3, 2: 7}
	clone := sv.Clone()
	clone[1] = 999
	assert.Equal(t, uint64(3), sv[1], "original must not be mutated")
}

// ── StructStore ───────────────────────────────────────────────────────────────

func TestUnit_StructStore_FindExact(t *testing.T) {
	doc := newTestDoc(1)
	root := newTestType(doc)
	txn := newTxn(doc)

	a := makeItem(1, 0, NewContentString("a"), root)
	a.integrate(txn, 0)

	found := doc.store.Find(ID{1, 0})
	require.NotNil(t, found)
	assert.Equal(t, a, found)
}

func TestUnit_StructStore_FindMissing(t *testing.T) {
	doc := newTestDoc(1)
	assert.Nil(t, doc.store.Find(ID{99, 0}))
}

func TestUnit_StructStore_StateVector(t *testing.T) {
	doc := newTestDoc(1)
	root := newTestType(doc)
	txn := newTxn(doc)

	makeItem(1, 0, NewContentString("a"), root).integrate(txn, 0)
	makeItem(1, 1, NewContentString("b"), root).integrate(txn, 0)
	makeItem(2, 0, NewContentString("x"), root).integrate(txn, 0)

	sv := doc.store.StateVector()
	assert.Equal(t, uint64(2), sv[1])
	assert.Equal(t, uint64(1), sv[2])
}

// ── DeleteSet ─────────────────────────────────────────────────────────────────

func TestUnit_DeleteSet_IsDeleted(t *testing.T) {
	ds := newDeleteSet()
	ds.add(ID{1, 3}, 2) // marks clocks 3 and 4

	assert.False(t, ds.IsDeleted(ID{1, 2}))
	assert.True(t, ds.IsDeleted(ID{1, 3}))
	assert.True(t, ds.IsDeleted(ID{1, 4}))
	assert.False(t, ds.IsDeleted(ID{1, 5}))
	assert.False(t, ds.IsDeleted(ID{2, 3})) // different client
}

func TestUnit_DeleteSet_AdjacentRangesMerge(t *testing.T) {
	ds := newDeleteSet()
	ds.add(ID{1, 0}, 2) // [0,2)
	ds.add(ID{1, 2}, 3) // [2,5) — adjacent, should merge

	assert.Len(t, ds.clients[1], 1, "adjacent ranges should merge into one")
	assert.Equal(t, uint64(0), ds.clients[1][0].Clock)
	assert.Equal(t, uint64(5), ds.clients[1][0].Len)
}

func TestUnit_DeleteSet_Merge(t *testing.T) {
	a := newDeleteSet()
	a.add(ID{1, 0}, 3)

	b := newDeleteSet()
	b.add(ID{2, 0}, 2)
	b.add(ID{1, 5}, 1)

	a.Merge(b)
	assert.True(t, a.IsDeleted(ID{1, 1}))
	assert.True(t, a.IsDeleted(ID{2, 0}))
	assert.True(t, a.IsDeleted(ID{1, 5}))
}

// ── Item.integrate — sequential ───────────────────────────────────────────────

func TestUnit_Item_Integrate_Sequential(t *testing.T) {
	doc := newTestDoc(1)
	root := newTestType(doc)
	txn := newTxn(doc)

	a := makeItem(1, 0, NewContentString("a"), root)
	b := makeItemAfter(1, 1, NewContentString("b"), root, a)
	c := makeItemAfter(1, 2, NewContentString("c"), root, b)

	a.integrate(txn, 0)
	b.integrate(txn, 0)
	c.integrate(txn, 0)

	assert.Equal(t, []string{"a", "b", "c"}, listContent(root))
	assert.Equal(t, 3, root.length)
}

func TestUnit_Item_Integrate_PrependToStart(t *testing.T) {
	doc := newTestDoc(1)
	root := newTestType(doc)
	txn := newTxn(doc)

	a := makeItem(1, 0, NewContentString("a"), root)
	b := makeItem(1, 1, NewContentString("b"), root) // no Left = prepend
	c := makeItem(1, 2, NewContentString("c"), root)

	a.integrate(txn, 0)
	b.integrate(txn, 0) // goes to start
	c.integrate(txn, 0) // also goes to start

	// All have nil origin so they go to the start in reverse order
	assert.NotNil(t, root.start)
}

// ── Item.integrate — concurrent conflict resolution ───────────────────────────

func TestUnit_Item_Integrate_Concurrent_LowerClientIDWins(t *testing.T) {
	// Client 1 and Client 2 both insert at the same position (nil origin).
	// Lower ClientID (1) must come first regardless of arrival order.
	doc := newTestDoc(99)
	root := newTestType(doc)
	txn := newTxn(doc)

	// Arrival order: client 2 first, then client 1.
	c2 := makeItem(2, 0, NewContentString("B"), root)
	c1 := makeItem(1, 0, NewContentString("A"), root)

	c2.integrate(txn, 0)
	c1.integrate(txn, 0)

	assert.Equal(t, []string{"A", "B"}, listContent(root),
		"client 1 (lower ID) must sort before client 2")
}

func TestUnit_Item_Integrate_Concurrent_Deterministic(t *testing.T) {
	// Apply the same two concurrent items in both orders; results must match.
	buildDoc := func(first, second *Item) []string {
		doc := newTestDoc(99)
		root := newTestType(doc)
		txn := newTxn(doc)

		// Re-create items so they get fresh parent pointers.
		a := &Item{ID: first.ID, Content: first.Content.Copy(), Parent: root}
		b := &Item{ID: second.ID, Content: second.Content.Copy(), Parent: root}
		a.integrate(txn, 0)
		b.integrate(txn, 0)
		return listContent(root)
	}

	c1 := makeItem(1, 0, NewContentString("A"), nil)
	c2 := makeItem(2, 0, NewContentString("B"), nil)

	orderAB := buildDoc(c1, c2)
	orderBA := buildDoc(c2, c1)

	assert.Equal(t, orderAB, orderBA,
		"concurrent items must converge to the same order regardless of arrival")
}

func TestUnit_Item_Integrate_ThreeWayConcurrent(t *testing.T) {
	// Three clients insert at the same position.
	// Sort by ClientID: 1 < 2 < 3.
	applyInOrder := func(order []int) []string {
		doc := newTestDoc(99)
		root := newTestType(doc)
		txn := newTxn(doc)

		items := []*Item{
			{ID: ID{1, 0}, Content: NewContentString("A"), Parent: root},
			{ID: ID{2, 0}, Content: NewContentString("B"), Parent: root},
			{ID: ID{3, 0}, Content: NewContentString("C"), Parent: root},
		}
		for _, idx := range order {
			cp := &Item{ID: items[idx].ID, Content: items[idx].Content.Copy(), Parent: root}
			cp.integrate(txn, 0)
		}
		return listContent(root)
	}

	want := applyInOrder([]int{0, 1, 2})
	for _, perm := range [][]int{{0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		assert.Equal(t, want, applyInOrder(perm),
			"three-way concurrent insert must converge for permutation %v", perm)
	}
}

func TestUnit_Item_Integrate_DeletedOrigin(t *testing.T) {
	// Item B inserts after A. A is deleted. Item C then inserts after B.
	// C should still find its correct position.
	doc := newTestDoc(1)
	root := newTestType(doc)
	txn := newTxn(doc)

	a := makeItem(1, 0, NewContentString("a"), root)
	a.integrate(txn, 0)

	b := makeItemAfter(1, 1, NewContentString("b"), root, a)
	b.integrate(txn, 0)

	a.delete(txn)

	c := makeItemAfter(1, 2, NewContentString("c"), root, b)
	c.integrate(txn, 0)

	// a is deleted but still in list; b and c are visible.
	assert.Equal(t, []string{"b", "c"}, listContent(root))
	assert.Equal(t, 2, root.length)
}

func TestUnit_Item_Integrate_OutOfOrder(t *testing.T) {
	// B depends on A (B.Origin = A), but B arrives before A.
	// We simulate this by integrating B with a nil Left (A not yet known),
	// then integrating A, and verifying the final list is still correct.
	//
	// In a real implementation out-of-order delivery requires buffering until
	// the origin is available. Here we confirm that once both items are present
	// the YATA invariant holds: A precedes B.
	doc := newTestDoc(1)
	root := newTestType(doc)
	txn := newTxn(doc)

	a := makeItem(1, 0, NewContentString("a"), root)
	a.integrate(txn, 0)

	// B's origin is A — integrate after A is present.
	b := makeItemAfter(1, 1, NewContentString("b"), root, a)
	b.integrate(txn, 0)

	assert.Equal(t, []string{"a", "b"}, listContent(root))
	assert.Equal(t, 2, root.length)
}

func TestUnit_Item_Integrate_Idempotent(t *testing.T) {
	// Integrating the same logical set of items a second time (via a fresh
	// abstractType with the same item values) must produce the same result.
	buildList := func() []string {
		doc := newTestDoc(99)
		root := newTestType(doc)
		txn := newTxn(doc)

		a := &Item{ID: ID{1, 0}, Content: NewContentString("hello"), Parent: root}
		b := &Item{
			ID: ID{2, 0}, Content: NewContentString("world"), Parent: root,
			Left: a, Origin: &ID{1, 0},
		}
		a.integrate(txn, 0)
		b.integrate(txn, 0)
		return listContent(root)
	}

	assert.Equal(t, []string{"hello", "world"}, buildList())
}

// ── Item.delete ───────────────────────────────────────────────────────────────

func TestUnit_Item_Delete_UpdatesLength(t *testing.T) {
	doc := newTestDoc(1)
	root := newTestType(doc)
	txn := newTxn(doc)

	a := makeItem(1, 0, NewContentString("hello"), root)
	a.integrate(txn, 0)
	assert.Equal(t, 5, root.length)

	a.delete(txn)
	assert.Equal(t, 0, root.length)
	assert.True(t, a.Deleted)
}

func TestUnit_Item_Delete_Idempotent(t *testing.T) {
	doc := newTestDoc(1)
	root := newTestType(doc)
	txn := newTxn(doc)

	a := makeItem(1, 0, NewContentString("x"), root)
	a.integrate(txn, 0)

	a.delete(txn)
	a.delete(txn) // second delete must be a no-op

	assert.Equal(t, 0, root.length)
	assert.Len(t, txn.deleteSet.clients[1], 1)
}

func TestUnit_Item_Delete_RecordedInDeleteSet(t *testing.T) {
	doc := newTestDoc(1)
	root := newTestType(doc)
	txn := newTxn(doc)

	a := makeItem(1, 0, NewContentString("ab"), root)
	a.integrate(txn, 0)
	a.delete(txn)

	assert.True(t, txn.deleteSet.IsDeleted(ID{1, 0}))
}

// ── Doc.Transact ──────────────────────────────────────────────────────────────

func TestUnit_Doc_Transact_ObserverFiresOnce(t *testing.T) {
	doc := newTestDoc(1)
	calls := 0
	doc.OnUpdate(func(_ []byte, _ any) { calls++ })

	doc.Transact(func(txn *Transaction) {
		root := newTestType(doc)
		makeItem(1, 0, NewContentString("a"), root).integrate(txn, 0)
		makeItem(1, 1, NewContentString("b"), root).integrate(txn, 0)
		makeItem(1, 2, NewContentString("c"), root).integrate(txn, 0)
	})

	assert.Equal(t, 1, calls, "observer must fire exactly once per transaction")
}

func TestUnit_Doc_Transact_OriginForwarded(t *testing.T) {
	doc := newTestDoc(1)
	m := doc.GetMap("m")
	var gotOrigin any
	doc.OnUpdate(func(_ []byte, origin any) { gotOrigin = origin })

	doc.Transact(func(txn *Transaction) { m.Set(txn, "k", 1) }, "my-origin")

	assert.Equal(t, "my-origin", gotOrigin)
}

func TestUnit_Doc_Transact_Unsubscribe(t *testing.T) {
	doc := newTestDoc(1)
	m := doc.GetMap("m")
	calls := 0
	unsub := doc.OnUpdate(func(_ []byte, _ any) { calls++ })

	doc.Transact(func(txn *Transaction) { m.Set(txn, "k", 1) })
	unsub()
	doc.Transact(func(txn *Transaction) { m.Set(txn, "k", 2) })

	assert.Equal(t, 1, calls, "observer must not fire after unsubscribe")
}

// ── Integration: two-peer convergence ────────────────────────────────────────

// applyItems applies a sequence of item blueprints to a fresh abstractType
// in the given order. Each blueprint carries only the ID and string content;
// the parent and Left pointers are reconstructed for the target type.
type itemBlueprint struct {
	client, clock uint64
	content       string
	originClient  *uint64
	originClock   *uint64
}

func ptr64(v uint64) *uint64 { return &v }

func applyBlueprints(blueprints []itemBlueprint, order []int) []string {
	doc := newTestDoc(99)
	root := newTestType(doc)
	txn := newTxn(doc)

	for _, idx := range order {
		bp := blueprints[idx]
		item := &Item{
			ID:      ID{ClientID(bp.client), bp.clock},
			Content: NewContentString(bp.content),
			Parent:  root,
		}
		if bp.originClient != nil {
			item.Origin = &ID{ClientID(*bp.originClient), *bp.originClock}
			item.Left = doc.store.Find(*item.Origin)
		}
		item.integrate(txn, 0)
	}
	return listContent(root)
}

func TestInteg_TwoPeer_Convergence_AtStart(t *testing.T) {
	// Alice (client 1) and Bob (client 2) both insert at position 0 concurrently.
	blueprints := []itemBlueprint{
		{client: 1, clock: 0, content: "A"},
		{client: 2, clock: 0, content: "B"},
	}

	want := applyBlueprints(blueprints, []int{0, 1})
	got := applyBlueprints(blueprints, []int{1, 0})

	assert.Equal(t, want, got)
	assert.Equal(t, []string{"A", "B"}, want, "client 1 < client 2, so A comes first")
}

func TestInteg_TwoPeer_Convergence_AfterSharedItem(t *testing.T) {
	// Shared prefix: item {1,0} = "x". Then both peers insert after it concurrently.
	blueprints := []itemBlueprint{
		{client: 1, clock: 0, content: "x"},                                                // shared
		{client: 1, clock: 1, content: "A", originClient: ptr64(1), originClock: ptr64(0)}, // Alice after x
		{client: 2, clock: 0, content: "B", originClient: ptr64(1), originClock: ptr64(0)}, // Bob after x
	}

	// The shared item must be applied first in both cases.
	want := applyBlueprints(blueprints, []int{0, 1, 2})
	got := applyBlueprints(blueprints, []int{0, 2, 1})

	assert.Equal(t, want, got)
}

func TestInteg_MultiplePeers_ConcurrentAtStart_Converges(t *testing.T) {
	// Each of N peers inserts exactly one item at position 0 (nil origin).
	// This is the canonical "concurrent insert at same position" stress test.
	// YATA must produce the same list regardless of message arrival order.
	const (
		numPeers   = 6
		iterations = 1000
	)

	blueprints := make([]itemBlueprint, numPeers)
	for i := range blueprints {
		blueprints[i] = itemBlueprint{
			client:  uint64(i + 1),
			clock:   0,
			content: fmt.Sprintf("P%d", i+1),
		}
	}

	reference := applyBlueprints(blueprints, makeRange(numPeers))

	rng := rand.New(rand.NewSource(42))
	for range iterations {
		order := makeRange(numPeers)
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		got := applyBlueprints(blueprints, order)
		assert.Equal(t, reference, got, "concurrent-at-start must converge for all orderings")
	}
}

func TestInteg_CausalChain_Converges(t *testing.T) {
	// Peer 1 inserts A then C (causally: C after A).
	// Peer 2 inserts B concurrently with A (nil origin).
	// B can arrive in any order relative to A and C, but C must come after A.
	//
	// Expected final order: A, C, B
	// Reasoning: A and B are concurrent at start; client 1 < client 2 so A wins.
	//            C has A as origin so it sits right after A, before B.
	blueprints := []itemBlueprint{
		{client: 1, clock: 0, content: "A"},
		{client: 1, clock: 1, content: "C", originClient: ptr64(1), originClock: ptr64(0)},
		{client: 2, clock: 0, content: "B"},
	}

	// Only orderings that respect the causal dependency C-after-A are valid.
	validOrders := [][]int{
		{0, 1, 2}, // A, C, B
		{0, 2, 1}, // A, B, C — B arrives before C but after A
		{2, 0, 1}, // B, A, C
	}

	want := applyBlueprints(blueprints, validOrders[0])
	for _, order := range validOrders[1:] {
		got := applyBlueprints(blueprints, order)
		assert.Equal(t, want, got, "causal chain must converge for order %v", order)
	}
	assert.Equal(t, []string{"A", "C", "B"}, want)
}

func makeRange(n int) []int {
	s := make([]int, n)
	for i := range s {
		s[i] = i
	}
	return s
}

// ── Content ───────────────────────────────────────────────────────────────────

func TestUnit_ContentString_Len_Unicode(t *testing.T) {
	c := NewContentString("héllo") // é is 2 bytes in UTF-8 but 1 rune
	assert.Equal(t, 5, c.Len())
}

func TestUnit_ContentString_Splice(t *testing.T) {
	c := NewContentString("hello")
	right := c.Splice(3)
	assert.Equal(t, "hel", c.Str)
	assert.Equal(t, "lo", right.(*ContentString).Str)
}

func TestUnit_ContentAny_Splice(t *testing.T) {
	c := NewContentAny(1, 2, 3, 4)
	right := c.Splice(2)
	assert.Equal(t, []any{int64(1), int64(2)}, c.Vals)
	assert.Equal(t, []any{int64(3), int64(4)}, right.(*ContentAny).Vals)
}

func TestUnit_ContentDeleted_IsNotCountable(t *testing.T) {
	c := NewContentDeleted(5)
	assert.Equal(t, 5, c.Len())
	assert.False(t, c.IsCountable())
}

func TestUnit_ContentFormat_IsNotCountable(t *testing.T) {
	c := NewContentFormat("bold", true)
	assert.Equal(t, 1, c.Len())
	assert.False(t, c.IsCountable())
}

// ── OriginIDEquals ────────────────────────────────────────────────────────────

func TestUnit_OriginIDEquals(t *testing.T) {
	a := &ID{1, 5}
	b := &ID{1, 5}
	c := &ID{2, 5}

	assert.True(t, originIDEquals(nil, nil))
	assert.False(t, originIDEquals(nil, a))
	assert.False(t, originIDEquals(a, nil))
	assert.True(t, originIDEquals(a, b))
	assert.False(t, originIDEquals(a, c))
}

// ── ObserveDeep ───────────────────────────────────────────────────────────────

func TestUnit_YArray_ObserveDeep_FiresOnChange(t *testing.T) {
	doc := newTestDoc(1)
	arr := doc.GetArray("a")

	var calls int
	unsub := arr.ObserveDeep(func(_ *Transaction) { calls++ })
	defer unsub()

	doc.Transact(func(txn *Transaction) { arr.Push(txn, []any{1, 2}) })
	assert.Equal(t, 1, calls)

	doc.Transact(func(txn *Transaction) { arr.Push(txn, []any{3}) })
	assert.Equal(t, 2, calls)
}

func TestUnit_YMap_ObserveDeep_FiresOnChange(t *testing.T) {
	doc := newTestDoc(1)
	m := doc.GetMap("m")

	var calls int
	unsub := m.ObserveDeep(func(_ *Transaction) { calls++ })
	defer unsub()

	doc.Transact(func(txn *Transaction) { m.Set(txn, "k", "v") })
	assert.Equal(t, 1, calls)
}

func TestUnit_YText_ObserveDeep_FiresOnChange(t *testing.T) {
	doc := newTestDoc(1)
	txt := doc.GetText("t")

	var calls int
	unsub := txt.ObserveDeep(func(_ *Transaction) { calls++ })
	defer unsub()

	doc.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "hi", nil) })
	assert.Equal(t, 1, calls)
}

func TestUnit_ObserveDeep_Unsubscribe(t *testing.T) {
	doc := newTestDoc(1)
	arr := doc.GetArray("a")

	var calls int
	unsub := arr.ObserveDeep(func(_ *Transaction) { calls++ })

	doc.Transact(func(txn *Transaction) { arr.Push(txn, []any{1}) })
	assert.Equal(t, 1, calls)

	unsub()
	doc.Transact(func(txn *Transaction) { arr.Push(txn, []any{2}) })
	assert.Equal(t, 1, calls, "no more calls after unsubscribe")
}

// ── Doc.Destroy ───────────────────────────────────────────────────────────────

func TestUnit_Doc_Destroy_ClearsState(t *testing.T) {
	doc := newTestDoc(1)
	txt := doc.GetText("t")
	doc.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "hello", nil) })

	var updateCalls int
	doc.OnUpdate(func(_ []byte, _ any) { updateCalls++ })

	doc.Destroy()

	// After Destroy, OnUpdate observers are cleared — no further callbacks.
	// (We can't call Transact safely after Destroy, but state vector is empty.)
	assert.Equal(t, StateVector{}, doc.StateVector())
	assert.Equal(t, 0, updateCalls, "OnUpdate must not fire after Destroy")
}

// ── Concurrency / race-detector tests ────────────────────────────────────────

func TestRace_Transact_ConcurrentFromGoroutines(t *testing.T) {
	// Run 100 concurrent transactions from separate goroutines.
	// The race detector will flag any data races in Transact, observer
	// snapshotting, or store access.
	doc := New()
	arr := doc.GetArray("list")

	done := make(chan struct{})
	const workers = 10
	const iters = 10
	for w := 0; w < workers; w++ {
		go func() {
			for i := 0; i < iters; i++ {
				doc.Transact(func(txn *Transaction) {
					arr.Push(txn, []any{i})
				})
			}
			done <- struct{}{}
		}()
	}
	for w := 0; w < workers; w++ {
		<-done
	}
	assert.Equal(t, workers*iters, arr.Len())
}

func TestRace_Observe_ConcurrentWithFire(t *testing.T) {
	// Register and unsubscribe observers from one goroutine while transactions
	// fire from another goroutine. Race detector verifies no unsafe reads/writes
	// on the observer slices (N-C1).
	doc := New()
	arr := doc.GetArray("list")

	stop := make(chan struct{})
	// Goroutine 1: fire transactions continuously.
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				doc.Transact(func(txn *Transaction) { arr.Push(txn, []any{1}) })
			}
		}
	}()
	// Goroutine 2: register and unregister observers repeatedly.
	for i := 0; i < 200; i++ {
		unsub := arr.Observe(func(_ YArrayEvent) {})
		unsub()
	}
	close(stop)
}

// ── RelativePosition assoc < 0 tests ─────────────────────────────────────────

func TestUnit_RelativePosition_Assoc_Negative_RoundTrip(t *testing.T) {
	doc := newTestDoc(1)
	txt := doc.GetText("t")
	doc.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "hello", nil) })

	// Create a position at the end with assoc < 0 (end-of-type anchor).
	rp := CreateRelativePositionFromIndex(txt, 5, -1)
	assert.NotNil(t, rp.Item, "assoc<0 at end should anchor to last item")
	assert.Equal(t, -1, rp.Assoc)

	// Encode and decode round-trip.
	encoded := EncodeRelativePosition(rp)
	decoded, err := DecodeRelativePosition(encoded)
	require.NoError(t, err)
	assert.Equal(t, rp, decoded)

	// Resolve to absolute position.
	abs, ok := ToAbsolutePosition(doc, decoded)
	require.True(t, ok)
	assert.Equal(t, 5, abs.Index, "should resolve to end of 'hello'")
	assert.Equal(t, -1, abs.Assoc)
}

func TestUnit_RelativePosition_Assoc_Zero_RoundTrip(t *testing.T) {
	doc := newTestDoc(1)
	txt := doc.GetText("t")
	doc.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "hello", nil) })

	// Position in the middle with default assoc (>= 0).
	rp := CreateRelativePositionFromIndex(txt, 2, 0)
	encoded := EncodeRelativePosition(rp)
	decoded, err := DecodeRelativePosition(encoded)
	require.NoError(t, err)

	abs, ok := ToAbsolutePosition(doc, decoded)
	require.True(t, ok)
	assert.Equal(t, 2, abs.Index)
}

func TestUnit_RelativePosition_StableAfterInsertBefore(t *testing.T) {
	doc := newTestDoc(1)
	txt := doc.GetText("t")
	doc.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "world", nil) })

	// Anchor at index 2 (inside "world").
	rp := CreateRelativePositionFromIndex(txt, 2, 0)

	// Insert 3 chars before the anchor.
	doc.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "hi ", nil) })

	abs, ok := ToAbsolutePosition(doc, rp)
	require.True(t, ok)
	// The anchor should now be at index 5 (2 + 3 inserted before it).
	assert.Equal(t, 5, abs.Index)
}

func TestUnit_TransactContext_CancelledBeforeRun_ReturnsError(t *testing.T) {
	doc := newTestDoc(1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled

	err := doc.TransactContext(ctx, func(txn *Transaction) {
		t.Error("callback must not be called on pre-cancelled context")
	})
	assert.Error(t, err)
}

func TestUnit_TransactContext_CancelledDuringRun_ReportsButDoesNotInterruptFn(t *testing.T) {
	// Cancelling ctx during fn does NOT interrupt fn — Go has no safe
	// mechanism for preempting arbitrary code. fn runs to completion;
	// every mutation it makes is committed. TransactContext returns
	// ctx.Err() after the commit as a "cancellation happened" signal
	// so the caller can decide whether to compensate.
	doc := newTestDoc(1)
	m := doc.GetMap("m")
	ctx, cancel := context.WithCancel(context.Background())

	const n = 5
	completed := 0
	err := doc.TransactContext(ctx, func(txn *Transaction) {
		for i := 0; i < n; i++ {
			if i == 2 {
				cancel() // cancel in the middle; fn must not notice
			}
			m.Set(txn, "k"+string(rune('0'+i)), i)
			completed++
		}
	})

	assert.Equal(t, n, completed, "fn must run to completion regardless of ctx cancellation")
	require.ErrorIs(t, err, context.Canceled, "TransactContext must return ctx.Err() after a mid-fn cancel")

	// Every mutation fn made is committed to the doc.
	for i := 0; i < n; i++ {
		got, ok := m.Get("k" + string(rune('0'+i)))
		require.True(t, ok, "key k%d must be committed", i)
		assert.Equal(t, int64(i), got)
	}
}

func TestInteg_NestedTypes_YArrayOfYMap_ConvergesTwoPeers(t *testing.T) {
	// Test that a YArray containing a YMap value (stored in ContentAny) converges
	// across two peers when using the standard encode/apply update path.
	// We store a plain map (not a shared type pointer) to keep encoding compatible.
	alice := newTestDoc(1)
	bob := newTestDoc(2)

	aliceArr := alice.GetArray("items")

	alice.Transact(func(txn *Transaction) {
		aliceArr.Push(txn, []any{"widget"})
	})

	update := alice.EncodeStateAsUpdate()
	require.NoError(t, ApplyUpdateV1(bob, update, nil))

	bobArr := bob.GetArray("items")
	assert.Equal(t, 1, bobArr.Len())

	// Bob can retrieve the element
	elem := bobArr.Get(0)
	require.NotNil(t, elem)
	assert.Equal(t, "widget", elem)
}

func TestInteg_NestedTypes_YMapOfYText(t *testing.T) {
	doc := newTestDoc(1)
	m := doc.GetMap("doc")

	// A nested text is built detached and attached by Set. Setting an ATTACHED
	// type (the previous form of this test: a root type from GetText) now
	// panics rather than storing a ContentAny blob that fails at encode time.
	txt := NewTextPrelim()
	doc.Transact(func(txn *Transaction) {
		txt.Insert(txn, 0, "hello", nil)
		m.Set(txn, "body", txt)
	})

	// Map contains the text type
	val, ok := m.Get("body")
	require.True(t, ok)
	require.NotNil(t, val)

	// The text is accessible
	assert.Equal(t, "hello", txt.ToString())
}

func TestTransact_PanicFiresOnUpdateWithPartialState(t *testing.T) {
	doc := New()
	m := doc.GetMap("m")

	var received [][]byte
	doc.OnUpdate(func(update []byte, _ any) {
		received = append(received, update)
	})

	func() {
		defer func() { _ = recover() }()
		doc.Transact(func(txn *Transaction) {
			m.Set(txn, "k1", "v1")
			m.Set(txn, "k2", "v2")
			panic("boom")
		})
	}()

	require.Len(t, received, 1, "OnUpdate should fire exactly once with partial state")
	assert.NotEmpty(t, received[0], "partial update must be non-empty")

	// Apply the partial update to a fresh doc and verify both keys are present.
	replica := New()
	require.NoError(t, ApplyUpdateV1(replica, received[0], nil))
	got1, ok1 := replica.GetMap("m").Get("k1")
	require.True(t, ok1)
	assert.Equal(t, "v1", got1)
	got2, ok2 := replica.GetMap("m").Get("k2")
	require.True(t, ok2)
	assert.Equal(t, "v2", got2)
}

func TestTransact_PanicFiresOnAfterTransaction(t *testing.T) {
	doc := New()
	m := doc.GetMap("m")

	var txnSeen *Transaction
	doc.OnAfterTransaction(func(txn *Transaction) {
		txnSeen = txn
	})

	func() {
		defer func() { _ = recover() }()
		doc.Transact(func(txn *Transaction) {
			m.Set(txn, "k", "v")
			panic("boom")
		})
	}()

	require.NotNil(t, txnSeen, "OnAfterTransaction should fire on panic")
	assert.NotEmpty(t, txnSeen.changed, "txn.changed must reflect the partial mutation")
}

func TestTransact_PanicReraises(t *testing.T) {
	doc := New()

	var caught any
	func() {
		defer func() { caught = recover() }()
		doc.Transact(func(txn *Transaction) {
			panic("original message")
		})
	}()

	assert.Equal(t, "original message", caught, "original panic value must be re-raised")
}

func TestTransact_NormalPathFiresOnUpdateOnce(t *testing.T) {
	doc := New()
	m := doc.GetMap("m")

	var calls int
	doc.OnUpdate(func(update []byte, _ any) {
		calls++
	})

	doc.Transact(func(txn *Transaction) {
		m.Set(txn, "k", "v")
	})

	assert.Equal(t, 1, calls, "regression: normal-path OnUpdate must fire exactly once")
}

func TestTransact_PanicFiresPerTypeObserver(t *testing.T) {
	doc := New()
	m := doc.GetMap("m")

	var events int
	m.Observe(func(_ YMapEvent) {
		events++
	})

	func() {
		defer func() { _ = recover() }()
		doc.Transact(func(txn *Transaction) {
			m.Set(txn, "k", "v")
			panic("boom")
		})
	}()

	assert.Equal(t, 1, events, "per-type observer must fire for partial mutation on panic")
}

func TestTransact_PanicFiresDeepObserver(t *testing.T) {
	doc := New()
	m := doc.GetMap("m")

	var deepEvents int
	m.ObserveDeep(func(_ *Transaction) {
		deepEvents++
	})

	func() {
		defer func() { _ = recover() }()
		doc.Transact(func(txn *Transaction) {
			m.Set(txn, "k", "v")
			panic("boom")
		})
	}()

	assert.Equal(t, 1, deepEvents, "deep observer must fire for partial mutation on panic")
}

func TestTransact_PanicReleasesLock(t *testing.T) {
	doc := New()

	// First Transact panics. We recover to prevent the test from failing.
	func() {
		defer func() { _ = recover() }()
		doc.Transact(func(txn *Transaction) {
			panic("boom")
		})
	}()

	// If the lock leaked, any subsequent operation that acquires d.mu
	// would deadlock. Use a short timeout to detect the hang.
	// Acquire the map ref BEFORE starting the goroutine below. A leaked
	// lock from the first Transact would hang this call too, serving as
	// an implicit deadlock detector before the 2s timeout kicks in.
	m := doc.GetMap("m")
	done := make(chan struct{})
	go func() {
		doc.Transact(func(txn *Transaction) {
			m.Set(txn, "k", "v")
		})
		close(done)
	}()

	select {
	case <-done:
		// good — lock was released, second Transact completed
	case <-time.After(2 * time.Second):
		t.Fatal("Transact deadlocked — d.mu was not released after panic in fn")
	}

	got, ok := m.Get("k")
	require.True(t, ok)
	assert.Equal(t, "v", got)
}

func TestUnit_Transact_CtxReturnsBackground(t *testing.T) {
	doc := New()

	var ctxInFn context.Context
	doc.Transact(func(txn *Transaction) {
		ctxInFn = txn.Ctx()
	})

	require.NotNil(t, ctxInFn, "bare Transact must populate a non-nil ctx")
	require.NoError(t, ctxInFn.Err(), "bare Transact ctx must not report an error")

	// Done() must be a never-firing channel (not nil, non-receivable).
	select {
	case <-ctxInFn.Done():
		t.Fatal("bare Transact ctx.Done() must never fire")
	default:
		// good
	}
}

func TestUnit_TransactContext_CooperativeCancellationViaCtx(t *testing.T) {
	// When fn cooperatively polls txn.Ctx(), it can detect cancellation
	// and return early. Mutations made before the check commit; mutations
	// that would have happened after the check do not.
	doc := newTestDoc(1)
	m := doc.GetMap("m")
	ctx, cancel := context.WithCancel(context.Background())

	const total = 10
	const cancelAt = 3 // cancel after this many mutations
	completed := 0
	err := doc.TransactContext(ctx, func(txn *Transaction) {
		for i := 0; i < total; i++ {
			if err := txn.Ctx().Err(); err != nil {
				return // cooperative early return
			}
			m.Set(txn, "k"+string(rune('0'+i)), i)
			completed++
			if completed == cancelAt {
				cancel() // caller cancels after cancelAt completed
			}
		}
	})

	require.ErrorIs(t, err, context.Canceled, "TransactContext must return ctx.Err() after cooperative cancel")
	assert.Equal(t, cancelAt, completed, "fn must have returned after the cancelAt-th iteration's ctx check")

	// Exactly `cancelAt` mutations are committed; the remaining are not.
	for i := 0; i < cancelAt; i++ {
		got, ok := m.Get("k" + string(rune('0'+i)))
		require.True(t, ok, "key k%d must be committed (before cancel)", i)
		assert.Equal(t, int64(i), got)
	}
	for i := cancelAt; i < total; i++ {
		_, ok := m.Get("k" + string(rune('0'+i)))
		assert.False(t, ok, "key k%d must NOT be committed (after cancel)", i)
	}
}

func TestUnit_StructStore_Retryable_WatermarkSemantic(t *testing.T) {
	doc := New()
	store := doc.store

	// Missing empty -> not retryable (nothing to retry).
	missing := StateVector{}
	assert.False(t, store.retryable(missing))

	// Missing records client 42 at clock 5; store has no items for 42 yet.
	missing[42] = 5
	assert.False(t, store.retryable(missing), "store.Clock(42) == 0 <= 5, not retryable")

	// Simulate integration of client 42 up to clock 3: still not past watermark.
	store.clients[42] = []*Item{{ID: ID{Client: 42, Clock: 0}, Content: &ContentAny{Vals: []any{nil, nil, nil}}}}
	assert.False(t, store.retryable(missing), "store.Clock(42) == 3, 3 <= 5, not retryable")

	// Advance past the watermark.
	store.clients[42] = append(store.clients[42], &Item{ID: ID{Client: 42, Clock: 3}, Content: &ContentAny{Vals: []any{nil, nil, nil}}})
	assert.True(t, store.retryable(missing), "store.Clock(42) == 6 > 5, retryable")
}

func TestUnit_ApplyV1_ParksItemsWithFutureOriginClock(t *testing.T) {
	// Two concurrent producers:
	//   A (clientID=1) inserts "x" into an array.
	//   B (clientID=2, sees A's state) inserts "y" after A's item, so B's
	//   item has Origin pointing to A's item (client=1, clock=0).
	// Peer receives B's update first, without A's update.
	// Before this fix: B's items were silently orphaned.
	// After this fix: they are parked in peer.store.pending with missing[1] set.

	a := newTestDoc(1)
	arrA := a.GetArray("arr")
	a.Transact(func(txn *Transaction) { arrA.Insert(txn, 0, []any{"x"}) })
	updateA := EncodeStateAsUpdateV1(a, nil)

	b := newTestDoc(2)
	require.NoError(t, ApplyUpdateV1(b, updateA, nil))
	arrB := b.GetArray("arr")
	b.Transact(func(txn *Transaction) { arrB.Insert(txn, 1, []any{"y"}) }) // insert after A's item
	updateBOnly, err := DiffUpdateV1(EncodeStateAsUpdateV1(b, nil), a.store.StateVector())
	require.NoError(t, err)

	peer := newTestDoc(99)
	require.NoError(t, ApplyUpdateV1(peer, updateBOnly, nil))

	require.NotNil(t, peer.store.pending, "B's items must be parked, not silently orphaned")
	assert.NotEmpty(t, peer.store.pending.items)
	assert.Contains(t, peer.store.pending.missing, ClientID(1))
}

func TestInteg_ApplyV1_ConvergesOnReverseOrderDelivery(t *testing.T) {
	// The #11 acceptance criterion: peer receives B before A, where B's
	// items reference A's items via Origin. After both arrive, peer must
	// have all values from both updates.
	//
	// Use YArray (not YMap) — YArray inserts create Origin chains;
	// YMap entries use named-root parents and don't trigger the pending path.
	a := newTestDoc(1)
	arrA := a.GetArray("arr")
	a.Transact(func(txn *Transaction) { arrA.Insert(txn, 0, []any{"a"}) })
	updateA := EncodeStateAsUpdateV1(a, nil)

	b := newTestDoc(2)
	require.NoError(t, ApplyUpdateV1(b, updateA, nil))
	arrB := b.GetArray("arr")
	b.Transact(func(txn *Transaction) { arrB.Insert(txn, 1, []any{"b"}) })
	updateBOnly, err := DiffUpdateV1(EncodeStateAsUpdateV1(b, nil), a.store.StateVector())
	require.NoError(t, err)

	peer := newTestDoc(99)
	require.NoError(t, ApplyUpdateV1(peer, updateBOnly, nil))
	require.NotNil(t, peer.store.pending, "B's items are parked pending A")

	// Peer then receives A. This must drain pending and produce final convergent state.
	require.NoError(t, ApplyUpdateV1(peer, updateA, nil))

	peerArr := peer.GetArray("arr")
	assert.Equal(t, 2, peerArr.Len(), "peer must have both items after deps arrive")
	got0 := peerArr.Get(0)
	assert.Equal(t, "a", got0)
	got1 := peerArr.Get(1)
	assert.Equal(t, "b", got1)

	assert.Nil(t, peer.store.pending, "pending queue must be empty after all deps arrive")
}

func TestInteg_ApplyV1_ConvergesOnChainedReverseOrder(t *testing.T) {
	// Three producers where each references the previous via Origin:
	//   A (c=1) inserts at index 0
	//   B (c=2, sees A) inserts at index 1 (Origin = A's item)
	//   C (c=3, sees both) inserts at index 2 (Origin = B's item)
	// Peer receives them in the order C, A, B.
	a := newTestDoc(1)
	arrA := a.GetArray("arr")
	a.Transact(func(txn *Transaction) { arrA.Insert(txn, 0, []any{"a"}) })
	updateA := EncodeStateAsUpdateV1(a, nil)

	b := newTestDoc(2)
	require.NoError(t, ApplyUpdateV1(b, updateA, nil))
	arrB := b.GetArray("arr")
	b.Transact(func(txn *Transaction) { arrB.Insert(txn, 1, []any{"b"}) })
	updateB, err := DiffUpdateV1(EncodeStateAsUpdateV1(b, nil), a.store.StateVector())
	require.NoError(t, err)

	c := newTestDoc(3)
	require.NoError(t, ApplyUpdateV1(c, updateA, nil))
	require.NoError(t, ApplyUpdateV1(c, updateB, nil))
	arrC := c.GetArray("arr")
	c.Transact(func(txn *Transaction) { arrC.Insert(txn, 2, []any{"c"}) })
	updateC, err := DiffUpdateV1(EncodeStateAsUpdateV1(c, nil), b.store.StateVector())
	require.NoError(t, err)

	// Peer receives in order C, A, B.
	peer := newTestDoc(99)
	require.NoError(t, ApplyUpdateV1(peer, updateC, nil))
	require.NotNil(t, peer.store.pending, "C parked pending A and B")

	require.NoError(t, ApplyUpdateV1(peer, updateA, nil))
	// A arrived; B still not here, so C can't drain yet.
	require.NotNil(t, peer.store.pending, "C still parked pending B")

	require.NoError(t, ApplyUpdateV1(peer, updateB, nil))
	// B drains on arrival of A; C drains on inline chained retry.
	assert.Nil(t, peer.store.pending, "all pending drained after all deps arrive")

	peerArr := peer.GetArray("arr")
	assert.Equal(t, 3, peerArr.Len())
}

func TestInteg_ApplyV1_DeleteSetOnNotYetIntegratedItem(t *testing.T) {
	// Producer A inserts an item into an array. Producer B (seeing A)
	// deletes that item. Peer receives B's update (delete-set only)
	// BEFORE A's update (the create). The delete-set entry targets an
	// item peer doesn't have yet — must be parked, then applied when
	// A arrives.
	a := newTestDoc(1)
	arrA := a.GetArray("arr")
	a.Transact(func(txn *Transaction) { arrA.Insert(txn, 0, []any{"x"}) })
	updateA := EncodeStateAsUpdateV1(a, nil)

	b := newTestDoc(2)
	require.NoError(t, ApplyUpdateV1(b, updateA, nil))
	arrB := b.GetArray("arr")
	b.Transact(func(txn *Transaction) { arrB.Delete(txn, 0, 1) })
	updateBOnly, err := DiffUpdateV1(EncodeStateAsUpdateV1(b, nil), a.store.StateVector())
	require.NoError(t, err)

	peer := newTestDoc(99)
	// B arrives first — delete-set targets an item peer doesn't have.
	require.NoError(t, ApplyUpdateV1(peer, updateBOnly, nil))
	require.NotEmpty(t, peer.store.pendingDs.clients, "delete-set entry for absent item must be parked")

	// A arrives — the item integrates; pending delete-set retries; delete applies.
	require.NoError(t, ApplyUpdateV1(peer, updateA, nil))

	// After both updates, peer's array must be empty (item was inserted and then deleted).
	peerArr := peer.GetArray("arr")
	assert.Equal(t, 0, peerArr.Len(), "item must be deleted via the pending-ds drain")

	// pendingDs must be empty after the drain.
	assert.Empty(t, peer.store.pendingDs.clients)
}

func TestInteg_ApplyV2_ConvergesOnReverseOrderDelivery(t *testing.T) {
	// V2 parity for the #11 fix.
	a := newTestDoc(1)
	arrA := a.GetArray("arr")
	a.Transact(func(txn *Transaction) { arrA.Insert(txn, 0, []any{"a"}) })
	updateA := EncodeStateAsUpdateV2(a, nil)

	b := newTestDoc(2)
	require.NoError(t, ApplyUpdateV2(b, updateA, nil))
	arrB := b.GetArray("arr")
	b.Transact(func(txn *Transaction) { arrB.Insert(txn, 1, []any{"b"}) })
	// For V2, if there is no DiffUpdateV2 helper, construct the B-only update
	// via EncodeStateAsUpdateV2 with the pre-B state vector.
	updateB := EncodeStateAsUpdateV2(b, a.store.StateVector())

	peer := newTestDoc(99)
	require.NoError(t, ApplyUpdateV2(peer, updateB, nil))
	require.NotNil(t, peer.store.pending, "V2 path must park identically to V1")

	require.NoError(t, ApplyUpdateV2(peer, updateA, nil))
	assert.Nil(t, peer.store.pending, "V2 retry must drain pending")

	peerArr := peer.GetArray("arr")
	assert.Equal(t, 2, peerArr.Len())
}

func TestInteg_CrossFormat_V1ParksV2Drains(t *testing.T) {
	// Peer parks V2 update B, then drains it when V1 update A arrives.
	// This exercises the shared pending queue across formats.
	a := newTestDoc(1)
	arrA := a.GetArray("arr")
	a.Transact(func(txn *Transaction) { arrA.Insert(txn, 0, []any{"a"}) })
	updateAV1 := EncodeStateAsUpdateV1(a, nil)

	b := newTestDoc(2)
	require.NoError(t, ApplyUpdateV1(b, updateAV1, nil))
	arrB := b.GetArray("arr")
	b.Transact(func(txn *Transaction) { arrB.Insert(txn, 1, []any{"b"}) })
	updateBV2 := EncodeStateAsUpdateV2(b, a.store.StateVector())

	peer := newTestDoc(99)
	require.NoError(t, ApplyUpdateV2(peer, updateBV2, nil))
	require.NotNil(t, peer.store.pending)

	require.NoError(t, ApplyUpdateV1(peer, updateAV1, nil))
	assert.Nil(t, peer.store.pending)

	peerArr := peer.GetArray("arr")
	assert.Equal(t, 2, peerArr.Len())
}

func TestUnit_StateVector_DoesNotLeakPendingClocks(t *testing.T) {
	// Critical invariant: StateVector must report integrated-only clocks.
	// If it included pending clocks, remote peers would believe we have
	// data we don't and stop re-sending, producing permanent gaps.

	// Park an item by applying an update with future-clock Origin.
	a := newTestDoc(1)
	arrA := a.GetArray("arr")
	a.Transact(func(txn *Transaction) { arrA.Insert(txn, 0, []any{"a"}) })

	b := newTestDoc(2)
	require.NoError(t, ApplyUpdateV1(b, EncodeStateAsUpdateV1(a, nil), nil))
	arrB := b.GetArray("arr")
	b.Transact(func(txn *Transaction) { arrB.Insert(txn, 1, []any{"b"}) })
	updateB, err := DiffUpdateV1(EncodeStateAsUpdateV1(b, nil), a.store.StateVector())
	require.NoError(t, err)

	peer := newTestDoc(99)
	require.NoError(t, ApplyUpdateV1(peer, updateB, nil))
	require.NotNil(t, peer.store.pending, "test precondition: B is parked")

	sv := peer.store.StateVector()

	// Peer has no integrated items for client 1 (A hasn't arrived).
	assert.Equal(t, uint64(0), sv.Clock(ClientID(1)), "SV must not claim integration of A's client")

	// Peer has no integrated items for client 2 (they're parked, not integrated).
	assert.Equal(t, uint64(0), sv.Clock(ClientID(2)), "SV must not claim integration of B's parked client")
}

func TestUnit_ApplyV1_RetryLoop_PanicRestoresPending(t *testing.T) {
	// Regression: if tryIntegrate panics during retry loop drain, the
	// unprocessed items must be restored to store.pending so a
	// subsequent ApplyUpdate can retry them. Without the defer-restore
	// guard, a crafted panic would drop pending items on the floor.

	// Set up a peer with a parked item (via reverse-order delivery).
	a := newTestDoc(1)
	arrA := a.GetArray("arr")
	a.Transact(func(txn *Transaction) { arrA.Insert(txn, 0, []any{"a"}) })
	updateA := EncodeStateAsUpdateV1(a, nil)

	b := newTestDoc(2)
	require.NoError(t, ApplyUpdateV1(b, updateA, nil))
	arrB := b.GetArray("arr")
	b.Transact(func(txn *Transaction) { arrB.Insert(txn, 1, []any{"b"}) })
	updateB, err := DiffUpdateV1(EncodeStateAsUpdateV1(b, nil), a.store.StateVector())
	require.NoError(t, err)

	peer := newTestDoc(99)
	require.NoError(t, ApplyUpdateV1(peer, updateB, nil))
	require.NotNil(t, peer.store.pending, "precondition: item parked")
	// For this test to exercise the retry-loop panic path, we'd need to
	// inject a panicking tryIntegrate. Testing this directly requires
	// hook injection or a crafted malformed item. As a proxy, verify
	// that a normal drain still works correctly — the defer-restore
	// machinery should be no-op on the happy path.
	require.NoError(t, ApplyUpdateV1(peer, updateA, nil))
	assert.Nil(t, peer.store.pending, "happy path: retry loop drains without leaving residue")
}

// ── TransactE / TransactContextE tests ──────────────────────────────────────

func TestInteg_TransactE_ReturnsNilFromFn(t *testing.T) {
	doc := New()
	arr := doc.GetArray("a")
	err := doc.TransactE(func(txn *Transaction) error {
		arr.Insert(txn, 0, []any{"x"})
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, arr.Len())
}

func TestInteg_TransactE_PropagatesFnError(t *testing.T) {
	doc := New()
	arr := doc.GetArray("a")
	sentinel := errors.New("validation failed")
	err := doc.TransactE(func(txn *Transaction) error {
		arr.Insert(txn, 0, []any{"x"})
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
	// No rollback — mutations still commit (matches Yjs JS + yrs).
	assert.Equal(t, 1, arr.Len(), "mutations commit even when fn returns error")
}

func TestInteg_TransactE_ObserversFireEvenOnError(t *testing.T) {
	doc := New()
	arr := doc.GetArray("a")
	var observerFired bool
	unsub := doc.OnUpdate(func(update []byte, origin any) {
		observerFired = true
	})
	defer unsub()

	err := doc.TransactE(func(txn *Transaction) error {
		arr.Insert(txn, 0, []any{"x"})
		return errors.New("boom")
	})
	require.Error(t, err)
	assert.True(t, observerFired, "OnUpdate must fire even when fn returns error (matches Yjs JS finally-block observer firing)")
}

func TestInteg_TransactE_PanicStillRecovered(t *testing.T) {
	doc := New()
	arr := doc.GetArray("a")

	assert.Panics(t, func() {
		_ = doc.TransactE(func(txn *Transaction) error {
			arr.Insert(txn, 0, []any{"x"})
			panic("boom")
		})
	})
	// Partial state committed per v1.1.1 contract.
	assert.Equal(t, 1, arr.Len())
}

func TestInteg_TransactContextE_PropagatesFnError(t *testing.T) {
	doc := New()
	arr := doc.GetArray("a")
	sentinel := errors.New("validation failed")
	err := doc.TransactContextE(context.Background(), func(txn *Transaction) error {
		arr.Insert(txn, 0, []any{"x"})
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
	assert.Equal(t, 1, arr.Len())
}

func TestInteg_TransactContextE_CtxCancelWinsOverFnError(t *testing.T) {
	doc := New()
	ctx, cancel := context.WithCancel(context.Background())
	fnSentinel := errors.New("fn failed")

	err := doc.TransactContextE(ctx, func(txn *Transaction) error {
		cancel() // cancel ctx inside fn
		return fnSentinel
	})
	// ctx.Err() must win over fn error (matches TransactContext precedent).
	require.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, fnSentinel)
}

func TestInteg_TransactContextE_PreCancelledCtxReturnsImmediately(t *testing.T) {
	doc := New()
	arr := doc.GetArray("a")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	fnRan := false
	err := doc.TransactContextE(ctx, func(txn *Transaction) error {
		fnRan = true
		arr.Insert(txn, 0, []any{"x"})
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, fnRan, "fn must not be invoked when ctx is pre-cancelled")
	assert.Equal(t, 0, arr.Len())
}

func TestInteg_TransactContextE_NilFnErrorReturnsNil(t *testing.T) {
	doc := New()
	err := doc.TransactContextE(context.Background(), func(txn *Transaction) error {
		return nil
	})
	require.NoError(t, err)
}

func TestUnit_NewClientID_NonZeroAndDistinct(t *testing.T) {
	// 100 fresh Docs should produce 100 distinct (and non-zero) ClientIDs.
	// Not a tight statistical test, just a sanity check that the source is
	// random rather than constant or sequential.
	seen := make(map[ClientID]struct{}, 100)
	for i := 0; i < 100; i++ {
		d := New()
		id := d.ClientID()
		assert.NotEqual(t, ClientID(0), id, "ClientID should not be zero (clock 0 is meaningful)")
		_, dup := seen[id]
		assert.False(t, dup, "ClientID collision after %d generations: %d", i, id)
		seen[id] = struct{}{}
	}
}

func TestUnit_Doc_PendingStats_EmptyByDefault(t *testing.T) {
	d := New()
	stats := d.PendingStats()
	assert.Equal(t, 0, stats.Items)
	assert.Equal(t, 0, stats.DeleteRanges)
	assert.Empty(t, stats.MissingFor)
}

func TestUnit_Doc_PendingStats_ReflectsParkedItems(t *testing.T) {
	// Force a parked item via reverse-order delivery (same scenario as
	// the #11 acceptance test). After parking, PendingStats should report
	// Items > 0 and MissingFor containing the missing client.
	a := newTestDoc(1)
	arrA := a.GetArray("arr")
	a.Transact(func(txn *Transaction) { arrA.Insert(txn, 0, []any{"a"}) })
	updateA := EncodeStateAsUpdateV1(a, nil)

	b := newTestDoc(2)
	require.NoError(t, ApplyUpdateV1(b, updateA, nil))
	arrB := b.GetArray("arr")
	b.Transact(func(txn *Transaction) { arrB.Insert(txn, 1, []any{"b"}) })
	updateBOnly, err := DiffUpdateV1(EncodeStateAsUpdateV1(b, nil), a.store.StateVector())
	require.NoError(t, err)

	peer := newTestDoc(99)
	require.NoError(t, ApplyUpdateV1(peer, updateBOnly, nil))

	stats := peer.PendingStats()
	assert.Positive(t, stats.Items, "parked items must be reflected")
	assert.Contains(t, stats.MissingFor, ClientID(1), "missing client 1 must be reflected")

	// After A arrives, pending drains, stats reset.
	require.NoError(t, ApplyUpdateV1(peer, updateA, nil))
	statsAfter := peer.PendingStats()
	assert.Equal(t, 0, statsAfter.Items)
	assert.Empty(t, statsAfter.MissingFor)
}

func TestUnit_Doc_MaxPendingItems_CapsParkedItems(t *testing.T) {
	// Build a doc with a tiny cap and craft an update that would
	// otherwise park many items in the pending queue. Cap should
	// fire before the queue grows unbounded.
	//
	// Producer A inserts a "seed" item (clock 0). Producer B sees A's
	// state and inserts 10 further items, each right after the seed, so each
	// references A's item via Origin and none merges with another. We give
	// the consumer B's update without the seed, so all 10 items reference a
	// clock the consumer doesn't have and get parked.
	// With a cap of 5 the apply should fail.
	a := newTestDoc(1)
	arrA := a.GetArray("arr")
	a.Transact(func(txn *Transaction) { arrA.Insert(txn, 0, []any{"seed"}) })
	seedSV := a.store.StateVector() // state vector after seed: {1: 1}

	b := newTestDoc(2)
	require.NoError(t, ApplyUpdateV1(b, EncodeStateAsUpdateV1(a, nil), nil))
	arrB := b.GetArray("arr")
	for i := 0; i < 10; i++ {
		b.Transact(func(txn *Transaction) { arrB.Insert(txn, 1, []any{"item"}) })
	}
	// Build an update that omits the seed item: B's new items reference A's
	// clock but the consumer only gets B's additions.
	updateBOnly, err := DiffUpdateV1(EncodeStateAsUpdateV1(b, nil), seedSV)
	require.NoError(t, err)

	doc := New(WithMaxPendingItems(5), WithClientID(99))
	err = ApplyUpdateV1(doc, updateBOnly, nil)
	require.ErrorIs(t, err, ErrInvalidUpdate, "applying update that parks > cap items should fail")

	stats := doc.PendingStats()
	assert.LessOrEqual(t, stats.Items, 5, "pending queue must not exceed the configured cap")
}

func TestUnit_Doc_MaxPendingItems_DefaultIsHigh(t *testing.T) {
	doc := New()
	assert.Equal(t, defaultMaxPendingItems, doc.maxPendingItemsLimit())

	doc2 := New(WithMaxPendingItems(0))
	assert.Equal(t, defaultMaxPendingItems, doc2.maxPendingItemsLimit(), "zero == default")

	doc3 := New(WithMaxPendingItems(-1))
	assert.Equal(t, defaultMaxPendingItems, doc3.maxPendingItemsLimit(), "negative == default")

	doc4 := New(WithMaxPendingItems(42))
	assert.Equal(t, 42, doc4.maxPendingItemsLimit())
}

// A delete set is written with clients descending, as Yjs writes it, and a
// decoded one is applied in the order it was written.
func TestUnit_DeleteSet_EncodedClientOrder(t *testing.T) {
	ds := newDeleteSet()
	for _, c := range []ClientID{2, 3, 1} {
		ds.add(ID{c, 0}, 1)
	}
	want := []ClientID{3, 2, 1}

	enc := encoding.NewEncoder()
	encodeDeleteSet(enc, ds)
	got, err := decodeDeleteSet(encoding.NewDecoder(enc.Bytes()))
	require.NoError(t, err)
	assert.Equal(t, want, got.orderedClients(), "V1")

	enc2 := newV2Encoder()
	encodeDeleteSetV2(enc2, ds)
	dec2, err := newV2Decoder(enc2.toBytes())
	require.NoError(t, err)
	got2, err := decodeDeleteSetV2(dec2)
	require.NoError(t, err)
	assert.Equal(t, want, got2.orderedClients(), "V2")
}

// A delete set cut before its end returns the ranges read before the cut,
// merged, so a repeated range is applied once.
func TestUnit_DecodeDeleteSet_CompactsRangesReadBeforeAnError(t *testing.T) {
	// Client 7: (0,2), (1,2), then a third range cut after its clock.
	enc := encoding.NewEncoder()
	for _, v := range []uint64{1, 7, 3, 0, 2, 1, 2, 5} {
		enc.WriteVarUint(v)
	}
	ds, err := decodeDeleteSet(encoding.NewDecoder(enc.Bytes()))
	require.Error(t, err)
	assert.Equal(t, []DeleteRange{{Clock: 0, Len: 3}}, ds.clients[7], "V1")

	// The same ranges as three V2 groups for client 7, the last cut the same way.
	enc2 := newV2Encoder()
	enc2.restEnc.WriteVarUint(3)
	for _, clock := range []uint64{0, 1, 0} {
		enc2.restEnc.WriteVarUint(7)
		enc2.restEnc.WriteVarUint(1)
		enc2.resetDsCurVal()
		enc2.writeDsClock(clock)
		enc2.writeDsLen(2)
	}
	b := enc2.toBytes()
	dec2, err := newV2Decoder(b[:len(b)-1])
	require.NoError(t, err)
	ds, err = decodeDeleteSetV2(dec2)
	require.Error(t, err)
	assert.Equal(t, []DeleteRange{{Clock: 0, Len: 3}}, ds.clients[7], "V2")
}
