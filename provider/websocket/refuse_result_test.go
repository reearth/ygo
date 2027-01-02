package websocket_test

import (
	"bytes"
	"context"
	"math/rand"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/cluster"
	"github.com/reearth/ygo/crdt"
	ygws "github.com/reearth/ygo/provider/websocket"
	ygsync "github.com/reearth/ygo/sync"
)

// Tests for the pattern ExampleServer_refuseByResult shows.

func textSize(doc *crdt.Doc) int { return len(doc.GetText("t").ToString()) }

func limitedServer(t *testing.T, max int) (*resultLimit, *ygws.Server, *httptest.Server) {
	t.Helper()
	srv := ygws.NewServer()
	srv.RoomIdleTimeout = time.Minute
	limit := newResultLimit(srv, textSize, max)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return limit, srv, ts
}

// typed returns the updates of one client typing each of texts at the end.
func typed(client crdt.ClientID, texts ...string) [][]byte {
	doc := crdt.New(crdt.WithClientID(client))
	var updates [][]byte
	doc.OnUpdate(func(u []byte, _ any) { updates = append(updates, u) })
	text := doc.GetText("t")
	for _, s := range texts {
		doc.Transact(func(txn *crdt.Transaction) { text.Insert(txn, text.Len(), s, nil) })
	}
	return updates
}

// The shadow stays equal to the room while peers, Server.Apply and the relay
// write at once, and the room never passes the limit through a peer.
func TestInteg_RefuseByResult_ShadowFollowsRoom(t *testing.T) {
	limit, srv, ts := limitedServer(t, 1<<20)
	var wg sync.WaitGroup
	for c := crdt.ClientID(1); c <= 4; c++ {
		conn := dial(t, ts, "r")
		go func() { // drain
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			texts := make([]string, 100)
			for i := range texts {
				texts[i] = "ab"
			}
			updates := typed(c, texts...)
			// Out of order, so the room and the shadow both park.
			rand.New(rand.NewSource(int64(c))).Shuffle(len(updates), func(i, j int) {
				updates[i], updates[j] = updates[j], updates[i]
			})
			for _, u := range updates {
				msg := append([]byte{0}, ygsync.EncodeUpdate(u)...)
				if !assert.NoError(t, conn.WriteMessage(gws.BinaryMessage, msg)) {
					return
				}
			}
		}()
	}
	ctx := context.Background()
	for i, u := range typed(9, "x", "y", "z", "w") {
		require.NoError(t, srv.Inject(ctx, cluster.Inbound{Room: "r", Kind: cluster.KindSync, Data: u}), i)
		require.NoError(t, srv.Apply(ctx, "r", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
			text := doc.GetText("t")
			transact(func(txn *crdt.Transaction) { text.Insert(txn, 0, "s", nil) })
		}))
	}
	wg.Wait()
	room := srv.GetDoc("r")
	require.Eventually(t, func() bool { return textSize(room) == 808 }, 10*time.Second, 5*time.Millisecond)
	r := limit.room("r", room)
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.shadow != nil && bytes.Equal(crdt.EncodeStateAsUpdateV1(room, nil), crdt.EncodeStateAsUpdateV1(r.shadow, nil))
	}, 5*time.Second, 5*time.Millisecond)
}

// A refused update changes neither the room nor what another peer receives,
// and updates after it are still judged.
func TestInteg_RefuseByResult_RefusedReachesNobody(t *testing.T) {
	_, srv, ts := limitedServer(t, 10)
	watcher := dial(t, ts, "r")
	got := crdt.New()
	drainHandshake(t, watcher, got)

	u := typed(1, "12345678", "90abc")
	author := dial(t, ts, "r")
	sendUpdate(t, author, u[0])
	sendUpdate(t, author, u[1])
	_ = author.SetReadDeadline(time.Now().Add(5 * time.Second))
	var err error
	for err == nil {
		_, _, err = author.ReadMessage()
	}
	require.True(t, gws.IsCloseError(err, 4401), "%v", err)

	other := dial(t, ts, "r")
	sendUpdate(t, other, typed(2, "zz")[0])
	for textSize(got) != 10 {
		kind, payload := readOne(t, watcher, 5*time.Second)
		if kind == 0 {
			_, err := ygsync.ApplySyncMessage(got, payload, nil)
			require.NoError(t, err)
		}
	}
	room := srv.GetDoc("r")
	assert.Equal(t, crdt.EncodeStateAsUpdateV1(room, nil), crdt.EncodeStateAsUpdateV1(got, nil))
	assert.Zero(t, room.PendingStats().Items)
}

// A peer's update that lands content a relay parked is judged with it.
func TestInteg_RefuseByResult_CountsRelayParkedContent(t *testing.T) {
	_, srv, ts := limitedServer(t, 10)
	conn := dial(t, ts, "r")
	sendUpdate(t, conn, typed(2, "a")[0]) // the shadow exists from here on
	require.Eventually(t, func() bool {
		d := srv.GetDoc("r")
		return d != nil && textSize(d) == 1
	}, 5*time.Second, time.Millisecond)

	u := typed(1, "b", "0123456789")
	require.NoError(t, srv.Inject(context.Background(), cluster.Inbound{Room: "r", Kind: cluster.KindSync, Data: u[1]}))
	require.Equal(t, 1, srv.GetDoc("r").PendingStats().Items)
	sendUpdate(t, conn, u[0])
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var err error
	for err == nil {
		_, _, err = conn.ReadMessage()
	}
	require.True(t, gws.IsCloseError(err, 4401), "%v", err)
	assert.Equal(t, 1, textSize(srv.GetDoc("r")))
}

// An update the room cannot apply does not close its peer, as without the
// hook, and the next one is judged against the room again.
func TestInteg_RefuseByResult_UnappliableKeepsPeer(t *testing.T) {
	_, srv, ts := limitedServer(t, 10)
	conn := dial(t, ts, "r")
	sendUpdate(t, conn, []byte{1, 1, 1})
	sendUpdate(t, conn, typed(1, "ab")[0])
	require.Eventually(t, func() bool {
		d := srv.GetDoc("r")
		return d != nil && textSize(d) == 2
	}, 5*time.Second, time.Millisecond)
}

// An update that parks more than the default cap is still judged in a room that
// lets it park, and one past the room's own cap changes nothing.
func TestInteg_RefuseByResult_JudgesPastTheDefaultPendingCap(t *testing.T) {
	const parked = 100_001 // one past the default cap
	src := crdt.New(crdt.WithClientID(2))
	items := src.GetArray("a")
	src.Transact(func(txn *crdt.Transaction) {
		for i := 0; i <= parked; i++ {
			items.Insert(txn, 0, []any{i})
		}
	})
	waiting := crdt.EncodeStateAsUpdateV1(src, crdt.StateVector{2: 1}) // lacks the first
	over, err := crdt.MergeUpdatesV1(typed(1, "12345678901")[0], waiting)
	require.NoError(t, err)

	for _, tt := range []struct {
		name    string
		setCap  func(*ygws.Server)
		refused bool
	}{
		{"server cap", func(s *ygws.Server) { s.MaxPendingItems = 2 * parked }, true},
		{"document cap", func(s *ygws.Server) {
			s.OnLoadDocument = func(_ context.Context, _ string, doc *crdt.Doc) error {
				doc.SetMaxPendingItems(2 * parked)
				return nil
			}
		}, true},
		{"default cap", func(*ygws.Server) {}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, srv, ts := limitedServer(t, 10)
			tt.setCap(srv)
			conn := dial(t, ts, "r")
			sendUpdate(t, conn, over)
			if tt.refused {
				_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
				var err error
				for err == nil {
					_, _, err = conn.ReadMessage()
				}
				require.True(t, gws.IsCloseError(err, 4401), "%v", err)
			}
			sendUpdate(t, dial(t, ts, "r"), typed(3, "ok")[0])
			require.Eventually(t, func() bool { return textSize(srv.GetDoc("r")) >= 2 }, 10*time.Second, 5*time.Millisecond)
			assert.Equal(t, "ok", srv.GetDoc("r").GetText("t").ToString())
			assert.Zero(t, srv.GetDoc("r").PendingStats().Items)
		})
	}
}

// A late unload notification leaves a loaded room's shadow alone and drops
// those of documents no longer loaded.
func TestInteg_RefuseByResult_ForgetKeepsTheLoadedRoom(t *testing.T) {
	limit, srv, ts := limitedServer(t, 10)
	sendUpdate(t, dial(t, ts, "r"), typed(1, "ab")[0])
	require.Eventually(t, func() bool {
		d := srv.GetDoc("r")
		return d != nil && textSize(d) == 2
	}, 5*time.Second, time.Millisecond)
	live := limit.room("r", srv.GetDoc("r"))
	limit.room("r", crdt.New())
	limit.forget("r")
	assert.Len(t, limit.rooms, 1)
	assert.Same(t, live, limit.room("r", srv.GetDoc("r")))
}

func TestUnit_ListSize_ReadsEveryIntegerYjsSends(t *testing.T) {
	for _, start := range []any{int64(3_000_000_000), float64(3_000_000_000)} {
		doc := crdt.New()
		list, items := doc.GetMap("list"), doc.GetArray("items")
		doc.Transact(func(txn *crdt.Transaction) {
			list.Set(txn, "start", start)
			items.Push(txn, []any{"item"})
		})
		assert.Equal(t, len("3000000000. item\n"), listSize(doc), "%T", start)
	}
}
