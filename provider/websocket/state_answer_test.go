package websocket_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
	ygws "github.com/reearth/ygo/provider/websocket"
	ygsync "github.com/reearth/ygo/sync"
)

// Peers that ask at the same time, while others edit, each get an answer that
// holds everything sent before they asked.
func TestInteg_StateAnswer_ConcurrentJoinersGetEarlierEdits(t *testing.T) {
	const peers, rounds = 12, 4
	srv := ygws.NewServer()
	// Large enough that peers ask while an answer is encoded.
	srv.OnLoadDocument = func(_ context.Context, _ string, doc *crdt.Doc) error {
		text := doc.GetText("text")
		doc.Transact(func(txn *crdt.Transaction) { text.Insert(txn, 0, strings.Repeat("x", 2<<20), nil) })
		return nil
	}
	hs := httptest.NewServer(srv)
	defer hs.Close()
	conns := make([]*gws.Conn, peers)
	for i := range conns {
		conns[i] = dial(t, hs, "room")
		drainHandshake(t, conns[i], crdt.New())
	}
	empty := ygsync.EncodeSyncStep1(crdt.New())
	for round := range rounds {
		key := func(i int) string { return fmt.Sprintf("%d-%d", round, i) }
		for i, conn := range conns {
			edit := crdt.New()
			m := edit.GetMap("m")
			edit.Transact(func(txn *crdt.Transaction) { m.Set(txn, key(i), "x") })
			sendSync(t, conn, ygsync.EncodeUpdate(crdt.EncodeStateAsUpdateV1(edit, nil)))
			sendSync(t, conn, empty)
		}
		for i, conn := range conns {
			for {
				outer, payload := readOne(t, conn, 10*time.Second)
				if outer != 0 {
					continue
				}
				if sub, _, err := ygsync.ReadSyncMessage(payload); err != nil || sub != ygsync.MsgSyncStep2 {
					continue
				}
				answer := crdt.New()
				_, err := ygsync.ApplySyncMessage(answer, payload, nil)
				require.NoError(t, err)
				_, ok := answer.GetMap("m").Get(key(i))
				require.True(t, ok, "the answer misses an edit its peer sent before asking")
				break
			}
		}
	}
}
