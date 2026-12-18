package websocket_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/awareness"
	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/encoding"
	ygws "github.com/reearth/ygo/provider/websocket"
)

// sendMarker sends a BroadcastStateless (tag 6) frame carrying text, which
// the server relays to the room's other peers as a Stateless (tag 5) frame.
// The server handles one connection's frames in order, so a marker that
// reaches another peer first shows that nothing its sender sent before it
// was relayed.
func sendMarker(t *testing.T, conn *gws.Conn, text string) {
	t.Helper()
	enc := encoding.NewEncoder()
	enc.WriteVarUint(6) // msgBroadcastStateless
	enc.WriteVarString(text)
	require.NoError(t, conn.WriteMessage(gws.BinaryMessage, enc.Bytes()))
}

// readMarker requires conn's next frame to be the relay of the marker text.
func readMarker(t *testing.T, conn *gws.Conn, text, msg string) {
	t.Helper()
	outerType, payload := readOne(t, conn, 2*time.Second)
	require.Equal(t, uint64(5), outerType, msg) // msgStateless
	got, err := encoding.NewDecoder(payload).ReadVarString()
	require.NoError(t, err)
	require.Equal(t, text, got, msg)
}

// nextAwarenessStates requires conn's next frame to be an awareness update and
// returns the client states it sets on an empty awareness.
func nextAwarenessStates(t *testing.T, conn *gws.Conn) map[uint64]awareness.ClientState {
	t.Helper()
	outerType, payload := readOne(t, conn, 2*time.Second)
	require.Equal(t, uint64(1), outerType, "expected an awareness frame") // msgAwareness
	received := awareness.New(99)
	require.NoError(t, received.ApplyUpdate(payload, nil))
	return received.GetStates()
}

// Two read-only peers of one room, as two viewers. With
// ConnectionConfig.AwarenessWhileReadOnly, each viewer's awareness is applied
// and relayed as a read-write peer's is: it comes back to the viewer, reaches
// the other viewer and the room, and its removal reaches the other viewer when
// the viewer leaves; the viewer's document update is still dropped and
// relayed to nobody. Without it, the awareness gets the empty response and
// reaches nobody, as before.
func TestInteg_AwarenessWhileReadOnly_PlainFraming(t *testing.T) {
	for _, tc := range []struct {
		name  string
		share bool
	}{
		{name: "AwarenessWhileReadOnly", share: true},
		{name: "ReadOnly alone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := ygws.NewServer()
			srv.Authorize = func(*http.Request) (ygws.ConnectionConfig, bool) {
				return ygws.ConnectionConfig{ReadOnly: true, AwarenessWhileReadOnly: tc.share}, true
			}
			ts := httptest.NewServer(srv)
			defer ts.Close()

			viewer := dial(t, ts, "room")
			drainHandshake(t, viewer, crdt.New())
			other := dial(t, ts, "room")
			drainHandshake(t, other, crdt.New())
			otherAwareness := awareness.New(98)

			const viewerClient = uint64(7777)
			sendAwareness(t, viewer, makeAwareness(viewerClient))

			echo := nextAwarenessStates(t, viewer)
			roomAwareness, ok := srv.GetAwareness("room")
			require.True(t, ok)
			if !tc.share {
				assert.Empty(t, echo, "a read-only peer's awareness gets an empty response")
				sendMarker(t, viewer, "after-awareness")
				readMarker(t, other, "after-awareness", "a read-only peer's awareness must not reach another peer")
				_, present := roomAwareness.GetStates()[viewerClient]
				assert.False(t, present, "a read-only peer's awareness must not be recorded in the room")
				return
			}

			_, echoed := echo[viewerClient]
			assert.True(t, echoed, "the viewer's awareness comes back to it, as a read-write peer's does")
			outerType, payload := readOne(t, other, 2*time.Second)
			require.Equal(t, uint64(1), outerType, "the viewer's awareness reaches the other peer")
			require.NoError(t, otherAwareness.ApplyUpdate(payload, nil))
			_, relayed := otherAwareness.GetStates()[viewerClient]
			require.True(t, relayed, "the viewer's awareness reaches the other peer")
			_, present := roomAwareness.GetStates()[viewerClient]
			assert.True(t, present, "the viewer's awareness is recorded in the room")

			// And the other way: the other viewer's awareness reaches this one.
			const otherClient = uint64(8888)
			sendAwareness(t, other, makeAwareness(otherClient))
			_, otherEchoed := nextAwarenessStates(t, other)[otherClient]
			assert.True(t, otherEchoed, "the other viewer's awareness comes back to it")
			_, seen := nextAwarenessStates(t, viewer)[otherClient]
			require.True(t, seen, "the other viewer's awareness reaches the viewer")

			// The viewer's document update is still dropped and relayed to nobody.
			sendUpdate(t, viewer, makeUpdate(t, "hello"))
			sendMarker(t, viewer, "after-update")
			readMarker(t, other, "after-update", "a read-only peer's update must not reach another peer")
			doc := srv.GetDoc("room")
			require.NotNil(t, doc)
			assert.Empty(t, doc.GetText("t").ToString(), "a read-only peer's update must not change the room")

			// The viewer owns its client as a read-write peer does: leaving
			// removes it for the other peer.
			require.NoError(t, viewer.Close())
			outerType, payload = readOne(t, other, 2*time.Second)
			require.Equal(t, uint64(1), outerType, "the viewer's leaving removes its awareness")
			require.NoError(t, otherAwareness.ApplyUpdate(payload, nil))
			_, stillThere := otherAwareness.GetStates()[viewerClient]
			assert.False(t, stillThere, "the viewer's awareness is removed when it leaves")
		})
	}
}
