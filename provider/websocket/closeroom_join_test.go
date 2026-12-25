package websocket_test

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
	ygws "github.com/reearth/ygo/provider/websocket"
)

// blockingFirstStore is a PersistenceAdapter whose first StoreUpdate blocks
// until unblock is called. CloseRoom flushes the room's pending batch after it
// has taken the room's peer list and before it removes the room from the
// server's map, so holding that flush holds CloseRoom inside that window.
type blockingFirstStore struct {
	first   sync.Once
	entered chan struct{}
	release chan struct{}
	unblock func()
}

func newBlockingFirstStore() *blockingFirstStore {
	s := &blockingFirstStore{entered: make(chan struct{}), release: make(chan struct{})}
	s.unblock = sync.OnceFunc(func() { close(s.release) })
	return s
}

func (s *blockingFirstStore) LoadDoc(string) ([]byte, error) { return nil, nil }

func (s *blockingFirstStore) StoreUpdate(string, []byte) error {
	s.first.Do(func() {
		close(s.entered)
		<-s.release
	})
	return nil
}

func insertText(t *testing.T, srv *ygws.Server, text string) {
	t.Helper()
	require.NoError(t, srv.Apply(context.Background(), "room",
		func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
			txt := doc.GetText("t")
			transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, text, nil) })
		}))
}

// requireClosedByServer requires that the server has already closed conn: the
// read ends with the connection, not at its deadline.
func requireClosedByServer(t *testing.T, conn *gws.Conn, msg string) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err := conn.ReadMessage()
	require.Error(t, err)
	var netErr net.Error
	assert.False(t, errors.As(err, &netErr) && netErr.Timeout(), msg)
}

// The peer joins during CloseRoom's flush, after CloseRoom took the room's
// peer list and before it removes the room from the server's map.
func TestUnit_CloseRoom_PeerJoinsWhileClosing(t *testing.T) {
	for _, tc := range []struct {
		name        string
		force       bool
		initialPeer bool
	}{
		{name: "force", force: true},
		{name: "force with initial peer", force: true, initialPeer: true},
		{name: "no force", force: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newBlockingFirstStore()
			t.Cleanup(store.unblock)
			srv := ygws.NewServerWithPersistence(store)
			// Keep the edit below pending until CloseRoom flushes it.
			srv.PersistCoalesceWindow = time.Minute
			ts := httptest.NewServer(srv)
			t.Cleanup(ts.Close)

			// A room with an edit that is not stored yet.
			insertText(t, srv, "before")
			var initial *gws.Conn
			if tc.initialPeer {
				initial = dial(t, ts, "room")
				drainHandshake(t, initial, crdt.New())
			}

			closed := make(chan error, 1)
			go func() { closed <- srv.CloseRoom("room", tc.force) }()
			select {
			case <-store.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("CloseRoom did not flush the room's pending edit")
			}

			// CloseRoom is in its flush: it has the room's peer list, and the
			// room is still in the server's map. The server sends the handshake
			// only after the peer is in the room's peers.
			conn := dial(t, ts, "room")
			drainHandshake(t, conn, crdt.New())

			store.unblock()
			var err error
			select {
			case err = <-closed:
			case <-time.After(5 * time.Second):
				t.Fatal("CloseRoom did not return")
			}

			if !tc.force {
				require.ErrorIs(t, err, ygws.ErrRoomHasPeers)
				require.NotNil(t, srv.GetDoc("room"), "CloseRoom without force must leave a room that has a peer open")
				// The peer is on the live room: an edit reaches it.
				insertText(t, srv, "after")
				outerType, _ := readOne(t, conn, 2*time.Second)
				assert.Equal(t, uint64(0), outerType, "the peer must receive the edit as a sync message")
				return
			}

			require.NoError(t, err)
			assert.Nil(t, srv.GetDoc("room"), "CloseRoom must remove the room")
			if initial != nil {
				requireClosedByServer(t, initial,
					"the peer connected before CloseRoom ran is still connected to the room CloseRoom removed")
			}
			requireClosedByServer(t, conn,
				"the peer that joined while CloseRoom ran is still connected to the room CloseRoom removed")
		})
	}
}

func TestUnit_CloseRoomContext_CancelDuringFlush(t *testing.T) {
	for _, cancelWaits := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "cancel waits"}[cancelWaits], func(t *testing.T) {
			store := newBlockingFirstStore()
			srv := ygws.NewServerWithPersistence(store)
			srv.PersistCoalesceWindow = time.Minute
			srv.CancelRoomCloseWaits = cancelWaits
			t.Cleanup(func() {
				store.unblock()
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				require.NoError(t, srv.Shutdown(ctx))
			})
			insertText(t, srv, "before closing")
			doc := srv.GetDoc("room")
			require.NotNil(t, doc)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			closed := make(chan error, 1)
			go func() { closed <- srv.CloseRoomContext(ctx, "room", true) }()
			select {
			case <-store.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("the close did not reach the blocked flush")
			}
			cancel()
			if cancelWaits {
				select {
				case err := <-closed:
					require.ErrorIs(t, err, context.Canceled)
				case <-time.After(2 * time.Second):
					t.Fatal("the close did not cancel while the flush was blocked")
				}
				require.Same(t, doc, srv.GetDoc("room"))
				store.unblock()
				require.NoError(t, srv.CloseRoom("room", true))
			} else {
				select {
				case err := <-closed:
					t.Fatalf("default close returned before its flush: %v", err)
				case <-time.After(50 * time.Millisecond):
				}
				store.unblock()
				select {
				case err := <-closed:
					require.NoError(t, err)
				case <-time.After(2 * time.Second):
					t.Fatal("the default close did not finish after the flush")
				}
			}
			require.Nil(t, srv.GetDoc("room"))
		})
	}
}
