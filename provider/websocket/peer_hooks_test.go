package websocket

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/encoding"
)

type peerHookRequestKey struct{}

func peerHookRequest(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), peerHookRequestKey{}, r.URL.Query().Get("peer")))
}

func peerHookRequestID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(peerHookRequestKey{}).(string)
	return id
}

// Record the request context as the peer's identity so the test can match it
// to the context a hook receives.
func peerHookAuthorize(r *http.Request) (ConnectionConfig, bool) {
	return ConnectionConfig{Identity: r.Context()}, true
}

// The leave hook receives the request context and the join hook one derived
// from it, so match the request ID both carry. Each test request has its own.
func peerHookServes(p *peer, ctx context.Context) bool {
	request, _ := p.identity.(context.Context)
	id := peerHookRequestID(ctx)
	return id != "" && peerHookRequestID(request) == id
}

// Take the same locks as the peer add/remove path. TryLock reports a lock
// held by the caller without hanging its connection or the test cleanup.
func peerHookMembership(t *testing.T, srv *Server, ctx context.Context, name string) (count int, present bool) {
	t.Helper()
	if !srv.rmu.TryLock() { // An exclusive lock also detects a held read lock.
		t.Error("peer hook ran with the server room map locked")
		return -1, false
	}
	rm := srv.rooms[name]
	srv.rmu.Unlock()
	if rm == nil {
		t.Errorf("peer hook ran with room %q absent from the server", name)
		return -1, false
	}
	if !rm.mu.TryLock() {
		t.Error("peer hook ran with the room locked")
		return -1, false
	}
	defer rm.mu.Unlock()
	for p := range rm.peers {
		if peerHookServes(p, ctx) {
			return len(rm.peers), true
		}
	}
	return len(rm.peers), false
}

func waitPeerHookValue[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// CloseRoom does not wait for ServeHTTP to return. Signal
// completion for each handler so the tests can check final hook counts.
func newPeerHookHTTPServer(t *testing.T, srv *Server) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	done := make(chan struct{}, 2) // These tests open at most two sockets.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.ServeHTTP(w, peerHookRequest(r))
		done <- struct{}{}
	}))
	t.Cleanup(ts.Close)
	return ts, done
}

func shutdownPeerHookServer(t *testing.T, srv *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, srv.Shutdown(ctx))
}

func requirePeerHookSocketClosed(t *testing.T, conn *gws.Conn) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, _, err := conn.ReadMessage()
	var closed *gws.CloseError
	require.ErrorAs(t, err, &closed, "expected the server to close the socket")
}

// A reply to an awareness query shows the server still serves the socket.
func requirePeerHookSocketOpen(t *testing.T, conn *gws.Conn) {
	t.Helper()
	query := encoding.EncodeBytes(func(enc *encoding.Encoder) { enc.WriteVarUint(msgQueryAwareness) })
	require.NoError(t, conn.WriteMessage(gws.BinaryMessage, query))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, _, err := conn.ReadMessage()
	require.NoError(t, err, "expected the server to answer on the socket")
}

// Unlike peerHookMembership, this waits for the locks, so a test can poll it.
func peerHookPeer(srv *Server, ctx context.Context, name string) *peer {
	srv.rmu.RLock()
	rm := srv.rooms[name]
	srv.rmu.RUnlock()
	if rm == nil {
		return nil
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	for p := range rm.peers {
		if peerHookServes(p, ctx) {
			return p
		}
	}
	return nil
}

func TestOnPeerJoinRunsOnceThePeerIsInTheRoom(t *testing.T) {
	t.Run("registered peers survive hook panic", func(t *testing.T) {
		srv := NewServer()
		srv.Authorize = peerHookAuthorize
		var calls, firstCalls atomic.Int32
		srv.OnFirstPeer = func(ctx context.Context, name string) {
			firstCalls.Add(1)
			assert.Equal(t, "room", name)
			assert.Equal(t, "first", peerHookRequestID(ctx))
		}
		joined := make(chan struct{}, 2)
		srv.OnPeerJoin = func(ctx context.Context, info PeerInfo) {
			name := info.Room
			defer func() { joined <- struct{}{} }()
			call := calls.Add(1)
			assert.EqualValues(t, 1, firstCalls.Load(), "OnFirstPeer must run before OnPeerJoin")
			assert.Equal(t, "room", name)
			wantID := "first"
			if call == 2 {
				wantID = "second"
			}
			assert.Equal(t, wantID, peerHookRequestID(ctx))
			count, present := peerHookMembership(t, srv, ctx, name)
			assert.True(t, present, "joining peer is not registered")
			assert.Equal(t, int(call), count)
			panic("join hook panic")
		}
		ts, done := newPeerHookHTTPServer(t, srv)

		for i, id := range []string{"first", "second"} {
			conn := dialRoomInternal(t, ts, "room?peer="+id)
			drainHandshakeFrames(t, conn)
			// The join hook runs beside the handshake. Wait for it before the
			// next peer joins, so each hook sees a known peer count.
			waitPeerHookValue(t, joined, "the join hook for "+id)
			require.EqualValues(t, i+1, calls.Load())
			// A reply after the hook panicked proves the connection survived it.
			requirePeerHookSocketOpen(t, conn)
		}
		shutdownPeerHookServer(t, srv)
		waitPeerHookValue(t, done, "first handler to return")
		waitPeerHookValue(t, done, "second handler to return")
		require.EqualValues(t, 2, calls.Load())
	})

	t.Run("rejected requests", func(t *testing.T) {
		testPeerHookRejections(t, func(srv *Server, hook func(context.Context, PeerInfo)) {
			srv.OnPeerJoin = hook
		})
	})
}

func TestOnPeerJoinMayCloseItsRoom(t *testing.T) {
	srv := NewServer()
	// The hooks report through channels and atomics, not t: a join hook that
	// never returns must not use t after the test fails.
	joinErr := make(chan error, 1)
	var joinReturned atomic.Bool
	left := make(chan bool, 2)
	var leaves atomic.Int32
	srv.OnPeerJoin = func(_ context.Context, info PeerInfo) {
		name := info.Room
		defer joinReturned.Store(true)
		joinErr <- srv.CloseRoom(name, true)
	}
	srv.OnPeerLeave = func(ctx context.Context, info PeerInfo) {
		name := info.Room
		leaves.Add(1)
		assert.Equal(t, "room", name)
		assert.Equal(t, "peer", peerHookRequestID(ctx))
		left <- joinReturned.Load()
	}
	ts, done := newPeerHookHTTPServer(t, srv)

	conn := dialRoomInternal(t, ts, "room?peer=peer")
	require.NoError(t, waitPeerHookValue(t, joinErr, "CloseRoom in the join hook to return"))
	// The handshake can send frames before CloseRoom closes the socket.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	var err error
	for err == nil {
		_, _, err = conn.ReadMessage()
	}
	var closed *gws.CloseError
	require.ErrorAs(t, err, &closed, "expected the server to close the socket")
	require.True(t, waitPeerHookValue(t, left, "OnPeerLeave"), "OnPeerLeave started before OnPeerJoin returned")
	waitPeerHookValue(t, done, "handler to return")
	require.EqualValues(t, 1, leaves.Load())
	require.Nil(t, srv.GetDoc("room"))
	shutdownPeerHookServer(t, srv)
}

// Another peer's update still being applied makes the close wait for the closed
// peers to leave the room, the hook's own peer included.
func TestOnPeerJoinMayCloseItsRoomWhileAnUpdateApplies(t *testing.T) {
	start := make(chan struct{})
	closed := make(chan error, 1)
	var joins atomic.Int32
	s, store, url := newLogServer(t, func(s *Server) {
		s.OnPeerJoin = func(context.Context, PeerInfo) {
			if joins.Add(1) == 1 {
				<-start
				closed <- s.CloseRoom("r", true)
			}
		}
	})
	dialAndEdit(t, url, "a", 1)
	require.True(t, waitFor(func() bool {
		rm := residentRoom(s, "r")
		return rm != nil && rm.doc.GetText("t").ToString() == "a"
	}))
	applying, releaseApply := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseApply) })
	defer release()
	var once sync.Once
	residentRoom(s, "r").doc.OnUpdate(func([]byte, any) { once.Do(func() { close(applying); <-releaseApply }) })
	flushing, releaseFlush := store.holdNextStore(t)
	close(start)
	awaitStore(t, flushing)
	late := dialAndEdit(t, url, "b", 2)
	waitPeerHookValue(t, applying, "the late peer's update to be applied")
	releaseFlush()
	// The close reaches its wait once it has closed the late peer.
	require.NoError(t, late.SetReadDeadline(time.Now().Add(5*time.Second)))
	for {
		if _, _, err := late.ReadMessage(); err != nil {
			break
		}
	}
	release()
	require.NoError(t, waitPeerHookValue(t, closed, "CloseRoom in the join hook to return"))
}

func TestOnPeerJoinContextEndsWithTheConnection(t *testing.T) {
	srv := NewServer()
	requests := make(chan context.Context, 1)
	srv.Authorize = func(r *http.Request) (ConnectionConfig, bool) {
		requests <- r.Context()
		return peerHookAuthorize(r)
	}
	// The join hook reports through channels and atomics, not t: a join hook
	// that never returns must not use t after the test fails.
	joining := make(chan struct{}, 1)
	joinEnded := make(chan string, 1)
	var joinReturned atomic.Bool
	left := make(chan bool, 2)
	var leaves atomic.Int32
	srv.OnPeerJoin = func(ctx context.Context, _ PeerInfo) {
		defer joinReturned.Store(true)
		joining <- struct{}{}
		<-ctx.Done()
		joinEnded <- peerHookRequestID(ctx)
	}
	srv.OnPeerLeave = func(ctx context.Context, info PeerInfo) {
		name := info.Room
		leaves.Add(1)
		assert.Equal(t, "room", name)
		assert.Equal(t, "peer", peerHookRequestID(ctx))
		require.NoError(t, ctx.Err(), "the end of the connection cancelled the leave hook's context")
		left <- joinReturned.Load()
	}
	ts, done := newPeerHookHTTPServer(t, srv)

	conn := dialRoomInternal(t, ts, "room?peer=peer")
	request := waitPeerHookValue(t, requests, "the request to be authorized")
	waitPeerHookValue(t, joining, "the join hook to start")
	drainHandshakeFrames(t, conn)
	requirePeerHookSocketOpen(t, conn)
	require.NotNil(t, peerHookPeer(srv, request, "room"), "joining peer is not registered")
	select {
	case <-joinEnded:
		t.Fatal("the join hook's context ended while the connection was open")
	default:
	}

	require.NoError(t, conn.Close())
	require.Equal(t, "peer", waitPeerHookValue(t, joinEnded, "the join hook's context to end with the connection"),
		"the join hook's context lost the request's values")
	require.True(t, waitPeerHookValue(t, left, "OnPeerLeave"), "OnPeerLeave started before OnPeerJoin returned")
	waitPeerHookValue(t, done, "handler to return")
	require.Nil(t, peerHookPeer(srv, request, "room"), "the peer is still in the room")
	require.Nil(t, srv.GetDoc("room"), "the room should be evicted once the peer leaves")
	shutdownPeerHookServer(t, srv)
	require.EqualValues(t, 1, leaves.Load())
}

func TestOnPeerLeaveRunsOnceThePeerIsRemoved(t *testing.T) {
	t.Run("disconnect before last-peer flush", func(t *testing.T) {
		store := newBlockingAdapter()
		releaseStore := sync.OnceFunc(func() { close(store.release) })
		defer releaseStore()
		srv := NewServerWithPersistence(store)
		srv.Authorize = peerHookAuthorize
		// Keep the edit pending until the last peer disconnects.
		srv.PersistCoalesceWindow = time.Hour
		srv.PersistCoalesceMaxWait = time.Hour
		left := make(chan string, 2)
		last := make(chan string, 1)
		var calls atomic.Int32
		srv.OnPeerLeave = func(ctx context.Context, info PeerInfo) {
			name := info.Room
			calls.Add(1)
			assert.Equal(t, "room", name)
			id := peerHookRequestID(ctx)
			count, present := peerHookMembership(t, srv, ctx, name)
			assert.False(t, present, "departing peer is still registered")
			wantCount := 0
			if id == "first" {
				wantCount = 1
			}
			assert.Equal(t, wantCount, count)
			select {
			case <-store.blocked:
				t.Error("OnPeerLeave ran after StoreUpdate started")
			default:
			}
			select {
			case left <- id:
			default:
				t.Error("unexpected extra OnPeerLeave call")
			}
			panic("leave hook panic")
		}
		srv.OnLastPeer = func(_ context.Context, name string) {
			select {
			case last <- name:
			default:
				t.Error("unexpected extra OnLastPeer call")
			}
		}
		ts, done := newPeerHookHTTPServer(t, srv)

		first := dialRoomInternal(t, ts, "room?peer=first")
		drainHandshakeFrames(t, first)
		second := dialRoomInternal(t, ts, "room?peer=second")
		drainHandshakeFrames(t, second)

		require.NoError(t, first.Close())
		require.Equal(t, "first", waitPeerHookValue(t, left, "the first peer to leave"))
		waitPeerHookValue(t, done, "first handler to return")

		require.NoError(t, srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
			text := doc.GetText("text")
			transact(func(txn *crdt.Transaction) { text.Insert(txn, 0, "pending", nil) })
		}))
		select {
		case <-store.blocked:
			t.Fatal("persistence started before the last peer disconnected")
		default:
		}
		require.NoError(t, second.Close())
		waitPeerHookValue(t, store.blocked, "StoreUpdate to start")
		select {
		case id := <-left:
			require.Equal(t, "second", id)
		default:
			t.Fatal("StoreUpdate started before OnPeerLeave")
		}
		select {
		case <-last:
			t.Fatal("OnLastPeer ran before StoreUpdate finished")
		default:
		}

		releaseStore()
		require.Equal(t, "room", waitPeerHookValue(t, last, "OnLastPeer after the flush"))
		waitPeerHookValue(t, done, "second handler to return")
		shutdownPeerHookServer(t, srv)
		require.EqualValues(t, 2, calls.Load())
		require.Nil(t, srv.GetDoc("room"), "the room should be evicted despite the leave hook panic")
	})

	for _, mode := range []string{"forced room close", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			srv := NewServer()
			var calls atomic.Int32
			srv.OnPeerLeave = func(ctx context.Context, info PeerInfo) {
				name := info.Room
				calls.Add(1)
				assert.Equal(t, "room", name)
				assert.Equal(t, "peer", peerHookRequestID(ctx))
			}
			ts, done := newPeerHookHTTPServer(t, srv)
			conn := dialRoomInternal(t, ts, "room?peer=peer")
			drainHandshakeFrames(t, conn)
			if mode == "forced room close" {
				require.NoError(t, srv.CloseRoom("room", true))
				require.Nil(t, srv.GetDoc("room"))
			} else {
				shutdownPeerHookServer(t, srv)
			}
			requirePeerHookSocketClosed(t, conn)
			waitPeerHookValue(t, done, "handler to return")
			require.EqualValues(t, 1, calls.Load())
		})
	}

	t.Run("not before the join hook returns", func(t *testing.T) {
		srv := NewServer()
		srv.Authorize = peerHookAuthorize
		joining := make(chan context.Context, 1)
		release := make(chan struct{})
		releaseJoin := sync.OnceFunc(func() { close(release) })
		defer releaseJoin()
		var joinReturned atomic.Bool
		left := make(chan bool, 2)
		var calls atomic.Int32
		srv.OnPeerJoin = func(ctx context.Context, _ PeerInfo) {
			defer joinReturned.Store(true)
			joining <- ctx
			<-release
		}
		srv.OnPeerLeave = func(ctx context.Context, info PeerInfo) {
			name := info.Room
			calls.Add(1)
			assert.Equal(t, "room", name)
			assert.Equal(t, "peer", peerHookRequestID(ctx))
			left <- joinReturned.Load()
		}
		ts, done := newPeerHookHTTPServer(t, srv)

		conn := dialRoomInternal(t, ts, "room?peer=peer")
		ctx := waitPeerHookValue(t, joining, "the join hook to start")
		p := peerHookPeer(srv, ctx, "room")
		require.NotNil(t, p, "joining peer is not registered")
		require.NoError(t, conn.Close())
		// handleDisconnect marks the peer closed when the teardown starts.
		require.Eventually(t, func() bool {
			p.wmu.Lock()
			defer p.wmu.Unlock()
			return p.closed
		}, 5*time.Second, 10*time.Millisecond, "the server did not tear the connection down")
		waitPeerHookValue(t, p.left, "the peer to leave the room")
		// Its teardown waits for the join hook, which keeps the room resident.
		require.Never(t, func() bool { return len(left) > 0 || residentRoom(srv, "room") == nil },
			100*time.Millisecond, 10*time.Millisecond, "the teardown did not wait for the join hook")
		select {
		case <-left:
			t.Fatal("OnPeerLeave started before OnPeerJoin returned")
		case <-done:
			t.Fatal("ServeHTTP returned before OnPeerJoin returned")
		default:
		}

		releaseJoin()
		require.True(t, waitPeerHookValue(t, left, "OnPeerLeave"), "OnPeerLeave started before OnPeerJoin returned")
		waitPeerHookValue(t, done, "handler to return")
		require.Nil(t, peerHookPeer(srv, ctx, "room"), "the peer is still in the room")
		require.Nil(t, srv.GetDoc("room"), "the room should be evicted once the peer leaves")
		shutdownPeerHookServer(t, srv)
		require.EqualValues(t, 1, calls.Load())
	})

	t.Run("rejected requests", func(t *testing.T) {
		testPeerHookRejections(t, func(srv *Server, hook func(context.Context, PeerInfo)) {
			srv.OnPeerLeave = hook
		})
	})
}

func testPeerHookRejections(t *testing.T, setHook func(*Server, func(context.Context, PeerInfo))) {
	t.Helper()
	for _, tc := range []struct {
		name   string
		room   string
		status int
		body   string
	}{
		{"Authorize", "room", http.StatusUnauthorized, "unauthorized\n"},
		{"AuthFunc", "room", http.StatusUnauthorized, "unauthorized\n"},
		{"load failure", "room", http.StatusInternalServerError, "room unavailable\n"},
		{"room cap", "room", http.StatusServiceUnavailable, "room full\n"},
		{"server cap", "other-room", http.StatusServiceUnavailable, "too many connections\n"},
		{"failed upgrade", "room", http.StatusBadRequest, "Bad Request\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer()
			switch tc.name {
			case "Authorize":
				srv.Authorize = func(*http.Request) (ConnectionConfig, bool) { return ConnectionConfig{}, false }
			case "AuthFunc":
				srv.AuthFunc = func(*http.Request) bool { return false }
			case "load failure":
				store := newBlockingLoadAdapter()
				store.setErr(tc.room, errors.New("load failed"))
				srv = NewServerWithPersistence(store)
			case "room cap":
				srv.MaxPeersPerRoom = 1
			case "server cap":
				srv.MaxConnections = 1
			}
			var calls atomic.Int32
			setHook(srv, func(ctx context.Context, info PeerInfo) {
				name := info.Room
				calls.Add(1)
				assert.Equal(t, "room", name)
				assert.Equal(t, "incumbent", peerHookRequestID(ctx), "a rejected request ran a peer hook")
			})
			var done <-chan struct{}
			if tc.name == "room cap" || tc.name == "server cap" {
				var ts *httptest.Server
				ts, done = newPeerHookHTTPServer(t, srv)
				conn := dialRoomInternal(t, ts, "room?peer=incumbent")
				drainHandshakeFrames(t, conn)
			}

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, peerHookRequest(httptest.NewRequest(http.MethodGet, "/"+tc.room+"?peer=rejected", nil)))
			require.Equal(t, tc.status, w.Code)
			require.Equal(t, tc.body, w.Body.String())
			shutdownPeerHookServer(t, srv)
			wantCalls := 0
			if done != nil {
				waitPeerHookValue(t, done, "incumbent handler to return")
				wantCalls = 1
			}
			require.EqualValues(t, wantCalls, calls.Load())
		})
	}

	t.Run("eviction before registration", func(t *testing.T) {
		srv := NewServer()
		var calls atomic.Int32
		setHook(srv, func(context.Context, PeerInfo) { calls.Add(1) })
		srv.upgrader.CheckOrigin = func(*http.Request) bool {
			// Remove the room during the upgrade, before the handler's final
			// check that it still matches the room in the server map.
			srv.rmu.Lock()
			rm := srv.rooms["room"]
			delete(srv.rooms, "room")
			srv.rmu.Unlock()
			assert.NotNil(t, rm, "Upgrade must begin after room lookup")
			return true
		}
		ts, done := newPeerHookHTTPServer(t, srv)

		conn := dialRoomInternal(t, ts, "room?peer=rejected")
		requirePeerHookSocketClosed(t, conn)
		waitPeerHookValue(t, done, "rejected handler to return")
		shutdownPeerHookServer(t, srv)
		require.Zero(t, calls.Load())
	})
}

// OnPeerJoin has the identity Authorize gave, OnPeerLeave the one a token
// replaced it with, and both name the peer as OnPeerUpdate's Origin does.
func TestOnPeerHooksIdentifyThePeer(t *testing.T) {
	srv := NewServer()
	srv.Authorize = func(*http.Request) (ConnectionConfig, bool) {
		return ConnectionConfig{Identity: "request"}, true
	}
	srv.OnTokenAuth = func(string, string) (ConnectionConfig, error) {
		return ConnectionConfig{Identity: "token"}, nil
	}
	joined, left := make(chan PeerInfo, 1), make(chan PeerInfo, 1)
	srv.OnPeerJoin = func(_ context.Context, info PeerInfo) { joined <- info }
	srv.OnPeerLeave = func(_ context.Context, info PeerInfo) { left <- info }
	ts := httptest.NewServer(srv)
	defer ts.Close()
	conn, _, err := gws.DefaultDialer.Dial("ws"+ts.URL[len("http"):]+"/r", nil)
	require.NoError(t, err)
	join := <-joined
	require.NoError(t, conn.WriteMessage(gws.BinaryMessage, encoding.EncodeBytes(func(e *encoding.Encoder) {
		e.WriteVarUint(msgAuth)
		e.WriteVarUint(0)
		e.WriteVarString("tok")
	})))
	require.NoError(t, conn.WriteMessage(gws.CloseMessage, gws.FormatCloseMessage(gws.CloseNormalClosure, "")))
	leave := <-left
	_ = conn.Close()
	assert.Equal(t, "r", join.Room)
	assert.Equal(t, "request", join.Identity)
	assert.NotNil(t, join.Origin)
	assert.Equal(t, PeerInfo{Room: "r", Origin: join.Origin, Identity: "token"}, leave)
}
