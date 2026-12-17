package websocket_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
	ygws "github.com/reearth/ygo/provider/websocket"
)

// A room loaded over the pending cap, whose document keeps its parked content
// out of its state, answers a joiner capped as the room is with a state it
// applies; with the setting off the joiner refuses it whole.
func TestInteg_ParkedOutOfState_ACappedJoinerSyncsARoomOverTheCap(t *testing.T) {
	const limit = 10
	for name, on := range map[string]bool{"on": true, "off": false} {
		t.Run(name, func(t *testing.T) {
			stored := crdt.New(crdt.WithClientID(1))
			text := stored.GetText("t")
			stored.Transact(func(txn *crdt.Transaction) { text.Insert(txn, 0, "hello", nil) })
			srv, ts := hocuspocusServer(t, func(srv *ygws.Server) {
				srv.MaxPendingItems = limit
				srv.OnLoadDocument = func(_ context.Context, _ string, doc *crdt.Doc) error {
					doc.SetParkedOutOfState(on)
					if err := crdt.ApplyUpdateV1(doc, crdt.EncodeStateAsUpdateV1(stored, nil), nil); err != nil {
						return err
					}
					return crdt.ApplyUpdateV1(doc, missingDeleteRanges(98, limit+5), nil)
				}
			})
			joiner := crdt.New(crdt.WithClientID(9), crdt.WithMaxPendingItems(limit))
			hpDial(t, ts, "room", false, joiner)
			require.Equal(t, limit+5, srv.GetDoc("room").PendingStats().DeleteRanges)

			want := ""
			if on {
				want = "hello"
			}
			assert.Equal(t, want, joiner.GetText("t").ToString(), "the joiner's text after the room's state answer")
			assert.Zero(t, joiner.PendingStats().DeleteRanges)
		})
	}
}
