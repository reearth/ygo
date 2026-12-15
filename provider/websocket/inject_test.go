package websocket_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

func TestUnit_InjectOp_String(t *testing.T) {
	assert.Equal(t, "BroadcastUpdate", ygws.OpBroadcastUpdate.String())
	assert.Equal(t, "Apply", ygws.OpApply.String())
	assert.Equal(t, "unknown", ygws.InjectOp(99).String())
}

func TestUnit_Server_MaxUpdateBytesField_Exists(t *testing.T) {
	srv := ygws.NewServer()
	// MaxUpdateBytes defaults to 0 → effective value should be 64 MiB.
	// We verify via behavior in later tasks; here we just assert field
	// presence by assigning.
	srv.MaxUpdateBytes = 1024
	assert.Equal(t, 1024, srv.MaxUpdateBytes)
}

func TestUnit_Server_MaxRoomsField_Exists(t *testing.T) {
	srv := ygws.NewServer()
	srv.MaxRooms = 5
	assert.Equal(t, 5, srv.MaxRooms)
}

func TestUnit_Server_OnInjectField_Exists(t *testing.T) {
	srv := ygws.NewServer()
	srv.OnInject = func(ctx context.Context, info ygws.InjectInfo) error { return nil }
	assert.NotNil(t, srv.OnInject)
}

func TestUnit_PeerUpgrade_MaxRoomsExceeded_Returns503(t *testing.T) {
	srv := ygws.NewServer()
	srv.MaxRooms = 1
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.ServeHTTP(w, r)
	}))
	t.Cleanup(httpSrv.Close)

	// First peer in room-A succeeds.
	connA := dial(t, httpSrv, "room-A")
	drainHandshake(t, connA, crdt.New())

	// Peer attempting to open a second room fails with 503 on upgrade.
	resp, err := http.Get(httpSrv.URL + "/room-B")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

func TestUnit_BroadcastUpdate_FansOutToConnectedPeers(t *testing.T) {
	srv := ygws.NewServer()
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)

	// Open two peer connections and drain their handshakes.
	conn1 := dial(t, httpSrv, "room")
	peerDoc1 := crdt.New()
	drainHandshake(t, conn1, peerDoc1)

	conn2 := dial(t, httpSrv, "room")
	peerDoc2 := crdt.New()
	drainHandshake(t, conn2, peerDoc2)

	// Build an update externally: new doc, set a map key, encode.
	external := crdt.New()
	extMap := external.GetMap("m")
	external.Transact(func(txn *crdt.Transaction) { extMap.Set(txn, "k", "v") })
	update := crdt.EncodeStateAsUpdateV1(external, nil)

	// Apply to server's doc AND broadcast (the documented pattern).
	serverDoc := srv.GetDoc("room")
	require.NotNil(t, serverDoc)
	require.NoError(t, crdt.ApplyUpdateV1(serverDoc, update, nil))
	require.NoError(t, srv.BroadcastUpdate(context.Background(), "room", update))

	// Both peers receive a sync update frame.
	for i, conn := range []*gws.Conn{conn1, conn2} {
		outerType, payload := readOne(t, conn, 2*time.Second)
		assert.Equal(t, uint64(0), outerType, "peer %d should receive msgSync", i+1)
		peerDoc := []*crdt.Doc{peerDoc1, peerDoc2}[i]
		_, _ = ygsync.ApplySyncMessage(peerDoc, payload, nil)
		got, _ := peerDoc.GetMap("m").Get("k")
		assert.Equal(t, "v", got)
	}
}

func TestUnit_BroadcastUpdate_MissingRoom_ErrRoomNotFound(t *testing.T) {
	srv := ygws.NewServer()
	// Build a valid update to pass the parse check; we expect to fail at room lookup.
	d := crdt.New()
	dMap := d.GetMap("m")
	d.Transact(func(txn *crdt.Transaction) { dMap.Set(txn, "k", "v") })
	update := crdt.EncodeStateAsUpdateV1(d, nil)
	err := srv.BroadcastUpdate(context.Background(), "ghost", update)
	assert.ErrorIs(t, err, ygws.ErrRoomNotFound)
}

func TestUnit_BroadcastUpdate_InvalidRoomName(t *testing.T) {
	srv := ygws.NewServer()
	for _, name := range []string{"", "..", ".", "\x01bad", strings.Repeat("x", 256)} {
		err := srv.BroadcastUpdate(context.Background(), name, []byte{0x00, 0x00})
		assert.ErrorIs(t, err, ygws.ErrInvalidRoomName, "name=%q", name)
	}
}

func TestUnit_BroadcastUpdate_ContextAlreadyCancelled(t *testing.T) {
	srv := ygws.NewServer()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := srv.BroadcastUpdate(ctx, "room", []byte{0x00, 0x00})
	assert.ErrorIs(t, err, context.Canceled)
}

func TestUnit_BroadcastUpdate_ShutdownServer(t *testing.T) {
	srv := ygws.NewServer()
	require.NoError(t, srv.Shutdown(context.Background()))
	err := srv.BroadcastUpdate(context.Background(), "room", []byte{0x00, 0x00})
	assert.ErrorIs(t, err, ygws.ErrServerShutdown)
}

func TestUnit_BroadcastUpdate_UpdateTooLarge(t *testing.T) {
	srv := ygws.NewServer()
	srv.MaxUpdateBytes = 16
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "room")
	drainHandshake(t, conn, crdt.New())

	err := srv.BroadcastUpdate(context.Background(), "room", make([]byte, 32))
	assert.ErrorIs(t, err, ygws.ErrUpdateTooLarge)
}

func TestUnit_BroadcastUpdate_InvalidUpdateBytes(t *testing.T) {
	srv := ygws.NewServer()
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "room")
	drainHandshake(t, conn, crdt.New())

	err := srv.BroadcastUpdate(context.Background(), "room", []byte{0xff, 0xff, 0xff, 0xff})
	assert.ErrorIs(t, err, ygws.ErrInvalidUpdate)
}

func TestUnit_BroadcastUpdate_DoesNotMutateServerDoc(t *testing.T) {
	srv := ygws.NewServer()
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "room")
	drainHandshake(t, conn, crdt.New())

	external := crdt.New()
	extMap := external.GetMap("m")
	external.Transact(func(txn *crdt.Transaction) { extMap.Set(txn, "k", "v") })
	update := crdt.EncodeStateAsUpdateV1(external, nil)

	require.NoError(t, srv.BroadcastUpdate(context.Background(), "room", update))

	serverDoc := srv.GetDoc("room")
	require.NotNil(t, serverDoc)
	got, ok := serverDoc.GetMap("m").Get("k")
	assert.False(t, ok)
	assert.Nil(t, got)
}

// BroadcastUpdate checks an update by decoding it alone into a scratch
// document, where every key an incremental update sets on a map the room
// already holds parks, waiting for that map. The room has applied the update
// by then, so the check applies no pending cap, neither crdt's default of
// 100,000 nor the server's MaxPendingItems: refusing would only keep the
// update from the room's peers.
func TestUnit_BroadcastUpdate_AdmitsLargeIncrementalUpdate(t *testing.T) {
	cases := []struct {
		name            string
		maxPendingItems int
		entries         int
	}{
		{"more dependent entries than crdt's default pending cap", 0, 100_001},
		{"more dependent entries than the server's MaxPendingItems", 10, 11},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, update := nestedMapUpdate(t, tc.entries)
			srv := ygws.NewServer()
			srv.MaxPendingItems = tc.maxPendingItems
			httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
			t.Cleanup(httpSrv.Close)
			peerDoc := crdt.New()
			conn := dial(t, httpSrv, "room")
			drainHandshake(t, conn, peerDoc)
			require.NoError(t, crdt.ApplyUpdateV1(peerDoc, base, nil))
			serverDoc := srv.GetDoc("room")
			require.NoError(t, crdt.ApplyUpdateV1(serverDoc, base, nil))
			require.NoError(t, crdt.ApplyUpdateV1(serverDoc, update, nil))

			require.NoError(t, srv.BroadcastUpdate(context.Background(), "room", update))
			readUntil(t, conn, peerDoc, 30*time.Second,
				func() bool { return nestedEntries(peerDoc) == tc.entries },
				"the room's peer never received the update")
		})
	}
}

// nestedMapUpdate returns base, in which client 1 creates the map "nested"
// under root map "m", and update, in which client 2 sets n keys on it. Decoded
// without base, every entry of update parks waiting for its parent.
func nestedMapUpdate(t *testing.T, n int) (base, update []byte) {
	t.Helper()
	author := crdt.New(crdt.WithClientID(1))
	root := author.GetMap("m")
	author.Transact(func(txn *crdt.Transaction) { root.Set(txn, "nested", crdt.NewMapPrelim()) })
	base = crdt.EncodeStateAsUpdateV1(author, nil)

	editor := crdt.New(crdt.WithClientID(2))
	require.NoError(t, crdt.ApplyUpdateV1(editor, base, nil))
	v, _ := editor.GetMap("m").Get("nested")
	nested, ok := v.(*crdt.YMap)
	require.True(t, ok, "nested is %T, want *crdt.YMap", v)
	editor.Transact(func(txn *crdt.Transaction) {
		for i := range n {
			nested.Set(txn, fmt.Sprintf("k%d", i), i)
		}
	})
	return base, crdt.EncodeStateAsUpdateV1(editor, author.StateVector())
}

// nestedEntries returns how many keys the map "nested" under root map "m"
// holds in doc, or -1 when doc has no such map.
func nestedEntries(doc *crdt.Doc) int {
	v, ok := doc.GetMap("m").Get("nested")
	if !ok {
		return -1
	}
	nested, ok := v.(*crdt.YMap)
	if !ok {
		return -1
	}
	return len(nested.Keys())
}

// readUntil applies every sync message conn receives to doc until done
// reports true, failing with msg if that takes longer than timeout.
func readUntil(t *testing.T, conn *gws.Conn, doc *crdt.Doc, timeout time.Duration, done func() bool, msg string) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	for !done() {
		_, data, err := conn.ReadMessage()
		require.NoError(t, err, msg)
		dec := encoding.NewDecoder(data)
		outerType, err := dec.ReadVarUint()
		require.NoError(t, err)
		if outerType == 0 { // msgSync
			_, _ = ygsync.ApplySyncMessage(doc, dec.RemainingBytes(), nil)
		}
	}
}

func TestUnit_Apply_MutatesBroadcastsAndPersists(t *testing.T) {
	srv := ygws.NewServer()
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "room")
	peerDoc := crdt.New()
	drainHandshake(t, conn, peerDoc)

	err := srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m") // MUST be outside transact — see spec
		transact(func(txn *crdt.Transaction) {
			m.Set(txn, "k", "v")
		})
	})
	require.NoError(t, err)

	// Peer receives the update.
	outerType, payload := readOne(t, conn, 2*time.Second)
	assert.Equal(t, uint64(0), outerType)
	_, _ = ygsync.ApplySyncMessage(peerDoc, payload, nil)
	got, ok := peerDoc.GetMap("m").Get("k")
	require.True(t, ok)
	assert.Equal(t, "v", got)

	// Server doc also reflects the change.
	serverDoc := srv.GetDoc("room")
	require.NotNil(t, serverDoc)
	got, ok = serverDoc.GetMap("m").Get("k")
	require.True(t, ok)
	assert.Equal(t, "v", got)
}

func TestUnit_Apply_EmptyFn_ErrNoChanges(t *testing.T) {
	srv := ygws.NewServer()
	err := srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		// never call transact
	})
	assert.ErrorIs(t, err, ygws.ErrNoChanges)
}

func TestUnit_Apply_InvalidRoomName(t *testing.T) {
	srv := ygws.NewServer()
	err := srv.Apply(context.Background(), "..", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {})
	assert.ErrorIs(t, err, ygws.ErrInvalidRoomName)
}

func TestUnit_Apply_ContextAlreadyCancelled(t *testing.T) {
	srv := ygws.NewServer()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fnCalled := false
	err := srv.Apply(ctx, "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		fnCalled = true
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, fnCalled, "fn must not be called when ctx is already cancelled")
}

func TestUnit_Apply_MultipleTransacts_MergedAndBroadcastOnce(t *testing.T) {
	srv := ygws.NewServer()
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "room")
	peerDoc := crdt.New()
	drainHandshake(t, conn, peerDoc)

	err := srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k1", "v1") })
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k2", "v2") })
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k3", "v3") })
	})
	require.NoError(t, err)

	outerType, payload := readOne(t, conn, 2*time.Second)
	assert.Equal(t, uint64(0), outerType)
	_, _ = ygsync.ApplySyncMessage(peerDoc, payload, nil)

	for key, want := range map[string]string{"k1": "v1", "k2": "v2", "k3": "v3"} {
		got, ok := peerDoc.GetMap("m").Get(key)
		require.True(t, ok, "peer missing key %s", key)
		assert.Equal(t, want, got)
	}

	// No second message pending.
	_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	_, _, err = conn.ReadMessage()
	assert.Error(t, err, "expected no further messages")
}

func TestUnit_Apply_AutoCreatesRoom(t *testing.T) {
	srv := ygws.NewServer()
	assert.Nil(t, srv.GetDoc("new-room"))

	err := srv.Apply(context.Background(), "new-room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
	})
	require.NoError(t, err)

	doc := srv.GetDoc("new-room")
	require.NotNil(t, doc)
	got, ok := doc.GetMap("m").Get("k")
	require.True(t, ok)
	assert.Equal(t, "v", got)
}

func TestUnit_Apply_MaxRoomsExceeded(t *testing.T) {
	srv := ygws.NewServer()
	srv.MaxRooms = 2

	for i, name := range []string{"a", "b"} {
		err := srv.Apply(context.Background(), name, func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
			m := doc.GetMap("m")
			transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
		})
		require.NoError(t, err, "room %d %q should succeed", i, name)
	}

	err := srv.Apply(context.Background(), "c", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {})
	require.ErrorIs(t, err, ygws.ErrTooManyRooms)
	assert.Nil(t, srv.GetDoc("c"), "failed Apply must not leave a partial room")
}

func TestUnit_Apply_UpdateTooLarge(t *testing.T) {
	srv := ygws.NewServer()
	srv.MaxUpdateBytes = 32

	err := srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		txt := doc.GetText("t")
		transact(func(txn *crdt.Transaction) {
			txt.Insert(txn, 0, strings.Repeat("x", 1000), nil)
		})
	})
	require.ErrorIs(t, err, ygws.ErrUpdateTooLarge)

	// Doc HAS been mutated (post-hoc size check).
	doc := srv.GetDoc("room")
	require.NotNil(t, doc)
	assert.Equal(t, 1000, doc.GetText("t").Len())
}

func TestUnit_Apply_AfterShutdown(t *testing.T) {
	srv := ygws.NewServer()
	require.NoError(t, srv.Shutdown(context.Background()))
	err := srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {})
	assert.ErrorIs(t, err, ygws.ErrServerShutdown)
}

func TestUnit_Apply_FnPanic_InsideTransact_BroadcastsPartialState(t *testing.T) {
	srv := ygws.NewServer()
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "room")
	peerDoc := crdt.New()
	drainHandshake(t, conn, peerDoc)

	// Apply that mutates then panics inside transact.
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		_ = srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
			m := doc.GetMap("m")
			transact(func(txn *crdt.Transaction) {
				m.Set(txn, "k", "v")
				panic("boom")
			})
		})
	}()
	require.Equal(t, "boom", panicked, "original panic must propagate")

	// Peer receives the partial-state broadcast — the Set completed before
	// the panic, so the partial update carries "k" = "v".
	outerType, payload := readOne(t, conn, 2*time.Second)
	assert.Equal(t, uint64(0), outerType)
	_, _ = ygsync.ApplySyncMessage(peerDoc, payload, nil)
	got, ok := peerDoc.GetMap("m").Get("k")
	require.True(t, ok, "peer should have received the partial mutation")
	assert.Equal(t, "v", got)

	// Server doc also reflects the partial mutation.
	serverDoc := srv.GetDoc("room")
	require.NotNil(t, serverDoc)
	got, ok = serverDoc.GetMap("m").Get("k")
	require.True(t, ok)
	assert.Equal(t, "v", got)

	// Second Apply on the same room succeeds — proves the doc lock was
	// released and the OnUpdate subscription from the first Apply was
	// cleaned up via defer.
	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k2", "v2") })
	}))
}

func TestUnit_Apply_FnPanic_BeforeTransact_NoLeak(t *testing.T) {
	srv := ygws.NewServer()

	func() {
		defer func() { _ = recover() }()
		_ = srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
			panic("before transact")
		})
	}()

	// The panic was BEFORE transact, so the doc's write lock was
	// never acquired — the room's doc is still usable.
	err := srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
	})
	assert.NoError(t, err)
}

func TestUnit_Apply_FnBypassesTransactHelper_ErrNoChangesButDocMutated(t *testing.T) {
	srv := ygws.NewServer()

	err := srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		// BYPASS: caller goes directly to doc.Transact instead of the
		// supplied transact helper.
		doc.Transact(func(txn *crdt.Transaction) {
			m.Set(txn, "k", "v")
		})
	})
	require.ErrorIs(t, err, ygws.ErrNoChanges, "bypass should report ErrNoChanges")

	// Doc IS mutated — well-defined but surprising behavior; documented.
	serverDoc := srv.GetDoc("room")
	require.NotNil(t, serverDoc)
	got, ok := serverDoc.GetMap("m").Get("k")
	require.True(t, ok)
	assert.Equal(t, "v", got)
}

func TestUnit_Apply_TriggersPersistenceViaOnUpdate(t *testing.T) {
	p := ygws.NewMemoryPersistence()
	srv := ygws.NewServerWithPersistence(p)

	err := srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
	})
	require.NoError(t, err)

	// Shutdown forces the persistence goroutine to drain its queue
	// before returning, so LoadDoc is guaranteed to see the update.
	require.NoError(t, srv.Shutdown(context.Background()))

	stored, err := p.LoadDoc("room")
	require.NoError(t, err)
	require.NotNil(t, stored)

	reloaded := crdt.New()
	require.NoError(t, crdt.ApplyUpdateV1(reloaded, stored, nil))
	got, ok := reloaded.GetMap("m").Get("k")
	require.True(t, ok)
	assert.Equal(t, "v", got)
}

func TestUnit_Apply_FnPanic_TriggersPersistenceWithPartialState(t *testing.T) {
	p := ygws.NewMemoryPersistence()
	srv := ygws.NewServerWithPersistence(p)

	// Apply that mutates then panics mid-transact.
	func() {
		defer func() { _ = recover() }()
		_ = srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
			m := doc.GetMap("m")
			transact(func(txn *crdt.Transaction) {
				m.Set(txn, "k", "v")
				panic("boom")
			})
		})
	}()

	// Shutdown drains the persistence goroutine's queue before returning,
	// so LoadDoc is guaranteed to see the partial update.
	require.NoError(t, srv.Shutdown(context.Background()))

	stored, err := p.LoadDoc("room")
	require.NoError(t, err)
	require.NotNil(t, stored, "partial state must be persisted on panic")

	reloaded := crdt.New()
	require.NoError(t, crdt.ApplyUpdateV1(reloaded, stored, nil))
	got, ok := reloaded.GetMap("m").Get("k")
	require.True(t, ok)
	assert.Equal(t, "v", got)
}

// TestUnit_Apply_InterleavedWithPeerWrites_Converges is the acceptance
// criterion from issue #8: server-side Apply and peer writes can be
// interleaved and both sides end up consistent.
//
// The test interleaves Apply and peer-sync writes sequentially — each
// peer write is acked by reading back the resulting broadcast from the
// server before the next write is issued. This matches the protocol
// invariant that incremental deltas are applied in dependency order.
// The "concurrent" scenario in the acceptance criterion refers to
// multiple write sources (server and peer) rather than unconstrained
// parallelism within a single doc; production callers serialize their
// own writes per-doc anyway.
func TestUnit_Apply_InterleavedWithPeerWrites_Converges(t *testing.T) {
	srv := ygws.NewServer()
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)

	conn := dial(t, httpSrv, "room")
	peerDoc := crdt.New()
	drainHandshake(t, conn, peerDoc)

	const n = 5

	for i := 0; i < n; i++ {
		// Server Apply.
		sKey := fmt.Sprintf("s%d", i)
		sVal := i
		require.NoError(t, srv.Apply(context.Background(), "room",
			func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
				m := doc.GetMap("m")
				transact(func(txn *crdt.Transaction) { m.Set(txn, sKey, sVal) })
			}))
		// Peer receives the server-side delta.
		outerType, payload := readOne(t, conn, 2*time.Second)
		require.Equal(t, uint64(0), outerType)
		_, _ = ygsync.ApplySyncMessage(peerDoc, payload, nil)

		// Peer write, sent as a sync update message.
		d := crdt.New()
		dm := d.GetMap("m")
		d.Transact(func(txn *crdt.Transaction) {
			dm.Set(txn, fmt.Sprintf("p%d", i), i)
		})
		upd := crdt.EncodeStateAsUpdateV1(d, nil)
		enc := encoding.NewEncoder()
		enc.WriteVarUint(ygsync.MsgUpdate)
		enc.WriteVarBytes(upd)
		sendSync(t, conn, enc.Bytes())
		// Give the server a beat to process before the next iteration.
		time.Sleep(20 * time.Millisecond)
	}

	// Reconcile peer with any still-pending state. Peer emits sync step 1,
	// server replies with step 2 carrying everything the peer is missing.
	sendSync(t, conn, ygsync.EncodeSyncStep1(peerDoc))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		_, data, err := conn.ReadMessage()
		_ = conn.SetReadDeadline(time.Time{})
		if err != nil {
			break
		}
		dec := encoding.NewDecoder(data)
		if outerType, e := dec.ReadVarUint(); e == nil && outerType == 0 {
			_, _ = ygsync.ApplySyncMessage(peerDoc, dec.RemainingBytes(), nil)
		}
		if peerMapHasAll(peerDoc, n) {
			break
		}
	}

	serverDoc := srv.GetDoc("room")
	require.NotNil(t, serverDoc)
	serverMap := serverDoc.GetMap("m")
	peerMap := peerDoc.GetMap("m")
	for i := 0; i < n; i++ {
		sKey := fmt.Sprintf("s%d", i)
		pKey := fmt.Sprintf("p%d", i)
		wantVal := int64(i)

		gotS, okS := serverMap.Get(sKey)
		require.True(t, okS, "server missing server-side key %s", sKey)
		assert.Equal(t, wantVal, gotS)

		gotP, okP := serverMap.Get(pKey)
		require.True(t, okP, "server missing peer-side key %s", pKey)
		assert.Equal(t, wantVal, gotP)

		gotSp, okSp := peerMap.Get(sKey)
		require.True(t, okSp, "peer missing server-side key %s", sKey)
		assert.Equal(t, wantVal, gotSp)

		gotPp, okPp := peerMap.Get(pKey)
		require.True(t, okPp, "peer missing its own peer-side key %s", pKey)
		assert.Equal(t, wantVal, gotPp)
	}
}

func peerMapHasAll(doc *crdt.Doc, n int) bool {
	m := doc.GetMap("m")
	for i := 0; i < n; i++ {
		if _, ok := m.Get(fmt.Sprintf("s%d", i)); !ok {
			return false
		}
		if _, ok := m.Get(fmt.Sprintf("p%d", i)); !ok {
			return false
		}
	}
	return true
}

func TestUnit_OnInject_BroadcastUpdate_ReceivesOpAndSize(t *testing.T) {
	srv := ygws.NewServer()
	var callCount int
	var gotInfo ygws.InjectInfo
	srv.OnInject = func(ctx context.Context, info ygws.InjectInfo) error {
		callCount++
		gotInfo = info
		return nil
	}
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "room")
	drainHandshake(t, conn, crdt.New())
	_ = conn

	d := crdt.New()
	dm := d.GetMap("m")
	d.Transact(func(txn *crdt.Transaction) { dm.Set(txn, "k", "v") })
	update := crdt.EncodeStateAsUpdateV1(d, nil)

	require.NoError(t, srv.BroadcastUpdate(context.Background(), "room", update))

	assert.Equal(t, 1, callCount)
	assert.Equal(t, "room", gotInfo.Room)
	assert.Equal(t, ygws.OpBroadcastUpdate, gotInfo.Op)
	assert.Equal(t, len(update), gotInfo.UpdateSize)
}

func TestUnit_OnInject_Apply_ReceivesOpAndZeroSize(t *testing.T) {
	srv := ygws.NewServer()
	var callCount int
	var gotInfo ygws.InjectInfo
	srv.OnInject = func(ctx context.Context, info ygws.InjectInfo) error {
		callCount++
		gotInfo = info
		return nil
	}

	err := srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
	})
	require.NoError(t, err)

	assert.Equal(t, 1, callCount)
	assert.Equal(t, "room", gotInfo.Room)
	assert.Equal(t, ygws.OpApply, gotInfo.Op)
	assert.Equal(t, 0, gotInfo.UpdateSize, "Apply's OnInject must see UpdateSize=0")
}

func TestUnit_OnInject_Refusal_BlocksOperation(t *testing.T) {
	srv := ygws.NewServer()
	refusal := errors.New("refused by policy")
	srv.OnInject = func(ctx context.Context, info ygws.InjectInfo) error {
		return refusal
	}

	// Build a valid update to pass BroadcastUpdate's parse check.
	d := crdt.New()
	dm := d.GetMap("m")
	d.Transact(func(txn *crdt.Transaction) { dm.Set(txn, "k", "v") })
	update := crdt.EncodeStateAsUpdateV1(d, nil)

	errA := srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
	})
	require.ErrorIs(t, errA, refusal, "caller should see the hook's error via errors.Is")
	require.ErrorIs(t, errA, ygws.ErrInjectRefused, "caller can also match the sentinel")
	assert.Nil(t, srv.GetDoc("room"), "refusal must not auto-create a room")

	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "other")
	drainHandshake(t, conn, crdt.New())
	_ = conn

	errB := srv.BroadcastUpdate(context.Background(), "other", update)
	require.ErrorIs(t, errB, refusal)
	require.ErrorIs(t, errB, ygws.ErrInjectRefused)
}

func TestUnit_OnInject_InvalidUpdate_ShortCircuitsBeforeInject(t *testing.T) {
	// BroadcastUpdate's check order: ctx → shutdown → name → size →
	// parse → inject. Malformed bytes are rejected BEFORE OnInject so
	// the hook is never called.
	srv := ygws.NewServer()
	called := false
	srv.OnInject = func(ctx context.Context, info ygws.InjectInfo) error {
		called = true
		return nil
	}
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "room")
	drainHandshake(t, conn, crdt.New())
	_ = conn

	err := srv.BroadcastUpdate(context.Background(), "room", []byte{0xff, 0xff})
	require.ErrorIs(t, err, ygws.ErrInvalidUpdate)
	assert.False(t, called, "OnInject must not be called when bytes fail parse")
}

func TestUnit_OnInject_CtxValue_PropagatesForTenantCheck(t *testing.T) {
	type tenantKey struct{}
	srv := ygws.NewServer()
	srv.OnInject = func(ctx context.Context, info ygws.InjectInfo) error {
		tenant, _ := ctx.Value(tenantKey{}).(string)
		if tenant != "tenant-a" {
			return errors.New("wrong tenant")
		}
		return nil
	}

	okCtx := context.WithValue(context.Background(), tenantKey{}, "tenant-a")
	badCtx := context.WithValue(context.Background(), tenantKey{}, "tenant-b")

	require.NoError(t, srv.Apply(okCtx, "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
	}))
	require.Error(t, srv.Apply(badCtx, "room2", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {}))
}

func TestUnit_CloseRoom_EmptyRoom_Deletes(t *testing.T) {
	srv := ygws.NewServer()
	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
	}))
	assert.NotNil(t, srv.GetDoc("room"))

	require.NoError(t, srv.CloseRoom("room", false))
	assert.Nil(t, srv.GetDoc("room"))
}

func TestUnit_CloseRoom_NonExistent_ErrRoomNotFound(t *testing.T) {
	srv := ygws.NewServer()
	err := srv.CloseRoom("ghost", false)
	assert.ErrorIs(t, err, ygws.ErrRoomNotFound)
}

func TestUnit_CloseRoom_InvalidName(t *testing.T) {
	srv := ygws.NewServer()
	err := srv.CloseRoom("..", false)
	assert.ErrorIs(t, err, ygws.ErrInvalidRoomName)
}

func TestUnit_CloseRoom_HasPeers_NoForce_ErrRoomHasPeers(t *testing.T) {
	srv := ygws.NewServer()
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "room")
	drainHandshake(t, conn, crdt.New())
	_ = conn

	err := srv.CloseRoom("room", false)
	require.ErrorIs(t, err, ygws.ErrRoomHasPeers)
	assert.NotNil(t, srv.GetDoc("room"))
}

func TestUnit_CloseRoom_HasPeers_Force_DisconnectsAndDeletes(t *testing.T) {
	srv := ygws.NewServer()
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "room")
	drainHandshake(t, conn, crdt.New())

	require.NoError(t, srv.CloseRoom("room", true))
	assert.Nil(t, srv.GetDoc("room"))

	// The peer connection should be closed — next ReadMessage errors.
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err := conn.ReadMessage()
	assert.Error(t, err)
}

func TestUnit_CloseRoom_AfterShutdown(t *testing.T) {
	srv := ygws.NewServer()
	require.NoError(t, srv.Shutdown(context.Background()))
	err := srv.CloseRoom("room", false)
	assert.ErrorIs(t, err, ygws.ErrServerShutdown)
}

func TestUnit_CloseRoom_WithPersistence_DrainsBeforeReturn(t *testing.T) {
	p := ygws.NewMemoryPersistence()
	srv := ygws.NewServerWithPersistence(p)
	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
	}))

	require.NoError(t, srv.CloseRoom("room", false))

	stored, err := p.LoadDoc("room")
	require.NoError(t, err)
	require.NotNil(t, stored)
}

// TestUnit_LastPeerLeave_ApplyInFlight_KeepsRoom checks that the last peer's
// leave does not evict a room an Apply is inside, with the default eager evict.
func TestUnit_LastPeerLeave_ApplyInFlight_KeepsRoom(t *testing.T) {
	srv := ygws.NewServer()
	left := make(chan struct{})
	srv.OnLastPeer = func(context.Context, string) { close(left) }
	httpSrv := httptest.NewServer(srv)
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "room")
	drainHandshake(t, conn, crdt.New())

	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "before", "1") })
		require.NoError(t, conn.Close())
		recv(t, left, "the last peer to leave") // OnLastPeer fires after the eviction decision
		transact(func(txn *crdt.Transaction) { m.Set(txn, "after", "2") })

		resident := srv.GetDoc("room")
		require.Same(t, doc, resident, "the room an Apply was writing must still be resident")
		got, ok := resident.GetMap("m").Get("after")
		require.True(t, ok, "the mutation made after the last peer left was lost")
		assert.Equal(t, "2", got)
	}))
	// The Apply, the last caller out, evicts the room on its way out.
	require.Eventually(t, func() bool { return srv.GetDoc("room") == nil }, 5*time.Second, 5*time.Millisecond)
}

// TestUnit_CloseRoom_ApplyInFlight_ErrRoomInUse runs a closer outside any
// Apply while fn waits between two transactions, and requires both writes kept.
func TestUnit_CloseRoom_ApplyInFlight_ErrRoomInUse(t *testing.T) {
	for _, tc := range []struct {
		force bool
		want  error
	}{{false, ygws.ErrRoomHasPeers}, {true, ygws.ErrRoomInUse}} {
		t.Run(fmt.Sprintf("force=%v", tc.force), func(t *testing.T) {
			closeRoomApplyInFlight(t, tc.force, tc.want)
		})
	}
}

func closeRoomApplyInFlight(t *testing.T, force bool, want error) {
	srv := ygws.NewServer()

	inside := make(chan struct{})
	closed := make(chan error, 1)
	go func() {
		<-inside
		closed <- srv.CloseRoom("room", force)
	}()

	var closeErr error
	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "before", "1") })
		close(inside)
		closeErr = recv(t, closed, "the closer")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "after", "2") })
	}))
	require.ErrorIs(t, closeErr, want,
		"CloseRoom must refuse a room an Apply is inside")

	doc := srv.GetDoc("room")
	require.NotNil(t, doc, "the room an Apply was writing must still be resident")
	got, ok := doc.GetMap("m").Get("after")
	require.True(t, ok, "the mutation fn made after the close attempt was lost")
	assert.Equal(t, "2", got)

	// The refusal is transient: once the Apply returns the room closes.
	var seenBefore, seenAfter any
	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		seenBefore, _ = m.Get("before")
		seenAfter, _ = m.Get("after")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "third", "3") })
	}))
	assert.Equal(t, "1", seenBefore)
	assert.Equal(t, "2", seenAfter)
	require.NoError(t, srv.CloseRoom("room", false),
		"the refusal is transient: the room closes once the Apply has returned")
	assert.Nil(t, srv.GetDoc("room"))
}

// TestUnit_CloseRoom_ApplyInFlight_Force_ErrRoomInUse is the same race with
// force and a persistence adapter.
func TestUnit_CloseRoom_ApplyInFlight_Force_ErrRoomInUse(t *testing.T) {
	p := ygws.NewMemoryPersistence()
	srv := ygws.NewServerWithPersistence(p)

	inside := make(chan struct{})
	closed := make(chan error, 1)
	go func() {
		<-inside
		closed <- srv.CloseRoom("room", true)
	}()

	var closeErr error
	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		close(inside)
		closeErr = recv(t, closed, "the closer")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
	}))
	require.ErrorIs(t, closeErr, ygws.ErrRoomInUse,
		"force must refuse a room an Apply is inside")
	require.NotNil(t, srv.GetDoc("room"), "the room an Apply was writing must still be resident")

	// The write reaches the store through the ordinary close.
	require.NoError(t, srv.CloseRoom("room", false))
	stored, err := p.LoadDoc("room")
	require.NoError(t, err)
	require.NotNil(t, stored)
	reloaded := crdt.New()
	require.NoError(t, crdt.ApplyUpdateV1(reloaded, stored, nil))
	got, ok := reloaded.GetMap("m").Get("k")
	require.True(t, ok, "the mutation fn made while the close was refused never reached the store")
	assert.Equal(t, "v", got)
}

// TestUnit_CloseRoom_ApplyInFlight_Force_LeavesPeersConnected checks that force
// refuses before it closes any peer.
func TestUnit_CloseRoom_ApplyInFlight_Force_LeavesPeersConnected(t *testing.T) {
	srv := ygws.NewServer()
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.ServeHTTP))
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "room")
	drainHandshake(t, conn, crdt.New())

	inside := make(chan struct{})
	closed := make(chan error, 1)
	go func() {
		<-inside
		closed <- srv.CloseRoom("room", true)
	}()

	var closeErr error
	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		close(inside)
		closeErr = recv(t, closed, "the closer")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
	}))
	require.ErrorIs(t, closeErr, ygws.ErrRoomInUse)

	// A non-force close reports the peer, so the peer is still registered.
	require.ErrorIs(t, srv.CloseRoom("room", false), ygws.ErrRoomHasPeers)
	require.NoError(t, srv.CloseRoom("room", true),
		"force closes the room once no Apply is inside it")
}

// TestUnit_CloseRoomWithin_FromOwnApply_Closes closes a room from inside its own
// Apply and requires the room gone at once and the earlier write stored.
func TestUnit_CloseRoomWithin_FromOwnApply_Closes(t *testing.T) {
	p := ygws.NewMemoryPersistence()
	srv := ygws.NewServerWithPersistence(p)

	var closeErr error
	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
		require.NotNil(t, srv.GetDoc("room"))
		closeErr = srv.CloseRoomWithin("room", doc, true)
		assert.Nil(t, srv.GetDoc("room"), "the room is out of the server before the close returns")
	}))
	require.NoError(t, closeErr, "a close from inside the caller's own Apply must go through")
	assert.Nil(t, srv.GetDoc("room"), "the room must still be gone once the Apply returns")

	stored, err := p.LoadDoc("room")
	require.NoError(t, err)
	require.NotNil(t, stored, "the close must flush what fn wrote before it")
	reloaded := crdt.New()
	require.NoError(t, crdt.ApplyUpdateV1(reloaded, stored, nil))
	got, ok := reloaded.GetMap("m").Get("k")
	require.True(t, ok)
	assert.Equal(t, "v", got)
}

// TestUnit_CloseRoomWithin_FromOwnApply_WithPeer_Closes force-closes a room with
// a peer connected from inside its own Apply, so the peer's teardown races the
// close while that Apply is inside the room.
func TestUnit_CloseRoomWithin_FromOwnApply_WithPeer_Closes(t *testing.T) {
	srv := ygws.NewServer()
	httpSrv := httptest.NewServer(srv)
	t.Cleanup(httpSrv.Close)
	conn := dial(t, httpSrv, "room")
	drainHandshake(t, conn, crdt.New())

	var closeErr error
	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
		closeErr = srv.CloseRoomWithin("room", doc, true)
	}))
	require.NoError(t, closeErr, "a close from inside the caller's own Apply must go through with a peer connected")
	assert.Nil(t, srv.GetDoc("room"))
	awaitServerClose(t, conn)
}

// TestUnit_CloseRoomWithin_SecondApplyInFlight_ErrRoomInUse checks that only the
// calling Apply is discounted, and that the close succeeds after the second returns.
func TestUnit_CloseRoomWithin_SecondApplyInFlight_ErrRoomInUse(t *testing.T) {
	srv := ygws.NewServer()

	entered := make(chan struct{})
	release := make(chan struct{})
	var released sync.Once
	releaseSecond := func() { released.Do(func() { close(release) }) }
	// A failed assertion must not leave the second Apply blocked.
	t.Cleanup(releaseSecond)
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		_ = srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
			m := doc.GetMap("m")
			close(entered)
			<-release
			transact(func(txn *crdt.Transaction) { m.Set(txn, "second", "2") })
		})
	}()
	recv(t, entered, "the second Apply")

	var closeErr error
	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "first", "1") })
		closeErr = srv.CloseRoomWithin("room", doc, true)
	}))
	require.ErrorIs(t, closeErr, ygws.ErrRoomInUse,
		"the discount covers the calling Apply only: a second one still refuses the close")
	require.NotNil(t, srv.GetDoc("room"), "the room the second Apply is inside must still be resident")

	releaseSecond()
	recv(t, secondDone, "the second Apply to return")
	doc := srv.GetDoc("room")
	require.NotNil(t, doc)
	got, ok := doc.GetMap("m").Get("second")
	require.True(t, ok, "the second Apply's write was lost")
	assert.Equal(t, "2", got)

	var retryErr error
	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "third", "3") })
		retryErr = srv.CloseRoomWithin("room", doc, true)
	}))
	require.NoError(t, retryErr, "the refusal is transient: the close goes through once the second Apply has returned")
	assert.Nil(t, srv.GetDoc("room"))
}

// TestUnit_CloseRoomWithin_OutsideApply checks that with nobody inside, an
// escaped call closes nothing, and that a stale doc closes nothing either.
func TestUnit_CloseRoomWithin_OutsideApply(t *testing.T) {
	srv := ygws.NewServer()

	var live *crdt.Doc
	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
		live = doc
	}))

	require.ErrorIs(t, srv.CloseRoomWithin("room", live, true), ygws.ErrNotInApply,
		"with nobody inside the room, an escaped call closes nothing")
	require.NotNil(t, srv.GetDoc("room"))

	// A doc the name no longer holds names a room already out of the server.
	require.NoError(t, srv.CloseRoom("room", false))
	var staleErr error
	require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v2") })
		staleErr = srv.CloseRoomWithin("room", live, true)
	}))
	require.ErrorIs(t, staleErr, ygws.ErrRoomNotFound)
	assert.NotNil(t, srv.GetDoc("room"), "the reloaded room must survive a close aimed at its predecessor")
}

// flushGate is a persistence adapter whose first StoreUpdate signals storing
// and then waits for release.
type flushGate struct {
	storing chan struct{}
	release chan struct{}
	parked  sync.Once
	opened  sync.Once
}

func (g *flushGate) LoadDoc(string) ([]byte, error) { return nil, nil }

func (g *flushGate) StoreUpdate(string, []byte) error {
	g.parked.Do(func() {
		close(g.storing)
		<-g.release
	})
	return nil
}

// open releases the waiting StoreUpdate; later calls do nothing.
func (g *flushGate) open() { g.opened.Do(func() { close(g.release) }) }

// TestUnit_CloseRoom_ApplyStartsDuringFlush_ErrRoomInUse holds CloseRoom in
// its flush, past its first check, while an Apply enters the room, so only the
// check where the room is deleted can refuse.
func TestUnit_CloseRoom_ApplyStartsDuringFlush_ErrRoomInUse(t *testing.T) {
	for _, tc := range []struct {
		force bool
		want  error
	}{{false, ygws.ErrRoomHasPeers}, {true, ygws.ErrRoomInUse}} {
		t.Run(fmt.Sprintf("force=%v", tc.force), func(t *testing.T) {
			closeRoomApplyStartsDuringFlush(t, tc.force, tc.want)
		})
	}
}

func closeRoomApplyStartsDuringFlush(t *testing.T, force bool, want error) {
	gate := &flushGate{storing: make(chan struct{}), release: make(chan struct{})}
	srv := ygws.NewServerWithPersistence(gate)
	srv.PersistCoalesceWindow = time.Hour // the first edit waits in the batch for CloseRoom's flush
	srv.PersistCoalesceMaxWait = time.Hour
	set := func(key string) func(*crdt.Doc, func(func(*crdt.Transaction))) {
		return func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
			m := doc.GetMap("m")
			transact(func(txn *crdt.Transaction) { m.Set(txn, key, "1") })
		}
	}
	require.NoError(t, srv.Apply(context.Background(), "room", set("a")))

	inside, finish := make(chan struct{}), make(chan struct{})
	var finished sync.Once
	finishApply := func() { finished.Do(func() { close(finish) }) }
	// A failed assertion must not leave CloseRoom or the second Apply blocked.
	t.Cleanup(func() { gate.open(); finishApply() })

	closed := make(chan error, 1)
	go func() { closed <- srv.CloseRoom("room", force) }()
	recv(t, gate.storing, "CloseRoom's flush")

	applied := make(chan error, 1)
	go func() {
		applied <- srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
			close(inside)
			<-finish
			set("b")(doc, transact)
		})
	}()
	recv(t, inside, "the second Apply")
	gate.open()

	require.ErrorIs(t, recv(t, closed, "CloseRoom"), want)
	finishApply()
	require.NoError(t, recv(t, applied, "the second Apply"))
	doc := srv.GetDoc("room")
	require.NotNil(t, doc, "the room the second Apply wrote must still be resident")
	_, ok := doc.GetMap("m").Get("b")
	assert.True(t, ok, "the second Apply's write was lost")
	require.NoError(t, srv.CloseRoom("room", false), "the refusal is transient: the room closes once the Apply has returned")
}

// TestUnit_Apply_RelaysToOtherNodes is the regression test for the
// zerobase-collision bug: Server.Apply's own origin sentinel
// (`origin := new(struct{})` in Apply) and AttachRelay's echo-guard sentinel
// (`sentinel := new(struct{})` in AttachRelay) are both zero-size allocations,
// which Go's runtime satisfies from the same `runtime.zerobase` address —
// so the two pointers compare equal even though they are meant to be
// distinct identities.
//
// registerRelayObservers' doc.OnUpdate observer treats any update whose
// origin == the relay's sentinel as a relay echo and drops it without
// publishing (that's the whole point of the echo guard: don't re-publish
// what just arrived FROM the relay). Because Apply's origin pointer aliases
// the relay's sentinel pointer, every Apply-driven write is misidentified as
// an echo of itself and is silently swallowed — it never reaches
// enqueueRelayOutbound, so other cluster nodes never see it. That is
// permanent cross-node divergence for every server-side write made via
// Apply, on any server with a relay attached.
//
// Before the fix this test fails: recordingRelay's syncPubs stays 0 forever
// because the observer's echo guard fires (wrongly) on Apply's own origin.
// After the fix (distinct non-zero-size sentinel types for the two origins)
// the pointers can never alias, the echo guard no longer misfires, and the
// update is published.
func TestUnit_Apply_RelaysToOtherNodes(t *testing.T) {
	relay := newRecordingRelay()
	srv := ygws.NewServer()
	require.NoError(t, srv.AttachRelay(relay))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	err := srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		m := doc.GetMap("m")
		transact(func(txn *crdt.Transaction) { m.Set(txn, "k", "v") })
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		syncPubs, _ := relay.counts()
		return syncPubs >= 1
	}, 2*time.Second, 10*time.Millisecond,
		"Server.Apply's write must be published to the relay, not swallowed by the echo guard")
}
