//go:build benchheavy

package crdt

import (
	"fmt"
	"math"
	"testing"
)

// These benchmarks rebuild their parked queue before every timed update. The
// update takes microseconds, so at the light tier's -benchtime=1s Go runs tens
// of thousands of rebuilds; at the heavy tier's -benchtime=10x it runs ten.

// BenchmarkPendingParkBatch times one update parking k structs of client 2
// between the s spans the queue holds for client 2 (out of order, each behind
// a gap): addCover's insertion.
func BenchmarkPendingParkBatch(b *testing.B) {
	item := func(clock uint64) *Item {
		return &Item{ID: ID{Client: 2, Clock: clock}, Origin: &ID{Client: 9, Clock: 0}, Content: NewContentDeleted(1)}
	}
	enc := func(items []*Item) []byte {
		return encodeStructStoreV1(map[ClientID][]*Item{2: items}, newDeleteSet(), nil)
	}
	for _, sk := range [][2]int{{1_000, 32}, {10_000, 9}, {10_000, 52}, {10_000, 53}, {10_000, 1_000}, {100_000, 2}, {100_000, 5}, {100_000, 6}, {100_000, 32}} {
		s, k := sk[0], sk[1]
		b.Run(fmt.Sprintf("spans=%d/batch=%d", s, k), func(b *testing.B) {
			var batch []*Item
			for i := 1; i <= k; i++ {
				batch = append(batch, item(uint64(4*i)))
			}
			u := enc(batch)
			fill := func() *Doc {
				doc := New(WithClientID(1), WithMaxPendingItems(math.MaxInt))
				for i := s; i > 0; i-- {
					if err := ApplyUpdateV1(doc, enc([]*Item{item(uint64(4*i + 2))}), nil); err != nil {
						b.Fatal(err)
					}
				}
				doc.store.pending.coverOf()
				return doc
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				doc := fill()
				b.StartTimer()
				if err := ApplyUpdateV1(doc, u, nil); err != nil {
					b.Fatal(err)
				}
				if got := doc.PendingStats().Items; got != s+k {
					b.Fatalf("%d parked, want %d", got, s+k)
				}
			}
		})
	}
}

// BenchmarkPendingParkGCBatch: the queue holds client 2's clocks [2, 2+2s) as
// alternating GC structs and items, so its span list is one span and its GC
// span list is s spans. One update then parks k GC copies of the item clocks:
// each joins two GC spans.
func BenchmarkPendingParkGCBatch(b *testing.B) {
	gc := func(clock uint64) *Item {
		return &Item{ID: ID{Client: 2, Clock: clock}, Content: NewContentDeleted(1), Deleted: true}
	}
	item := func(clock uint64) *Item {
		return &Item{ID: ID{Client: 2, Clock: clock}, Origin: &ID{Client: 9, Clock: 0}, Content: NewContentDeleted(1)}
	}
	enc := func(items []*Item) []byte {
		return encodeStructStoreV1(map[ClientID][]*Item{2: items}, newDeleteSet(), nil)
	}
	for _, s := range []int{10_000, 25_000} {
		k := s - 1
		b.Run(fmt.Sprintf("gcspans=%d/batch=%d", s, k), func(b *testing.B) {
			fill, batch := make([]*Item, 0, 2*s), make([]*Item, 0, k)
			for i := range s {
				fill = append(fill, gc(uint64(2+2*i)), item(uint64(3+2*i)))
			}
			for i := range k {
				batch = append(batch, gc(uint64(3+2*i)))
			}
			state, u := enc(fill), enc(batch)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				doc := New(WithClientID(1), WithMaxPendingItems(math.MaxInt))
				if err := ApplyUpdateV1(doc, state, nil); err != nil {
					b.Fatal(err)
				}
				c := doc.store.pending.coverOf()
				if len(c.spans[2].all()) != 1 || len(c.gc[2].all()) != s {
					b.Fatalf("spans %d, gc spans %d", len(c.spans[2].all()), len(c.gc[2].all()))
				}
				b.StartTimer()
				if err := ApplyUpdateV1(doc, u, nil); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				if got := doc.PendingStats().Items; got != 2*s+k {
					b.Fatalf("%d parked, want %d", got, 2*s+k)
				}
				b.StartTimer()
			}
		})
	}
}
