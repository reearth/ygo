package crdt_test

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/reearth/ygo/crdt"
)

// dispatchList is one observer list: subscribe adds a callback to it and fire
// commits one transaction that calls every callback on it once.
type dispatchList struct {
	name string
	open func() (subscribe func(fn func()) func(), fire func())
}

func dispatchLists() []dispatchList {
	arr := func(doc *crdt.Doc) (*crdt.YArray, func()) {
		a := doc.GetArray("a")
		return a, func() { doc.Transact(func(txn *crdt.Transaction) { a.Push(txn, []any{1}) }) }
	}
	return []dispatchList{
		{"Doc.OnUpdate", func() (func(func()) func(), func()) {
			doc := crdt.New()
			_, fire := arr(doc)
			return func(fn func()) func() { return doc.OnUpdate(func([]byte, any) { fn() }) }, fire
		}},
		{"Doc.OnCommit", func() (func(func()) func(), func()) {
			doc := crdt.New()
			_, fire := arr(doc)
			return func(fn func()) func() { return doc.OnCommit(func(crdt.CommittedUpdate) { fn() }) }, fire
		}},
		{"Doc.OnAfterTransaction", func() (func(func()) func(), func()) {
			doc := crdt.New()
			_, fire := arr(doc)
			return func(fn func()) func() { return doc.OnAfterTransaction(func(*crdt.Transaction) { fn() }) }, fire
		}},
		{"Doc.OnSubdocs", func() (func(func()) func(), func()) {
			doc := crdt.New()
			m := doc.GetMap("m")
			return func(fn func()) func() { return doc.OnSubdocs(func(crdt.SubdocsEvent) { fn() }) },
				func() { doc.Transact(func(txn *crdt.Transaction) { m.Set(txn, "k", crdt.New()) }) }
		}},
		{"YArray.Observe", func() (func(func()) func(), func()) {
			a, fire := arr(crdt.New())
			return func(fn func()) func() { return a.Observe(func(crdt.YArrayEvent) { fn() }) }, fire
		}},
		{"YArray.ObserveDeep", func() (func(func()) func(), func()) {
			a, fire := arr(crdt.New())
			return func(fn func()) func() { return a.ObserveDeep(func(*crdt.Transaction) { fn() }) }, fire
		}},
		{"YMap.Observe", func() (func(func()) func(), func()) {
			doc := crdt.New()
			m := doc.GetMap("m")
			return func(fn func()) func() { return m.Observe(func(crdt.YMapEvent) { fn() }) },
				func() { doc.Transact(func(txn *crdt.Transaction) { m.Set(txn, "k", 1) }) }
		}},
		{"YText.Observe", func() (func(func()) func(), func()) {
			doc := crdt.New()
			text := doc.GetText("t")
			return func(fn func()) func() { return text.Observe(func(crdt.YTextEvent) { fn() }) },
				func() { doc.Transact(func(txn *crdt.Transaction) { text.Insert(txn, 0, "x", nil) }) }
		}},
		{"YXmlFragment.Observe", func() (func(func()) func(), func()) {
			doc := crdt.New()
			f := doc.GetXmlFragment("x")
			return func(fn func()) func() { return f.Observe(func(crdt.YXmlEvent) { fn() }) },
				func() { doc.Transact(func(txn *crdt.Transaction) { f.Insert(txn, 0, crdt.NewYXmlText()) }) }
		}},
		{"YXmlElement.Observe", func() (func(func()) func(), func()) {
			doc := crdt.New()
			f, e := doc.GetXmlFragment("x"), crdt.NewYXmlElement("p")
			doc.Transact(func(txn *crdt.Transaction) { f.Insert(txn, 0, e) })
			return func(fn func()) func() { return e.Observe(func(crdt.YXmlEvent) { fn() }) },
				func() { doc.Transact(func(txn *crdt.Transaction) { e.SetAttribute(txn, "k", "v") }) }
		}},
	}
}

// A callback may unsubscribe itself or another callback of its list: the
// commit under way still calls each callback once, and the next one calls
// those that stayed.
func TestUnit_Unsubscribe_InsideACallback(t *testing.T) {
	for _, l := range dispatchLists() {
		for _, targets := range [][]int{{0}, {2}, {4}, {0, 1, 2, 3, 4}} {
			t.Run(fmt.Sprintf("%s/%v", l.name, targets), func(t *testing.T) {
				subscribe, fire := l.open()
				var calls [5]int
				var off [5]func()
				for i := range off {
					off[i] = subscribe(func() {
						calls[i]++
						if i == 2 {
							for _, target := range targets {
								off[target]()
							}
						}
					})
				}
				fire()
				if calls != [5]int{1, 1, 1, 1, 1} {
					t.Fatalf("calls in the commit that unsubscribes: %v, want one each", calls)
				}
				fire()
				for i, n := range calls {
					want := 2
					if slices.Contains(targets, i) {
						want = 1
					}
					if n != want {
						t.Errorf("callback %d ran %d times, want %d", i, n, want)
					}
				}
			})
		}
	}
}

// Unsubscribing from another goroutine while commits fire neither races nor
// loses a call to a callback that stays.
func TestUnit_Unsubscribe_WhileCommitsFire(t *testing.T) {
	const commits = 200
	for _, l := range dispatchLists() {
		t.Run(l.name, func(t *testing.T) {
			subscribe, fire := l.open()
			churn := func() []func() {
				offs := make([]func(), 4)
				for i := range offs {
					offs[i] = subscribe(func() {})
				}
				return offs
			}
			first := churn()
			kept := 0
			subscribe(func() { kept++ })
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for offs := first; len(offs) > 0; offs = offs[1:] {
					offs[0]()
				}
				for range commits {
					for _, off := range churn() {
						off()
					}
				}
			}()
			for range commits {
				fire()
			}
			wg.Wait()
			if kept != commits {
				t.Errorf("the callback that stays ran %d times, want %d", kept, commits)
			}
		})
	}
}
