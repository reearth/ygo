package crdt

import (
	"fmt"
	"testing"
)

func BenchmarkMapNewKeysAfterDifferentClient(b *testing.B) {
	base := New(WithClientID(1))
	m := base.GetMap("map")
	base.Transact(func(txn *Transaction) {
		for i := 0; i < 50000; i++ {
			m.Set(txn, fmt.Sprint(i), true)
		}
	})
	update := EncodeStateAsUpdateV1(base, nil)
	base.Destroy()
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		b.StopTimer()
		d := New(WithClientID(2))
		if err := ApplyUpdateV1(d, update, nil); err != nil {
			b.Fatal(err)
		}
		m := d.GetMap("map")
		b.StartTimer()
		d.Transact(func(txn *Transaction) {
			for i := 0; i < 1000; i++ {
				m.Set(txn, fmt.Sprintf("new-%d", i), true)
			}
		})
		b.StopTimer()
		d.Destroy()
	}
}

// BenchmarkMapOverwriteKeys applies a remote update that overwrites 1,000 keys
// of a 10,000-key map: alone, with an observer on the map, and after another
// client overwrote the same keys.
func BenchmarkMapOverwriteKeys(b *testing.B) {
	base := overwriteKeys(b, 1, nil, 10000, "base")
	first, second := overwriteKeys(b, 2, base, 1000, "a"), overwriteKeys(b, 3, base, 1000, "b")
	run := func(name string, observed bool, before [][]byte, update []byte) {
		b.Run(name, func(b *testing.B) {
			for iteration := 0; iteration < b.N; iteration++ {
				b.StopTimer()
				d := New(WithClientID(4))
				for _, u := range before {
					if err := ApplyUpdateV1(d, u, nil); err != nil {
						b.Fatal(err)
					}
				}
				if observed {
					d.GetMap("map").Observe(func(YMapEvent) {})
				}
				b.StartTimer()
				if err := ApplyUpdateV1(d, update, nil); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				d.Destroy()
			}
		})
	}
	run("plain", false, [][]byte{base}, first)
	run("observed", true, [][]byte{base}, first)
	run("concurrent", false, [][]byte{base, first}, second)
}
