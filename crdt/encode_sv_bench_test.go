package crdt

import (
	"fmt"
	"runtime"
	"testing"
)

// BenchmarkEncodeStateAsUpdate_OneEditBehind encodes the update for a peer
// that lacks only the last keystroke, on a text whose history holds the given
// number of separate deletions (2 items per deletion).
func BenchmarkEncodeStateAsUpdate_OneEditBehind(b *testing.B) {
	for _, deletions := range []int{0, 1_000, 10_000} {
		doc, txt := fragmentedText(deletions)
		sv := doc.StateVector()
		doc.Transact(func(txn *Transaction) { txt.Insert(txn, txt.Len(), "x", nil) })
		for _, enc := range []struct {
			name   string
			encode func(*Doc, StateVector) []byte
		}{{"V1", EncodeStateAsUpdateV1}, {"V2", EncodeStateAsUpdateV2}} {
			b.Run(fmt.Sprintf("deletions=%d/%s", deletions, enc.name), func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					_ = enc.encode(doc, sv)
				}
			})
		}
	}
}

// BenchmarkOnUpdate_KeystrokeOnFragmentedText types one character at a time
// at the start, with an OnUpdate observer registered, into a copy of a text
// whose history holds the given number of separate deletions. Typing at the
// start keeps the copy's cold search marker out of the measurement.
//
// Each copy takes keystrokesPerCopy keystrokes and is then replaced, with the
// timer stopped and a collection to keep its garbage out of the measurement.
// The copy grows by those characters but never gains deletions, which is what
// the cost under test would scale with. A copy per keystroke spent minutes per
// sample in untimed setup, and measured the first keystroke after a load,
// which carries one-off costs the steady state does not.
func BenchmarkOnUpdate_KeystrokeOnFragmentedText(b *testing.B) {
	const keystrokesPerCopy = 1000
	for _, deletions := range []int{0, 1_000, 10_000} {
		src, _ := fragmentedText(deletions)
		state := EncodeStateAsUpdateV1(src, nil)
		b.Run(fmt.Sprintf("deletions=%d", deletions), func(b *testing.B) {
			b.ReportAllocs()
			var (
				doc  *Doc
				txt  *YText
				left int
			)
			for range b.N {
				if left == 0 {
					b.StopTimer()
					doc = newTestDoc(1)
					if err := ApplyUpdateV1(doc, state, nil); err != nil {
						b.Fatal(err)
					}
					txt = doc.GetText("t")
					doc.OnUpdate(func([]byte, any) {})
					runtime.GC()
					left = keystrokesPerCopy
					b.StartTimer()
				}
				doc.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "x", nil) })
				left--
			}
		})
	}
}
