package crdt

import (
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ToXML renders one state of the document: called while a transaction is open,
// it waits for the commit and shows every edit of it.
func TestUnit_ToXML_RendersOneState(t *testing.T) {
	for _, c := range []struct {
		name string
		read func(frag *YXmlFragment, div *YXmlElement) string
	}{
		{"fragment", func(frag *YXmlFragment, _ *YXmlElement) string { return frag.ToXML() }},
		{"element", func(_ *YXmlFragment, div *YXmlElement) string { return div.ToXML() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := New()
			frag := doc.GetXmlFragment("x")
			div, p := NewYXmlElement("div"), NewYXmlElement("p")
			doc.Transact(func(txn *Transaction) {
				frag.Insert(txn, 0, div)
				div.Insert(txn, 0, p)
			})

			got := make(chan string, 1)
			doc.Transact(func(txn *Transaction) {
				div.SetAttribute(txn, "v", "1")
				go func() { got <- c.read(frag, div) }()
				for deadline := time.Now().Add(10 * time.Second); !waitsForReadLock("ToXML("); runtime.Gosched() {
					if len(got) > 0 {
						t.Error("rendered inside an open transaction")
						break
					}
					if time.Now().After(deadline) {
						t.Error("ToXML neither returned nor waited for the lock")
						break
					}
				}
				p.SetAttribute(txn, "v", "1")
			})
			require.Equal(t, `<div v="1"><p v="1"></p></div>`, <-got)
		})
	}
}

// waitsForReadLock reports whether a goroutine with fn on its stack is blocked
// on an RWMutex's read lock.
func waitsForReadLock(fn string) bool {
	buf := make([]byte, 1<<20)
	for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if state, _, _ := strings.Cut(g, "\n"); strings.Contains(state, "RWMutex.RLock") && strings.Contains(g, fn) {
			return true
		}
	}
	return false
}

// ToXML beside edits to children and attributes is free of data races; without
// the lock the runtime can end the process over the attribute map.
func TestUnit_ToXML_BesideEdits(t *testing.T) {
	doc := New()
	frag := doc.GetXmlFragment("x")
	div := NewYXmlElement("div")
	doc.Transact(func(txn *Transaction) { frag.Insert(txn, 0, div) })

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 200 {
			doc.Transact(func(txn *Transaction) {
				div.SetAttribute(txn, "k"+strconv.Itoa(i), "v")
				div.Insert(txn, 0, NewYXmlElement("p"), NewYXmlText())
				div.Delete(txn, 1, 1)
			})
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			_ = frag.ToXML()
			_ = div.ToXML()
		}
	}()
	wg.Wait()
}
