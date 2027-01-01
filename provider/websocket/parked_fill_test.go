package websocket_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/cluster"
	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/persistence"
	ygws "github.com/reearth/ygo/provider/websocket"
	ygsync "github.com/reearth/ygo/sync"
)

// countingRelay records the KindSync updates published through it.
type countingRelay struct {
	*cluster.MemRelay
	mu        sync.Mutex
	published [][]byte
}

func (r *countingRelay) Publish(ctx context.Context, out cluster.Outbound) error {
	if out.Kind == cluster.KindSync {
		r.mu.Lock()
		r.published = append(r.published, out.Data)
		r.mu.Unlock()
	}
	return r.MemRelay.Publish(ctx, out)
}

func (r *countingRelay) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.published)
}

// twoNodes starts two servers joined by one relay.
// With a store, both persist to it under PersistLocalOnly.
func twoNodes(t *testing.T, store *persistence.LegacyAdapter) (relay *countingRelay, a, b *ygws.Server, tsA, tsB *httptest.Server) {
	t.Helper()
	relay = &countingRelay{MemRelay: cluster.NewMemRelay(cluster.WithBufferSize(1024))}
	t.Cleanup(func() { _ = relay.Close() })
	start := func() (*ygws.Server, *httptest.Server) {
		srv := ygws.NewServer()
		if store != nil {
			srv = ygws.NewServerWithPersistence(store)
			srv.PersistLocalOnly = true
			srv.PersistCoalesceWindow = -1
		}
		srv.HocuspocusFraming = true
		require.NoError(t, srv.AttachRelay(relay))
		ts := httptest.NewServer(srv)
		t.Cleanup(ts.Close)
		return srv, ts
	}
	a, tsA = start()
	b, tsB = start()
	return relay, a, b, tsA, tsB
}

// gapPair returns "ab" and the "cd" typed after it, as two updates of client 7.
func gapPair() (first, second []byte) {
	writer := crdt.New(crdt.WithClientID(7))
	first = textUpdate(writer, "ab")
	sv := writer.StateVector()
	text := writer.GetText("t")
	writer.Transact(func(txn *crdt.Transaction) { text.Insert(txn, 2, "cd", nil) })
	return first, crdt.EncodeStateAsUpdateV1(writer, sv)
}

func sendApplied(t *testing.T, conn *gws.Conn, update []byte) {
	t.Helper()
	hpSend(t, conn, "room", tagSync, ygsync.EncodeUpdate(update))
	require.Equal(t, []uint64{1}, syncStatuses(t, conn, "room"))
}

func eventuallyText(t *testing.T, srv *ygws.Server, want, who string) {
	t.Helper()
	assert.Eventually(t, func() bool { return srv.GetDoc("room").GetText("t").ToString() == want },
		2*time.Second, 5*time.Millisecond, who)
}

// A relayed update that fills a gap lands content parked on this node only, so
// this node publishes it, once.
func TestInteg_ParkedFill_RelayedFillReachesTheOtherNodes(t *testing.T) {
	for name, store := range map[string]*persistence.LegacyAdapter{
		"no store":         nil,
		"PersistLocalOnly": persistence.NewLegacyAdapter(persistence.NewMemoryPersistence()),
	} {
		t.Run(name, func(t *testing.T) {
			relay, a, b, tsA, tsB := twoNodes(t, store)
			onA := hpDial(t, tsA, "room", false, crdt.New())
			onB := hpDial(t, tsB, "room", false, crdt.New())
			first, second := gapPair()

			sendApplied(t, onA, second)
			require.Equal(t, 1, a.GetDoc("room").PendingStats().Items)
			sendApplied(t, onB, first)

			eventuallyText(t, a, "abcd", "node A")
			eventuallyText(t, b, "abcd", "node B")
			assert.Never(t, func() bool { return relay.count() > 2 }, 100*time.Millisecond, 10*time.Millisecond,
				"the fill and what it drained, and no echo of either")
			if store != nil {
				require.Eventually(t, func() bool {
					state, err := store.LoadDoc("room")
					stored := crdt.New()
					return err == nil && crdt.ApplyUpdateV1(stored, state, nil) == nil &&
						stored.GetText("t").ToString() == "abcd"
				}, 2*time.Second, 5*time.Millisecond, "the shared store")
			}
		})
	}
}

// Deletes parked on one node reach the others the same way.
func TestInteg_ParkedFill_RelayedFillPublishesParkedDeletes(t *testing.T) {
	_, a, b, tsA, tsB := twoNodes(t, nil)
	onA := hpDial(t, tsA, "room", false, crdt.New())
	onB := hpDial(t, tsB, "room", false, crdt.New())
	writer := crdt.New(crdt.WithClientID(7))
	first := textUpdate(writer, "abcd")
	sv := writer.StateVector()
	text := writer.GetText("t")
	writer.Transact(func(txn *crdt.Transaction) { text.Delete(txn, 1, 2) })

	sendApplied(t, onA, crdt.EncodeStateAsUpdateV1(writer, sv))
	require.Equal(t, 1, a.GetDoc("room").PendingStats().DeleteRanges)
	sendApplied(t, onB, first)

	eventuallyText(t, a, "ad", "node A")
	eventuallyText(t, b, "ad", "node B")
}

// A relayed fill that fails partway can leave the drain to a later relayed
// update, which then publishes what it drains.
func TestInteg_ParkedFill_ADrainAfterAFailedRelayedFillIsPublished(t *testing.T) {
	relay := &countingRelay{MemRelay: cluster.NewMemRelay()}
	t.Cleanup(func() { _ = relay.Close() })
	srv, ts := hocuspocusServer(t, func(srv *ygws.Server) { require.NoError(t, srv.AttachRelay(relay)) })
	conn := hpDial(t, ts, "room", false, crdt.New())

	writer := crdt.New(crdt.WithClientID(7))
	text := writer.GetText("t")
	writer.Transact(func(txn *crdt.Transaction) {
		text.Insert(txn, 0, "abx", nil)
		text.Delete(txn, 2, 1)
	})
	fill := crdt.EncodeStateAsUpdateV1(writer, nil)
	sv := writer.StateVector()
	writer.Transact(func(txn *crdt.Transaction) { text.Insert(txn, 2, "cd", nil) })
	sendApplied(t, conn, crdt.EncodeStateAsUpdateV1(writer, sv))

	inject := func(update []byte) error {
		return srv.Inject(context.Background(), cluster.Inbound{Room: "room", Kind: cluster.KindSync, Data: update})
	}
	require.Error(t, inject(fill[:len(fill)-1]))
	require.NoError(t, inject(textUpdateIn("other", crdt.New(crdt.WithClientID(8)))))
	require.Contains(t, srv.GetDoc("room").GetText("t").ToString(), "cd")

	assert.Eventually(t, func() bool {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		got := crdt.New()
		for _, u := range append([][]byte{fill}, relay.published...) {
			if crdt.ApplyUpdateV1(got, u, nil) != nil {
				return false
			}
		}
		return got.GetText("t").ToString() == "abcd"
	}, 2*time.Second, 5*time.Millisecond, "what another node holds")
}

// textUpdateIn returns the update doc makes by typing into the text name.
func textUpdateIn(name string, doc *crdt.Doc) []byte {
	text := doc.GetText(name)
	doc.Transact(func(txn *crdt.Transaction) { text.Insert(txn, 0, "x", nil) })
	return crdt.EncodeStateAsUpdateV1(doc, nil)
}

// Concurrent edits on both nodes, each delivered out of order, converge, and
// the relay falls silent afterwards.
func TestInteg_ParkedFill_NodesConvergeAndFallSilent(t *testing.T) {
	relay, a, b, tsA, tsB := twoNodes(t, nil)
	conns := []*gws.Conn{
		hpDial(t, tsA, "room", false, crdt.New()),
		hpDial(t, tsB, "room", false, crdt.New()),
	}
	const writers, edits = 4, 12
	docs := make([]*crdt.Doc, 0, writers)
	updates := make([][][]byte, writers)
	for w := range writers {
		doc := crdt.New(crdt.WithClientID(crdt.ClientID(100 + w)))
		m, text := doc.GetMap("m"), doc.GetText("t")
		for i := range edits {
			sv := doc.StateVector()
			doc.Transact(func(txn *crdt.Transaction) {
				m.Set(txn, "shared", i)
				text.Insert(txn, 0, string(rune('a'+i)), nil)
				if i%3 == 2 {
					text.Delete(txn, 1, 1)
				}
			})
			updates[w] = append(updates[w], crdt.EncodeStateAsUpdateV1(doc, sv))
		}
		docs = append(docs, doc)
	}
	// Each writer's even edits go to one node and its odd ones to the other,
	// last first, so each node parks what the other's fills.
	for i := edits - 1; i >= 0; i-- {
		for w := range writers {
			hpSend(t, conns[(i+w)%2], "room", tagSync, ygsync.EncodeUpdate(updates[w][i]))
		}
	}
	want := crdt.New()
	for _, d := range docs {
		require.NoError(t, crdt.ApplyUpdateV1(want, crdt.EncodeStateAsUpdateV1(d, nil), nil))
	}
	wantText := want.GetText("t").ToString()
	wantShared, _ := want.GetMap("m").Get("shared")
	for name, srv := range map[string]*ygws.Server{"A": a, "B": b} {
		doc := srv.GetDoc("room")
		require.Eventually(t, func() bool {
			shared, _ := doc.GetMap("m").Get("shared")
			return doc.GetText("t").ToString() == wantText && assert.ObjectsAreEqual(wantShared, shared) &&
				doc.PendingStats().Items == 0
		}, 5*time.Second, 5*time.Millisecond, name)
	}
	var last int
	require.Eventually(t, func() bool {
		n := relay.count()
		quiet := n == last
		last = n
		return quiet
	}, 3*time.Second, 100*time.Millisecond, "the relay never falls silent")
	t.Logf("%d updates published for %d edits", last, writers*edits)
}

// With parked content left out of the room's state, a joiner that arrives
// before the fill gets what the fill drains, whoever sends the fill.
func TestInteg_ParkedFill_AJoinerGetsWhatTheStateLeftOut(t *testing.T) {
	outOfState := func(srv *ygws.Server) {
		srv.OnLoadDocument = func(_ context.Context, _ string, doc *crdt.Doc) error {
			doc.SetParkedOutOfState(true)
			return nil
		}
	}
	first, second := gapPair()
	for name, fill := range map[string]func(t *testing.T, srv *ygws.Server, sender, joiner *gws.Conn){
		"another peer": func(t *testing.T, _ *ygws.Server, sender, _ *gws.Conn) { sendApplied(t, sender, first) },
		"the joiner": func(t *testing.T, _ *ygws.Server, _, joiner *gws.Conn) {
			hpSend(t, joiner, "room", tagSync, ygsync.EncodeUpdate(first))
		},
		"the relay": func(t *testing.T, srv *ygws.Server, _, _ *gws.Conn) {
			require.NoError(t, srv.Inject(context.Background(), cluster.Inbound{
				Room: "room", Kind: cluster.KindSync, Data: first,
			}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			relay := cluster.NewMemRelay()
			t.Cleanup(func() { _ = relay.Close() })
			srv, ts := hocuspocusServer(t, func(srv *ygws.Server) {
				outOfState(srv)
				require.NoError(t, srv.AttachRelay(relay))
			})
			sender := hpDial(t, ts, "room", false, crdt.New())
			sendApplied(t, sender, second)
			joined := crdt.New(crdt.WithClientID(9))
			joiner := hpDial(t, ts, "room", false, joined)
			require.Zero(t, joined.PendingStats().Items)

			fill(t, srv, sender, joiner)
			if name == "the joiner" {
				require.NoError(t, crdt.ApplyUpdateV1(joined, first, nil))
			}
			applyUntilPong(t, joiner, joined)
			require.Equal(t, "abcd", srv.GetDoc("room").GetText("t").ToString())
			assert.Equal(t, "abcd", joined.GetText("t").ToString())
		})
	}
}

// A drain that stops at MaxIntegrateScan goes on with the next update, and the
// joiner gets each part as it lands.
func TestInteg_ParkedFill_AJoinerGetsEachPartOfABoundedDrain(t *testing.T) {
	const l, n = 200, 4
	srv, ts := hocuspocusServer(t, func(srv *ygws.Server) {
		srv.MaxIntegrateScan = 3 * l / 2 // one item's scan fits, two do not
		srv.OnLoadDocument = func(_ context.Context, _ string, doc *crdt.Doc) error {
			doc.SetParkedOutOfState(true)
			return nil
		}
	})
	sender := hpDial(t, ts, "room", false, crdt.New())
	sendApplied(t, sender, scanningUpdate(t, n))
	joined := crdt.New(crdt.WithClientID(9))
	joiner := hpDial(t, ts, "room", false, joined)
	room := srv.GetDoc("room")

	sendApplied(t, sender, crdt.EncodeStateAsUpdateV1(unmergedText(t, l), nil))
	require.NotZero(t, room.PendingStats().Items, "the bound stopped the drain")
	for i := 0; room.PendingStats().Items > 0; i++ {
		require.Less(t, i, 2*n)
		applyUntilPong(t, joiner, joined)
		require.Equal(t, room.GetText("t").ToString(), joined.GetText("t").ToString(), "after %d more updates", i)
		sendApplied(t, sender, textUpdateIn("other", crdt.New(crdt.WithClientID(crdt.ClientID(200+i)))))
	}
	applyUntilPong(t, joiner, joined)
	assert.Equal(t, room.GetText("t").ToString(), joined.GetText("t").ToString())
	assert.Equal(t, l+n, joined.GetText("t").Len())
}

// What a fill drained reaches the other node's peers even past MaxUpdateBytes,
// which each update it was made of was under.
func TestInteg_ParkedFill_ADrainPastMaxUpdateBytesReachesThePeers(t *testing.T) {
	relay := cluster.NewMemRelay()
	t.Cleanup(func() { _ = relay.Close() })
	srv, ts := hocuspocusServer(t, func(srv *ygws.Server) {
		srv.MaxUpdateBytes = 100
		require.NoError(t, srv.AttachRelay(relay))
	})
	peerDoc := crdt.New()
	conn := hpDial(t, ts, "room", false, peerDoc)
	long := strings.Repeat("x", 200)
	require.NoError(t, srv.Inject(context.Background(), cluster.Inbound{
		Room: "room", Kind: cluster.KindSync, Data: textUpdate(crdt.New(), long),
	}))
	applyUntilPong(t, conn, peerDoc)
	assert.Equal(t, long, peerDoc.GetText("t").ToString())
}

// applyUntilPong applies every sync frame already queued for conn to doc.
func applyUntilPong(t *testing.T, conn *gws.Conn, doc *crdt.Doc) {
	t.Helper()
	hpSend(t, conn, "room", tagPing, nil)
	for {
		tag, body, err := hpRead(conn, "room", 2*time.Second)
		require.NoError(t, err)
		switch tag {
		case tagPong:
			return
		case tagSync:
			_, err := ygsync.ApplySyncMessage(doc, body, nil)
			require.NoError(t, err)
		}
	}
}
