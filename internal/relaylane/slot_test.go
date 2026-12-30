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
