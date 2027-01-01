package crdt

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// runWithin reports whether fn returned before d elapsed; a timeout means a
// deadlock, not slowness.
func runWithin(t *testing.T, d time.Duration, fn func()) bool {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// An OnStackItemAdded callback may use the UndoManager and the document that
// fired it. Yjs fires this event with no lock held, so a listener can read the
// stacks or edit the document; ygo must not deadlock on its own mutex.
func TestUnit_UndoManager_CallbackReentersFromCapture(t *testing.T) {
	cases := []struct {
		name string
		act  func(doc *Doc, um *UndoManager, txt *YText)
	}{
		{"UndoStackSize", func(_ *Doc, um *UndoManager, _ *YText) { um.UndoStackSize() }},
		{"RedoStackSize", func(_ *Doc, um *UndoManager, _ *YText) { um.RedoStackSize() }},
		{"StopCapturing", func(_ *Doc, um *UndoManager, _ *YText) { um.StopCapturing() }},
		{"Clear", func(_ *Doc, um *UndoManager, _ *YText) { um.Clear() }},
		{"OnStackItemAdded", func(_ *Doc, um *UndoManager, _ *YText) {
			um.OnStackItemAdded(func(*StackItem, bool) {})
		}},
		{"TransactInScope", func(doc *Doc, _ *UndoManager, txt *YText) {
			doc.Transact(func(tx *Transaction) { txt.Insert(tx, 0, "x", nil) })
		}},
		{"TransactOutOfScope", func(doc *Doc, _ *UndoManager, _ *YText) {
			other := doc.GetText("other")
			doc.Transact(func(tx *Transaction) { other.Insert(tx, 0, "x", nil) })
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := New()
			txt := doc.GetText("t")
			um := NewUndoManager(doc, []SharedType{txt})
			t.Cleanup(um.Destroy)

			fired := false
			um.OnStackItemAdded(func(*StackItem, bool) {
				if fired {
					return
				}
				fired = true
				tc.act(doc, um, txt)
			})

			ok := runWithin(t, 5*time.Second, func() {
				doc.Transact(func(tx *Transaction) { txt.Insert(tx, 0, "hello", nil) })
			})
			require.True(t, ok, "callback re-entering the UndoManager deadlocked")
			require.True(t, fired, "callback never ran")
		})
	}
}

// The same callback also fires from pop, on the undo and redo paths.
func TestUnit_UndoManager_CallbackReentersFromPop(t *testing.T) {
	doc := New()
	txt := doc.GetText("t")
	um := NewUndoManager(doc, []SharedType{txt})
	t.Cleanup(um.Destroy)

	doc.Transact(func(tx *Transaction) { txt.Insert(tx, 0, "hello", nil) })

	var sizes []int
	um.OnStackItemAdded(func(*StackItem, bool) { sizes = append(sizes, um.UndoStackSize()) })

	require.True(t, runWithin(t, 5*time.Second, func() { um.Undo() }),
		"callback fired from Undo deadlocked")
	require.True(t, runWithin(t, 5*time.Second, func() { um.Redo() }),
		"callback fired from Redo deadlocked")
	require.NotEmpty(t, sizes, "callback never ran from pop")
}

// Another goroutine may use the manager while a callback runs: the callback
// here stays open until a concurrent registration has returned.
func TestInteg_UndoManager_RegisterWhileFiring(t *testing.T) {
	doc := New()
	txt := doc.GetText("t")
	um := NewUndoManager(doc, []SharedType{txt})
	t.Cleanup(um.Destroy)

	firing, registered := make(chan struct{}), make(chan struct{})
	overlapped, late := false, 0
	um.OnStackItemAdded(func(*StackItem, bool) {
		if overlapped {
			return
		}
		close(firing)
		select {
		case <-registered:
			overlapped = true
		case <-time.After(5 * time.Second):
		}
	})
	go func() {
		<-firing
		um.OnStackItemAdded(func(*StackItem, bool) { late++ })
		close(registered)
	}()

	doc.Transact(func(tx *Transaction) { txt.Insert(tx, 0, "a", nil) })
	require.True(t, overlapped, "a registration waited for the running callback")
	require.Zero(t, late, "a callback registered during an event does not get that event")

	um.StopCapturing()
	doc.Transact(func(tx *Transaction) { txt.Insert(tx, 1, "b", nil) })
	require.Equal(t, 1, late)
}

// As in Yjs, the event fires once the stacks are settled: an edit that
// invalidates the redo stack has cleared it by then.
func TestUnit_UndoManager_CallbackSeesSettledStacks(t *testing.T) {
	doc := New()
	txt := doc.GetText("t")
	um := NewUndoManager(doc, []SharedType{txt})
	t.Cleanup(um.Destroy)
	doc.Transact(func(tx *Transaction) { txt.Insert(tx, 0, "a", nil) })
	require.True(t, um.Undo())
	require.Equal(t, 1, um.RedoStackSize())

	undo, redo := -1, -1
	um.OnStackItemAdded(func(*StackItem, bool) { undo, redo = um.UndoStackSize(), um.RedoStackSize() })
	require.True(t, runWithin(t, 5*time.Second, func() {
		doc.Transact(func(tx *Transaction) { txt.Insert(tx, 0, "b", nil) })
	}))
	require.Equal(t, 1, undo)
	require.Zero(t, redo)
}
