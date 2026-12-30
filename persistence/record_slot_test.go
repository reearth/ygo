package persistence

import (
	"context"
	"testing"
)

// A rollback frees the updates it drops, whether PruneAfter deletes them or,
// after a crash, the next append does.
func TestUnit_MemoryPersistence_ARollbackKeepsNoDroppedUpdate(t *testing.T) {
	ctx := context.Background()
	for _, crash := range []bool{false, true} {
		m := NewMemoryPersistence()
		m.SetCrashAfterCheckpoint(func() bool { return crash })
		add := func() {
			if _, err := m.AppendUpdate(ctx, "room", []byte{0, 0}); err != nil {
				t.Fatal(err)
			}
		}
		for range 5 {
			add()
		}
		if err := m.PruneAfter(ctx, "room", 1, nil); err != nil {
			t.Fatal(err)
		}
		want := 1
		if crash {
			add()
			want = 2
		}
		recs := m.rooms["room"].records
		if len(recs) != want {
			t.Fatalf("crash %v: %d records, want %d", crash, len(recs), want)
		}
		for i, r := range recs[len(recs):cap(recs)] {
			if r.update != nil {
				t.Errorf("crash %v: slot %d still holds a dropped update", crash, len(recs)+i)
			}
		}
	}
}
