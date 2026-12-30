package websocket_test

import (
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/encoding"
	ygws "github.com/reearth/ygo/provider/websocket"
	ygsync "github.com/reearth/ygo/sync"
)

// A SyncStep1 under SyncReply (tag 4) is answered as @hocuspocus/server
// answers it, with a SyncStep2 to its sender, and reaches no other peer: each
// would answer it with its own document.
func TestInteg_Hocuspocus_SyncReply_Step1IsAnsweredToItsSenderAlone(t *testing.T) {
	empty := ygsync.EncodeSyncStep1(crdt.New())
	overlong := append([]byte{ygsync.MsgSyncStep1 | 0x80, 0x00}, empty[1:]...)
	unreadable := []byte{ygsync.MsgSyncStep1, 1, 0x80} // a truncated state vector

	for _, tc := range []struct {
		name     string
		framed   bool
		readOnly bool
		step1    []byte
		answered bool
	}{
		{"plain framing", false, false, empty, true},
		{"plain framing, read-only", false, true, empty, true},
		{"Hocuspocus framing", true, false, empty, true},
		{"Hocuspocus framing, read-only", true, true, empty, true},
		{"overlong sub-type", false, false, overlong, true},
		{"unreadable state vector", false, false, unreadable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const room = "room"
			_, ts := hocuspocusServer(t, func(srv *ygws.Server) {
				srv.HocuspocusFraming = tc.framed
				srv.Authorize = readOnlyByHeader
			})
			send := func(conn *gws.Conn, tag uint64, body []byte) {
				t.Helper()
				if tc.framed {
					hpSend(t, conn, room, tag, body)
					return
				}
				require.NoError(t, conn.WriteMessage(gws.BinaryMessage, encoding.EncodeBytes(func(enc *encoding.Encoder) {
					enc.WriteVarUint(tag)
					enc.WriteRaw(body)
				})))
			}
			read := func(conn *gws.Conn) (uint64, []byte) {
				t.Helper()
				if tc.framed {
					tag, body, err := hpRead(conn, room, 2*time.Second)
					require.NoError(t, err)
					return tag, body
				}
				return readOne(t, conn, 2*time.Second)
			}
			// beforePong returns the sync messages conn receives before the
			// answer to a Ping sent now.
			beforePong := func(conn *gws.Conn) (msgs [][]byte) {
				t.Helper()
				send(conn, tagPing, nil)
				for {
					switch tag, body := read(conn); tag {
					case tagPong:
						return msgs
					case tagSync, tagSyncReply:
						msgs = append(msgs, body)
					}
				}
			}

			other := dialReadOnly(t, ts, room, false)
			send(other, tagSync, ygsync.EncodeUpdate(makeUpdate(t, "hello")))
			beforePong(other)
			sender := dialReadOnly(t, ts, room, tc.readOnly)
			beforePong(sender)

			send(sender, tagSyncReply, tc.step1)

			got := beforePong(sender)
			assert.Empty(t, beforePong(other), "the other peer received the SyncStep1")
			if !tc.answered {
				assert.Empty(t, got)
				return
			}
			require.Len(t, got, 1, "one answer, and no SyncStep1 back")
			sub, _, err := ygsync.ReadSyncMessage(got[0])
			require.NoError(t, err)
			require.Equal(t, ygsync.MsgSyncStep2, sub)
			doc := crdt.New()
			_, err = ygsync.ApplySyncMessage(doc, got[0], nil)
			require.NoError(t, err)
			assert.Equal(t, "hello", doc.GetText("t").ToString())
		})
	}
}
