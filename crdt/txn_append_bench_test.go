package crdt

import (
	"fmt"
	"testing"
)

// BenchmarkTxnAppend appends items one at a time inside a single transaction,
// so none of them merge until it commits. ns/op grows in line with n.
func BenchmarkTxnAppend(b *testing.B) {
	for _, n := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("text/n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				doc := New(WithClientID(1))
				txt := doc.GetText("t")
				doc.Transact(func(txn *Transaction) {
					for j := 0; j < n; j++ {
						txt.Insert(txn, txt.Len(), "a", nil)
					}
				})
			}
		})
		b.Run(fmt.Sprintf("xml/n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				doc := New(WithClientID(1))
				frag := doc.GetXmlFragment("x")
				doc.Transact(func(txn *Transaction) {
					for j := 0; j < n; j++ {
						frag.InsertElement(txn, frag.Len(), NewYXmlElement("p"))
					}
				})
			}
		})
		b.Run(fmt.Sprintf("array/n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				doc := New(WithClientID(1))
				arr := doc.GetArray("a")
				doc.Transact(func(txn *Transaction) {
					for j := 0; j < n; j++ {
						arr.Insert(txn, arr.Len(), []any{j})
					}
				})
			}
		})
	}
}
