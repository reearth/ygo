package websocket_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/awareness"
	"github.com/reearth/ygo/cluster"
	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/encoding"
	ygws "github.com/reearth/ygo/provider/websocket"
	ygsync "github.com/reearth/ygo/sync"
)

// Viewers (X-Read-Only) share awareness; everyone else is read-write.
func presenceAuthorize(r *http.Request) (ygws.ConnectionConfig, bool) {
	ro := r.Header.Get("X-Read-Only") == "1"
	return ygws.ConnectionConfig{ReadOnly: ro, AwarenessWhileReadOnly: true}, true
}

func shutdownNow(srv *ygws.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

func rawSend(t *testing.T, c *gws.Conn, f func(e *encoding.Encoder)) {
	t.Helper()
	require.NoError(t, c.WriteMessage(gws.BinaryMessage, encoding.EncodeBytes(f)))
}

func hasClient(srv *ygws.Server, room string, id uint64) bool {
	aw, ok := srv.GetAwareness(room)
	if !ok {
		return false
	}
	_, found := aw.GetStates()[id]
	return found
}

func awEntries(clock uint64, state string, ids ...uint64) []byte {
	return encoding.EncodeBytes(func(e *encoding.Encoder) {
		e.WriteVarUint(uint64(len(ids)))
		for _, id := range ids {
			e.WriteVarUint(id)
			e.WriteVarUint(clock)
			e.WriteVarString(state)
		}
	})
}

// A token answer that takes awareness away also removes the presence the peer
// published, since it can no longer update or remove it.
func TestInteg_TokenWithoutAwareness_RemovesPresence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start ygws.ConnectionConfig
	}{
		{"viewer loses AwarenessWhileReadOnly", ygws.ConnectionConfig{ReadOnly: true, AwarenessWhileReadOnly: true}},
		{"read-write to ReadOnly", ygws.ConnectionConfig{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := ygws.NewServer()
			srv.Authorize = func(*http.Request) (ygws.ConnectionConfig, bool) { return tc.start, true }
			srv.OnTokenAuth = func(string, string) (ygws.ConnectionConfig, error) {
				return ygws.ConnectionConfig{ReadOnly: true}, nil
			}
			ts := httptest.NewServer(srv)
			defer ts.Close()
			defer shutdownNow(srv)
			keeper := dial(t, ts, "room")
			drainHandshake(t, keeper, crdt.New())
			c := dial(t, ts, "room")
			drainHandshake(t, c, crdt.New())
			sendAwareness(t, c, awEntries(1, `{"u":1}`, 7777))
			readOne(t, c, 2*time.Second)
			require.True(t, hasClient(srv, "room", 7777))
			rawSend(t, c, func(e *encoding.Encoder) { e.WriteVarUint(2); e.WriteVarUint(0); e.WriteVarString("tok") })
			readOne(t, c, 2*time.Second)
			sendAwareness(t, c, awEntries(2, "null", 7777))
			readOne(t, c, 2*time.Second) // empty response
			assert.False(t, hasClient(srv, "room", 7777))
		})
	}
}

// Every way to carry a document write is dropped with the flag on.
func TestInteg_AwarenessWhileReadOnly_DocumentStaysUnwritable(t *testing.T) {
	srv := ygws.NewServer()
	srv.Authorize = presenceAuthorize
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer shutdownNow(srv)
	v := dialReadOnly(t, ts, "room", true)
	drainHandshake(t, v, crdt.New())
	other := dialReadOnly(t, ts, "room", false)
	drainHandshake(t, other, crdt.New())
	u := makeUpdate(t, "evil")
	for _, outer := range []uint64{0, 4} {
		for _, sub := range []uint64{1, 2} {
			rawSend(t, v, func(e *encoding.Encoder) { e.WriteVarUint(outer); e.WriteVarUint(sub); e.WriteVarBytes(u) })
		}
	}
	rawSend(t, v, func(e *encoding.Encoder) { e.WriteVarUint(4); e.WriteRaw(ygsync.EncodeSyncStep1(crdt.New())) })
	sendMarker(t, v, "end")
	readMarker(t, other, "end", "nothing before the marker")
	assert.Empty(t, srv.GetDoc("room").GetText("t").ToString())
}

// Caps apply, and leaving removes only what the viewer introduced.
func TestInteg_AwarenessWhileReadOnly_CapsAndOwnership(t *testing.T) {
	srv := ygws.NewServer()
	srv.Authorize = presenceAuthorize
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer shutdownNow(srv)
	ed := dialReadOnly(t, ts, "room", false)
	drainHandshake(t, ed, crdt.New())
	v := dialReadOnly(t, ts, "room", true)
	drainHandshake(t, v, crdt.New())
	sendAwareness(t, ed, awEntries(1, `{"u":"ed"}`, 5))
	readOne(t, ed, 2*time.Second)
	readOne(t, v, 2*time.Second)

	ids := make([]uint64, 0, 101)
	for i := uint64(0); i < 100; i++ {
		ids = append(ids, 1000+i)
	}
	ids = append(ids, 0)
	sendAwareness(t, v, awEntries(1, `{"u":"v"}`, ids...))
	readOne(t, v, 2*time.Second)
	aw, _ := srv.GetAwareness("room")
	assert.Len(t, aw.GetStates(), 65, "editor + 64")

	// A viewer may update the editor's client, as a read-write peer may.
	sendAwareness(t, v, awEntries(2, `{"u":"other"}`, 5))
	readOne(t, v, 2*time.Second)

	rawSend(t, v, func(e *encoding.Encoder) { e.WriteVarUint(3) })
	k, p := readOne(t, v, 2*time.Second)
	require.Equal(t, uint64(1), k)
	got := awareness.New(99)
	require.NoError(t, got.ApplyUpdate(p, nil))
	assert.Len(t, got.GetStates(), 65, "query answer")

	_ = v.Close()
	assert.Eventually(t, func() bool { s := aw.GetStates(); _, k := s[5]; return len(s) == 1 && k }, 2*time.Second, 10*time.Millisecond, "only the editor's client is left")
}

// The presence of a node's last peer is removed on the other nodes too, though
// its room, relay lane included, is evicted as it leaves.
func TestInteg_ClusterPresenceRemovedOnLeave(t *testing.T) {
	for _, tc := range []struct {
		name           string
		readOnly, last bool
		idle           time.Duration
	}{
		{"viewer, not last", true, false, 0},
		{"viewer, last", true, true, 0},
		{"viewer, last, idle residency", true, true, time.Minute},
		{"read-write, last", false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := cluster.NewMemRelay(cluster.WithBufferSize(64))
			defer func() { _ = relay.Close() }()
			a, b := ygws.NewServer(), ygws.NewServer()
			a.RoomIdleTimeout = tc.idle
			a.Authorize, b.Authorize = presenceAuthorize, presenceAuthorize
			require.NoError(t, a.AttachRelay(relay))
			require.NoError(t, b.AttachRelay(relay))
			tsA, tsB := httptest.NewServer(a), httptest.NewServer(b)
			defer tsA.Close()
			defer tsB.Close()
			defer shutdownNow(a)
			defer shutdownNow(b)
			if !tc.last {
				k := dialReadOnly(t, tsA, "room", false)
				drainHandshake(t, k, crdt.New())
			}
			onB := dialReadOnly(t, tsB, "room", false)
			drainHandshake(t, onB, crdt.New())
			c := dialReadOnly(t, tsA, "room", tc.readOnly)
			drainHandshake(t, c, crdt.New())
			sendAwareness(t, c, awEntries(1, `{"u":1}`, 42))
			require.Eventually(t, func() bool { return hasClient(b, "room", 42) }, 2*time.Second, 5*time.Millisecond)
			_ = c.Close()
			assert.Eventually(t, func() bool { return !hasClient(b, "room", 42) }, time.Second, 10*time.Millisecond, "node B must drop it")
		})
	}
}

// An embedder's awareness observer that panics as a peer leaves does not stop
// the rest of the peer's teardown.
func TestInteg_AwarenessObserverPanicOnLeave(t *testing.T) {
	srv := ygws.NewServer()
	srv.MaxConnections = 1
	var last atomic.Int32
	srv.OnLastPeer = func(context.Context, string) { last.Add(1) }
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer shutdownNow(srv)
	c := dial(t, ts, "room")
	drainHandshake(t, c, crdt.New())
	aw, ok := srv.GetAwareness("room")
	require.True(t, ok)
	aw.OnChange(func(ev awareness.ChangeEvent) {
		if len(ev.Removed) > 0 {
			panic("embedder observer")
		}
	})
	sendAwareness(t, c, awEntries(1, `{"u":1}`, 7777))
	require.Eventually(t, func() bool { return hasClient(srv, "room", 7777) }, 2*time.Second, 5*time.Millisecond)
	_ = c.Close()
	require.Eventually(t, func() bool { return last.Load() == 1 && srv.GetDoc("room") == nil }, 2*time.Second, 5*time.Millisecond)
	dial(t, ts, "other") // its connection slot was released
}
