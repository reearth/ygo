package relaylane

import (
	"testing"

	"github.com/reearth/ygo/cluster"
)

// A lane lives as long as its room, so a drained one holds no payload.
func TestTakeSync_ADrainedLaneHoldsNoPayload(t *testing.T) {
	for _, n := range []int{1, 3} {
		l := New(4)
		for range n {
			l.Push(cluster.KindSync, []byte{0, 0})
		}
		if _, ok := l.TakeSync(); !ok {
			t.Fatal("no payload taken")
		}
		if len(l.syncQ) != 0 {
			t.Fatalf("%d payloads still queued", len(l.syncQ))
		}
		for i, b := range l.syncQ[:cap(l.syncQ)] {
			if b != nil {
				t.Errorf("after taking %d: slot %d still holds a payload", n, i)
			}
		}
	}
}

// An entry that leaves alone, because the backlog does not merge, frees its slot.
func TestLane_AFailedMergeLeavesNoSlotBehind(t *testing.T) {
	bad := []byte{0xff}
	l := New(2)
	for range 4 {
		l.Push(cluster.KindSync, bad)
	}
	queued := l.syncQ
	l.TakeSync()
	if len(l.syncQ) != 3 || queued[0] != nil {
		t.Errorf("TakeSync: %d queued, slot 0 holds %v; want 3 and nil", len(l.syncQ), queued[0])
	}

	l = New(2)
	l.syncQ = [][]byte{bad, bad, bad, bad, bad}
	queued = l.syncQ
	l.collapseLocked()
	if len(l.syncQ) != 4 || queued[0] != nil {
		t.Errorf("collapse: %d queued, slot 0 holds %v; want 4 and nil", len(l.syncQ), queued[0])
	}
}
