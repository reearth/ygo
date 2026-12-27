package websocket

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/awareness"
	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/encoding"
)

// nextHocuspocusFrame reads conn's next frame, checks that it names room, and
// returns its message type and a decoder over the rest of it.
func nextHocuspocusFrame(t *testing.T, conn *gws.Conn, room string) (uint64, *encoding.Decoder) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, data, err := conn.ReadMessage()
	_ = conn.SetReadDeadline(time.Time{})
	require.NoError(t, err)
	dec := encoding.NewDecoder(data)
	name, err := dec.ReadVarString()
	require.NoError(t, err)
	require.Equal(t, room, name)
	kind, err := dec.ReadVarUint()
	require.NoError(t, err)
	return kind, dec
}

// sendHocuspocusMarker sends a BroadcastStateless frame carrying text from
// conn. The server relays it to the room's other peers as Stateless and
// handles conn's frames in order, so a marker that reaches another peer
// first shows that nothing conn sent before it was relayed.
func sendHocuspocusMarker(t *testing.T, conn *gws.Conn, room, text string) {
	t.Helper()
	require.NoError(t, conn.WriteMessage(gws.BinaryMessage, encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarString(room)
		enc.WriteVarUint(msgBroadcastStateless)
		enc.WriteVarString(text)
	})))
}

// readHocuspocusMarker requires conn's next frame to be the relay of the
// marker text.
func readHocuspocusMarker(t *testing.T, conn *gws.Conn, room, text, msg string) {
	t.Helper()
	kind, dec := nextHocuspocusFrame(t, conn, room)
	require.Equal(t, msgStateless, kind, msg)
	got, err := dec.ReadVarString()
	require.NoError(t, err)
	require.Equal(t, text, got, msg)
}

// requireViewerCursor reads the awareness update left in dec and requires it
// to carry the state checkViewerAwareness sends.
func requireViewerCursor(t *testing.T, dec *encoding.Decoder, msg string) {
	t.Helper()
	update, err := dec.ReadVarBytes()
	require.NoError(t, err)
	received := awareness.New(99)
	require.NoError(t, received.ApplyUpdate(update, nil))
	state, found := received.GetStates()[42]
	require.True(t, found, msg)
	require.InEpsilon(t, float64(5), state.State["cursor"], 1e-9, msg)
}

// checkViewerAwareness sends a one-client awareness update from viewer, a
// read-only peer, and checks what viewer and other read next. With share
// (ConnectionConfig.AwarenessWhileReadOnly), the update's state reaches both,
// as a read-write peer's does. Without it, viewer gets the fixed empty
// response, and other reads the marker viewer sends after the update first.
func checkViewerAwareness(t *testing.T, viewer, other *gws.Conn, room string, share bool) {
	t.Helper()
	sender := awareness.New(42)
	sender.SetLocalState(map[string]any{"cursor": float64(5)})
	require.NoError(t, viewer.WriteMessage(gws.BinaryMessage, hocuspocusAwarenessFrame(room, sender)))

	kind, dec := nextHocuspocusFrame(t, viewer, room)
	require.Equal(t, msgAwareness, kind)
	if !share {
		require.Equal(t, readOnlyAwarenessResponse[1:], dec.RemainingBytes(),
			"a read-only peer's awareness gets the empty response")
		sendHocuspocusMarker(t, viewer, room, "after-awareness")
		readHocuspocusMarker(t, other, room, "after-awareness", "a read-only peer's awareness must not reach another peer")
		return
	}
	requireViewerCursor(t, dec, "the viewer's awareness comes back to it, as a read-write peer's does")
	kind, dec = nextHocuspocusFrame(t, other, room)
	require.Equal(t, msgAwareness, kind, "the viewer's awareness reaches the other peer")
	requireViewerCursor(t, dec, "the viewer's awareness reaches the other peer")
}

// sendHocuspocusSync sends a Sync frame carrying a y-protocols sync message of
// subType (1 SyncStep2, 2 Update) with update from conn, and returns the
// SyncStatus flag conn is answered with.
func sendHocuspocusSync(t *testing.T, conn *gws.Conn, room string, subType uint64, update []byte) uint64 {
	t.Helper()
	require.NoError(t, conn.WriteMessage(gws.BinaryMessage, encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarString(room)
		enc.WriteVarUint(msgSync)
		enc.WriteVarUint(subType)
		enc.WriteVarBytes(update)
	})))
	kind, dec := nextHocuspocusFrame(t, conn, room)
	require.Equal(t, msgSyncStatus, kind)
	flag, err := dec.ReadVarUint()
	require.NoError(t, err)
	return flag
}

// checkViewerSync sends an Update from viewer and checks how it is handled.
// For a read-only viewer, the Update is answered SyncStatus(0), reaches no
// other peer and leaves the room's document unchanged, and a SyncStep2 the
// room already holds is answered 1: what a read-only peer gets without
// AwarenessWhileReadOnly. For a read-write viewer, the Update is applied,
// answered 1 and relayed.
func checkViewerSync(t *testing.T, srv *Server, viewer, other *gws.Conn, room string, readOnly bool) {
	t.Helper()
	d := crdt.New()
	txt := d.GetText("t")
	d.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "hello", nil) })
	flag := sendHocuspocusSync(t, viewer, room, 2, crdt.EncodeStateAsUpdateV1(d, nil))
	doc := srv.GetDoc(room)
	require.NotNil(t, doc)
	if !readOnly {
		require.Equal(t, uint64(1), flag, "a read-write peer's Update is answered 1")
		kind, _ := nextHocuspocusFrame(t, other, room)
		require.Equal(t, msgSync, kind, "a read-write peer's Update reaches the other peer")
		require.Equal(t, "hello", doc.GetText("t").ToString(), "a read-write peer's Update changes the room")
		return
	}
	require.Equal(t, uint64(0), flag, "a read-only peer's Update is answered 0")
	sendHocuspocusMarker(t, viewer, room, "after-update")
	readHocuspocusMarker(t, other, room, "after-update", "a read-only peer's Update must not reach another peer")
	require.Empty(t, doc.GetText("t").ToString(), "a read-only peer's Update must not change the room")

	held := sendHocuspocusSync(t, viewer, room, 1, crdt.EncodeStateAsUpdateV1(crdt.New(), nil))
	require.Equal(t, uint64(1), held, "a read-only peer's SyncStep2 the room holds is answered 1")
}

// A read-only peer on a Hocuspocus-framed connection: with
// AwarenessWhileReadOnly its awareness is applied and relayed as a read-write
// peer's is, while its Update is still dropped and answered 0 and a SyncStep2
// the room holds is still answered 1; without it, the awareness gets the
// empty response and reaches nobody, as before.
func TestInteg_AwarenessWhileReadOnly_HocuspocusFraming(t *testing.T) {
	for _, tc := range []struct {
		name  string
		share bool
	}{
		{name: "AwarenessWhileReadOnly", share: true},
		{name: "ReadOnly alone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer()
			srv.HocuspocusFraming = true
			srv.Authorize = func(*http.Request) (ConnectionConfig, bool) {
				return ConnectionConfig{ReadOnly: true, AwarenessWhileReadOnly: tc.share}, true
			}
			ts := httptest.NewServer(srv)
			defer ts.Close()
			defer func() { _ = srv.Shutdown(context.Background()) }()

			room := "doc-room"
			viewer := dialRoomInternal(t, ts, room)
			drainHocuspocusHandshake(t, viewer, room)
			other := dialRoomInternal(t, ts, room)
			drainHocuspocusHandshake(t, other, room)

			checkViewerAwareness(t, viewer, other, room, tc.share)
			checkViewerSync(t, srv, viewer, other, room, true)
		})
	}
}

// The ConnectionConfig an in-band Auth hook returns replaces the one Authorize
// gave, AwarenessWhileReadOnly included: set by OnTokenAuth or
// OnTokenAuthContext it takes effect, a token answer without it clears the
// one Authorize set, and with ReadOnly off it changes nothing.
func TestInteg_AwarenessWhileReadOnly_TokenAuth(t *testing.T) {
	shared := ConnectionConfig{ReadOnly: true, AwarenessWhileReadOnly: true}
	for _, tc := range []struct {
		name      string
		authorize *ConnectionConfig
		token     ConnectionConfig
		context   bool
		readOnly  bool
		share     bool
	}{
		{name: "OnTokenAuth sets it", token: shared, readOnly: true, share: true},
		{name: "OnTokenAuthContext sets it", token: shared, context: true, readOnly: true, share: true},
		{name: "a token answer without it clears Authorize's", authorize: &shared, token: ConnectionConfig{ReadOnly: true}, readOnly: true},
		{name: "without ReadOnly it changes nothing", authorize: &shared, token: ConnectionConfig{AwarenessWhileReadOnly: true}, share: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer()
			srv.HocuspocusFraming = true
			if tc.authorize != nil {
				cfg := *tc.authorize
				srv.Authorize = func(*http.Request) (ConnectionConfig, bool) { return cfg, true }
			}
			if tc.context {
				srv.OnTokenAuthContext = func(context.Context, string, string) (ConnectionConfig, error) { return tc.token, nil }
			} else {
				srv.OnTokenAuth = func(string, string) (ConnectionConfig, error) { return tc.token, nil }
			}
			ts := httptest.NewServer(srv)
			defer ts.Close()
			defer func() { _ = srv.Shutdown(context.Background()) }()

			room := "doc-room"
			viewer := dialRoomInternal(t, ts, room)
			drainHocuspocusHandshake(t, viewer, room)
			other := dialRoomInternal(t, ts, room)
			drainHocuspocusHandshake(t, other, room)

			require.NoError(t, viewer.WriteMessage(gws.BinaryMessage, encoding.EncodeBytes(func(enc *encoding.Encoder) {
				enc.WriteVarString(room)
				enc.WriteVarUint(msgAuth)
				enc.WriteVarUint(authTypeToken)
				enc.WriteVarString("token")
			})))
			kind, dec := nextHocuspocusFrame(t, viewer, room)
			require.Equal(t, msgAuth, kind)
			sub, err := dec.ReadVarUint()
			require.NoError(t, err)
			require.Equal(t, authTypeAuthenticated, sub)
			scope, err := dec.ReadVarString()
			require.NoError(t, err)
			wantScope := "read-write"
			if tc.readOnly {
				wantScope = "readonly"
			}
			require.Equal(t, wantScope, scope)

			checkViewerAwareness(t, viewer, other, room, tc.share)
			checkViewerSync(t, srv, viewer, other, room, tc.readOnly)
		})
	}
}
