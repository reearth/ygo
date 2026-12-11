package crdt

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A format value can be a map or a slice: a link mark's attributes, as
// y-prosemirror and Quill store them. Observing such a text used to panic
// while the observer delta was built, under the document lock.
func TestUnit_YText_Observe_MapValuedFormat(t *testing.T) {
	link := func(href string) Attributes { return Attributes{"link": map[string]any{"href": href}} }
	comments := Attributes{"comments": []any{"c1", "c2"}}

	for _, tc := range []struct {
		name   string
		xml    bool // the text is a YXmlText in the root fragment "x"
		format Attributes
		edit   func(txn *Transaction, txt *YText)
		want   []Delta
	}{
		{
			name:   "insert inside the formatted run",
			format: link("https://a.example"),
			edit:   func(txn *Transaction, txt *YText) { txt.Insert(txn, 5, "!", nil) },
			want: []Delta{
				{Op: DeltaOpRetain, Retain: 5},
				{Op: DeltaOpInsert, Insert: "!", Attributes: link("https://a.example")},
			},
		},
		{
			name:   "delete inside the formatted run",
			format: link("https://a.example"),
			edit:   func(txn *Transaction, txt *YText) { txt.Delete(txn, 1, 2) },
			want: []Delta{
				{Op: DeltaOpRetain, Retain: 1},
				{Op: DeltaOpDelete, Delete: 2},
			},
		},
		{
			name:   "format with another map value",
			format: link("https://a.example"),
			edit:   func(txn *Transaction, txt *YText) { txt.Format(txn, 0, 5, link("https://b.example")) },
			want: []Delta{
				{Op: DeltaOpRetain, Retain: 5, Attributes: link("https://b.example")},
			},
		},
		{
			name:   "replace the map value with nil in part of the run",
			format: link("https://a.example"),
			edit:   func(txn *Transaction, txt *YText) { txt.Format(txn, 1, 2, Attributes{"link": nil}) },
			want: []Delta{
				{Op: DeltaOpRetain, Retain: 1},
				{Op: DeltaOpRetain, Retain: 2, Attributes: Attributes{"link": nil}},
			},
		},
		{
			name:   "insert inside a slice-valued run",
			format: comments,
			edit:   func(txn *Transaction, txt *YText) { txt.Insert(txn, 5, "!", nil) },
			want: []Delta{
				{Op: DeltaOpRetain, Retain: 5},
				{Op: DeltaOpInsert, Insert: "!", Attributes: comments},
			},
		},
		{
			name:   "insert inside the formatted run of a YXmlText",
			xml:    true,
			format: link("https://a.example"),
			edit:   func(txn *Transaction, txt *YText) { txt.Insert(txn, 5, "!", nil) },
			want: []Delta{
				{Op: DeltaOpRetain, Retain: 5},
				{Op: DeltaOpInsert, Insert: "!", Attributes: link("https://a.example")},
			},
		},
	} {
		for _, remote := range []bool{false, true} {
			name := tc.name + "/local"
			if remote {
				name = tc.name + "/remote"
			}
			t.Run(name, func(t *testing.T) {
				writer := newTestDoc(1)
				var wtxt *YText
				writer.Transact(func(txn *Transaction) {
					if tc.xml {
						x := NewYXmlText()
						txn.GetXmlFragment("x").InsertText(txn, 0, x)
						wtxt = &x.YText
					} else {
						wtxt = txn.GetText("t")
					}
					wtxt.Insert(txn, 0, "hello", tc.format)
				})

				doc, txt := writer, wtxt
				var update []byte
				if remote {
					doc = newTestDoc(2)
					require.NoError(t, ApplyUpdateV1(doc, EncodeStateAsUpdateV1(writer, nil), nil))
					txt = doc.GetText("t")
					if tc.xml {
						txt = &doc.GetXmlFragment("x").Children()[0].(*YXmlText).YText
					}
					writer.OnUpdate(func(u []byte, _ any) { update = u })
				}
				var got []Delta
				txt.Observe(func(e YTextEvent) { got = e.Delta })

				var panicked any
				func() {
					defer func() { panicked = recover() }()
					writer.Transact(func(txn *Transaction) { tc.edit(txn, wtxt) })
					if remote {
						require.NoError(t, ApplyUpdateV1(doc, update, nil))
					}
				}()
				require.Nil(t, panicked, "the edit panicked")
				assert.Equal(t, tc.want, got)
				assert.Equal(t, wtxt.ToDelta(), txt.ToDelta())
			})
		}
	}
}

// panicOnFire is a shared type whose observer events cannot be built.
type panicOnFire struct{ abstractType }

func newPanicOnFire(doc *Doc) *panicOnFire {
	p := &panicOnFire{}
	p.doc = doc
	p.owner = p
	return p
}

func (p *panicOnFire) baseType() *abstractType { return &p.abstractType }
func (p *panicOnFire) prepareFire(*Transaction, map[string]struct{}) func() {
	panic("prepareFire failed")
}

// transactPanic runs fn in a transaction on doc and returns the value the
// transaction panicked with, or nil.
func transactPanic(doc *Doc, fn func(*Transaction)) (panicked any) {
	defer func() { panicked = recover() }()
	doc.Transact(fn)
	return nil
}

// A panic while a committed transaction's observer events are built, under
// the document lock, reaches the caller with the lock released, as a panic in
// the Transact callback does.
func TestUnit_Transact_PanicBuildingObserverEventsReleasesLock(t *testing.T) {
	doc := newTestDoc(1)
	bad := newPanicOnFire(doc)
	m := doc.GetMap("m")

	panicked := transactPanic(doc, func(txn *Transaction) {
		m.Set(txn, "k", "v")
		txn.addChanged(&bad.abstractType, "")
	})
	require.Equal(t, "prepareFire failed", panicked)

	locked := !doc.mu.TryLock()
	if !locked {
		doc.mu.Unlock()
	}
	assert.False(t, locked, "the document lock is still held after the panic")

	done := make(chan struct{})
	go func() {
		doc.Transact(func(txn *Transaction) { m.Set(txn, "k2", "w") })
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a second Transact still waits for the lock after the panic")
	}
	v, ok := m.Get("k")
	assert.True(t, ok)
	assert.Equal(t, "v", v)
	v, ok = m.Get("k2")
	assert.True(t, ok)
	assert.Equal(t, "w", v)
}

// A type whose observer event cannot be built skips only its own observers:
// the rest of the transaction's observers fire before the panic reaches the
// caller, so a committed edit is still announced.
func TestUnit_Transact_PanicBuildingOneTypesEventFiresTheOtherObservers(t *testing.T) {
	doc := newTestDoc(1)
	bad := newPanicOnFire(doc)
	m := doc.GetMap("m")

	var mapEvents, deepEvents, afterTxns int
	var update []byte
	var subdocs SubdocsEvent
	m.Observe(func(YMapEvent) { mapEvents++ })
	m.ObserveDeep(func(*Transaction) { deepEvents++ })
	doc.OnUpdate(func(u []byte, _ any) { update = u })
	doc.OnAfterTransaction(func(*Transaction) { afterTxns++ })
	doc.OnSubdocs(func(e SubdocsEvent) { subdocs = e })

	panicked := transactPanic(doc, func(txn *Transaction) {
		m.Set(txn, "k", "v")
		m.Set(txn, "sub", New(WithGUID("child")))
		txn.addChanged(&bad.abstractType, "")
	})
	require.Equal(t, "prepareFire failed", panicked)

	assert.Equal(t, 1, mapEvents, "the map's observer")
	assert.Equal(t, 1, deepEvents, "the map's deep observer")
	assert.Equal(t, 1, afterTxns, "OnAfterTransaction")
	assert.Len(t, subdocs.Added, 1, "OnSubdocs")
	assert.Equal(t, []string{"child"}, doc.GetSubdocGUIDs(), "the subdoc registry")
	require.NotEmpty(t, update, "OnUpdate")
	replica := newTestDoc(2)
	require.NoError(t, ApplyUpdateV1(replica, update, nil))
	v, _ := replica.GetMap("m").Get("k")
	assert.Equal(t, "v", v, "the update OnUpdate received")
}

// A remote text whose event cannot be built takes no part in the format
// cleanup, as a text whose own observer throws takes none in Yjs.
func TestUnit_Transact_PanicBuildingTextEventSkipsItsFormatCleanup(t *testing.T) {
	for _, alsoObserveT2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "only t1 observed", true: "t2 observed too"}[alsoObserveT2], func(t *testing.T) {
			a, b := newTestDoc(1), newTestDoc(2)
			a.Transact(func(txn *Transaction) {
				txn.GetText("t1").Insert(txn, 0, "abc", nil)
				txn.GetText("t2").Insert(txn, 0, "abc", nil)
			})
			syncText(t, a, b, nil)
			b.Transact(func(txn *Transaction) { txn.GetText("t1").Format(txn, 2, 1, Attributes{"bold": true}) })
			a.Transact(func(txn *Transaction) {
				txn.GetText("t1").Delete(txn, 0, 3)
				txn.GetText("t2").Delete(txn, 0, 1)
			})
			var origins []any
			b.OnUpdate(func(_ []byte, o any) { origins = append(origins, o) })
			t1 := b.GetText("t1")
			t1.Observe(func(YTextEvent) {})
			if alsoObserveT2 {
				b.GetText("t2").Observe(func(YTextEvent) {})
			}
			textFireTestHook = func(txt *YText, txn *Transaction) {
				if txt == t1 && !txn.Local {
					panic("build")
				}
			}
			defer func() { textFireTestHook = nil }()

			assert.Equal(t, "build", recoverPanic(func() { syncText(t, a, b, "remote") }))
			assert.Equal(t, []any{"remote"}, origins, "no cleanup transaction runs")
			assert.Equal(t, []string{"bold=true", "bold=null"}, liveItems(t, t1), "the markers stay")
		})
	}
}

// A panic building an event in the format cleanup's own transaction reaches
// the caller after the cleanup's update is emitted.
func TestUnit_Transact_PanicBuildingCleanupEventReachesCaller(t *testing.T) {
	a, b := newTestDoc(1), newTestDoc(2)
	a.Transact(func(txn *Transaction) { txn.GetText("t1").Insert(txn, 0, "abc", nil) })
	syncText(t, a, b, nil)
	b.Transact(func(txn *Transaction) { txn.GetText("t1").Format(txn, 2, 1, Attributes{"bold": true}) })
	a.Transact(func(txn *Transaction) { txn.GetText("t1").Delete(txn, 0, 3) })
	var origins []any
	b.OnUpdate(func(_ []byte, o any) { origins = append(origins, o) })
	t1 := b.GetText("t1")
	t1.Observe(func(YTextEvent) {})
	textFireTestHook = func(_ *YText, txn *Transaction) {
		if txn.Local {
			panic("cleanup build")
		}
	}
	defer func() { textFireTestHook = nil }()

	got := recoverPanic(func() { syncText(t, a, b, "remote") })
	textFireTestHook = nil
	assert.Equal(t, "cleanup build", got)
	assert.Equal(t, []any{"remote", nil}, origins, "the cleanup's update is still emitted")
	assert.Equal(t, []string{"bold=null"}, liveItems(t, t1))
	require.True(t, b.mu.TryLock(), "d.mu is released")
	b.mu.Unlock()
}

// When two types' events cannot be built, the last panic reaches the caller,
// as the last throw does in lib0's callAll.
func TestUnit_Transact_PanicBuildingTwoEventsLastWins(t *testing.T) {
	doc := newTestDoc(1)
	t1, t2 := doc.GetText("t1"), doc.GetText("t2")
	t1.Observe(func(YTextEvent) {})
	t2.Observe(func(YTextEvent) {})
	textFireTestHook = func(txt *YText, _ *Transaction) {
		if txt == t1 {
			panic("t1")
		}
		panic("t2")
	}
	defer func() { textFireTestHook = nil }()

	got := recoverPanic(func() {
		doc.Transact(func(txn *Transaction) {
			t1.Insert(txn, 0, "a", nil)
			t2.Insert(txn, 0, "b", nil)
		})
	})
	assert.Equal(t, "t2", got)
}
