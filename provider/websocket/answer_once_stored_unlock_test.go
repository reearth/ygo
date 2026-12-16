package websocket_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/reearth/ygo/crdt"
	ygws "github.com/reearth/ygo/provider/websocket"
	ygsync "github.com/reearth/ygo/sync"
)

// A frame that commits nothing takes the verdict of every commit the room
// made before it was decided, also of a commit whose observers have not run
// yet: an observer registered before the server's, as an embedder registers
// them on load, runs first and may take its time, and the document is
// unlocked by then. Peer A's edit E commits; while an embedder observer of
// E's commit is held, peer B resends E, which the room already holds, so B's
// frame commits nothing. B must not be answered 1 before E's store, which
// cannot begin until E's observers have run. The control, with no observer
// held, has E's store begun before B's resend.
func TestInteg_AnswerOnceStored_AResendWaitsForACommitWhoseObserversHaveNotRun(t *testing.T) {
	for name, block := range map[string]bool{"observer delayed": true, "control: no delay": false} {
		t.Run(name, func(t *testing.T) {
			gate := newGatedStore()
			release := make(chan struct{})
			entered := make(chan struct{}, 1)
			var arm atomic.Bool
			_, ts := storeServer(t, storedGate{gate}, gate, func(srv *ygws.Server) {
				srv.AnswerOnceStored = true
				srv.OnLoadDocument = func(_ context.Context, _ string, doc *crdt.Doc) error {
					doc.OnUpdate(func([]byte, any) {
						if arm.CompareAndSwap(true, false) {
							entered <- struct{}{}
							<-release
						}
					})
					return nil
				}
			})
			aDoc := crdt.New(crdt.WithClientID(7))
			a := hpDial(t, ts, "room", false, aDoc)
			b := hpDial(t, ts, "room", false, crdt.New(crdt.WithClientID(9)))
			arm.Store(block)
			e := textUpdate(aDoc, "x")
			hpSend(t, a, "room", tagSync, ygsync.EncodeUpdate(e))
			if block {
				<-entered
			} else {
				gate.waitStore(t)
			}
			hpSend(t, b, "room", tagSync, ygsync.EncodeUpdate(e))
			early := syncStatuses(t, b, "room")
			if block {
				select {
				case <-gate.started:
					t.Fatal("E's store began while its observers were held")
				case <-time.After(200 * time.Millisecond):
				}
			}
			assert.NotContains(t, early, uint64(1),
				"the resend is not answered 1 before the store of the commit that put its content in the room")

			if block {
				close(release)
				gate.waitStore(t)
			}
			gate.release <- storeVerdict{stored: true}
			assert.Equal(t, []uint64{1}, statusesFor(t, b, 1), "the resend is answered 1 once E is stored")
		})
	}
}
