package websocket_test

import (
	"context"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/cluster"
	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/persistence"
	ygws "github.com/reearth/ygo/provider/websocket"
)

// countingStore is one store shared by every server, as in a multi-node
// deployment, that counts the updates appended to the log.
type countingStore struct {
	persistence.VersionedPersistence
	mu sync.Mutex
	n  int
}

func newCountingStore() *countingStore {
	return &countingStore{VersionedPersistence: persistence.NewMemoryPersistence()}
}

func (c *countingStore) AppendUpdate(ctx context.Context, room string, u []byte) (persistence.Version, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return c.VersionedPersistence.AppendUpdate(ctx, room, u)
}

func (c *countingStore) appends() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// storedText is room's text "t" as the store holds it.
func (c *countingStore) storedText(t *testing.T, room string) string {
	t.Helper()
	res, err := c.Load(context.Background(), room)
	require.NoError(t, err)
	doc := crdt.New()
	if len(res.Update) > 0 {
		require.NoError(t, crdt.ApplyUpdateV1(doc, res.Update, nil))
	}
	return doc.GetText("t").ToString()
}

func newSharedStoreServer(t *testing.T, store *countingStore, relay cluster.Relay, localOnly bool) *ygws.Server {
	t.Helper()
	s := ygws.NewServerWithPersistence(persistence.NewLegacyAdapter(store))
	s.PersistCoalesceWindow = 20 * time.Millisecond
	s.PersistCoalesceMaxWait = 50 * time.Millisecond
	s.PersistLocalOnly = localOnly
	require.NoError(t, s.AttachRelay(relay))
	return s
}

// injectReturnRelay counts the sync updates its server's Inject has finished
// applying. The text shows up in the doc before the commit's observers run, so
// only Inject returning says the persistence observer has had its turn.
type injectReturnRelay struct {
	cluster.Relay
	returned atomic.Int64
}

func (r *injectReturnRelay) Start(ctx context.Context, sink cluster.Sink) error {
	return r.Relay.Start(ctx, injectReturnSink{Sink: sink, returned: &r.returned})
}

type injectReturnSink struct {
	cluster.Sink
	returned *atomic.Int64
}

func (s injectReturnSink) Inject(ctx context.Context, in cluster.Inbound) error {
	err := s.Sink.Inject(ctx, in)
	if in.Kind == cluster.KindSync {
		s.returned.Add(1)
	}
	return err
}

// requireAppendsForOneRelayedEdit makes one edit on one of two servers that
// share a store and both hold the room, and requires that exactly want updates
// reach the log.
func requireAppendsForOneRelayedEdit(t *testing.T, localOnly bool, want int) {
	t.Helper()
	ctx := context.Background()
	store := newCountingStore()
	relay := cluster.NewMemRelay()
	defer func() { _ = relay.Close() }()
	a := newSharedStoreServer(t, store, relay, localOnly)
	bRelay := &injectReturnRelay{Relay: relay}
	b := newSharedStoreServer(t, store, bRelay, localOnly)

	// B holds the room, as it does while one of its peers is connected.
	_ = b.Apply(ctx, "room", func(*crdt.Doc, func(func(*crdt.Transaction))) {})

	require.NoError(t, a.Apply(ctx, "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		txt := doc.GetText("t")
		transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "hello", nil) })
	}))
	// Wait for B's Inject to return, not for the text: by then the persistence
	// observer has either queued the write or skipped it.
	require.Eventually(t, func() bool { return bRelay.returned.Load() >= 1 }, 2*time.Second, 10*time.Millisecond,
		"the relay must deliver the edit to B")
	require.Equal(t, "hello", b.GetDoc("room").GetText("t").ToString())
	// Shutdown flushes what each server still holds and returns once its
	// persistence has drained, so the count below is final rather than merely
	// settled: no write can land after it, however slow the worker was.
	require.NoError(t, a.Shutdown(ctx))
	require.NoError(t, b.Shutdown(ctx))
	require.Equal(t, want, store.appends())
	require.Equal(t, "hello", store.storedText(t, "room"))
}

func TestInteg_PersistLocalOnly_Off_EveryServerStoresARelayedEdit(t *testing.T) {
	// The default: a server with a store of its own needs every edit.
	requireAppendsForOneRelayedEdit(t, false, 2)
}

func TestInteg_PersistLocalOnly_On_ARelayedEditIsStoredOnce(t *testing.T) {
	// Only the server the edit arrived on stores it.
	requireAppendsForOneRelayedEdit(t, true, 1)
}

// A peer's update can park on a server until a relayed update supplies what it
// depends on. The relayed apply then integrates the peer's content in a commit
// whose origin is the relay, and no other server holds that content to store
// it, so this server must.
func TestInteg_PersistLocalOnly_On_StoresPeerContentARelayedUpdateDrains(t *testing.T) {
	ctx := context.Background()
	store := newCountingStore()
	relay := cluster.NewMemRelay()
	defer func() { _ = relay.Close() }()
	s := newSharedStoreServer(t, store, relay, true)
	ts := httptest.NewServer(s)
	defer ts.Close()

	// Client 1 writes "a"; client 2 appends "b" after it.
	remote := crdt.New(crdt.WithClientID(1))
	remoteText := remote.GetText("t")
	remote.Transact(func(txn *crdt.Transaction) { remoteText.Insert(txn, 0, "a", nil) })
	remoteUpdate := crdt.EncodeStateAsUpdateV1(remote, nil)

	peer := crdt.New(crdt.WithClientID(2))
	require.NoError(t, crdt.ApplyUpdateV1(peer, remoteUpdate, nil))
	afterRemote := peer.StateVector()
	peerText := peer.GetText("t")
	peer.Transact(func(txn *crdt.Transaction) { peerText.Insert(txn, 1, "b", nil) })
	peerUpdate := crdt.EncodeStateAsUpdateV1(peer, afterRemote)

	// The peer's "b" arrives first and parks: the server lacks "a".
	conn := dial(t, ts, "room")
	defer func() { _ = conn.Close() }()
	sendUpdate(t, conn, peerUpdate)
	// Parked, not merely unapplied: the doc reports the item waiting for "a".
	require.Eventually(t, func() bool {
		d := s.GetDoc("room")
		return d != nil && d.PendingStats().Items > 0
	}, 2*time.Second, 10*time.Millisecond, "the peer's \"b\" must park until \"a\" arrives")
	require.Empty(t, s.GetDoc("room").GetText("t").ToString())

	// The relay delivers "a", which drains the parked "b".
	require.NoError(t, s.Inject(ctx, cluster.Inbound{Room: "room", Kind: cluster.KindSync, Data: remoteUpdate}))
	require.Equal(t, "ab", s.GetDoc("room").GetText("t").ToString())

	require.Eventually(t, func() bool { return store.storedText(t, "room") == "ab" }, 2*time.Second, 20*time.Millisecond,
		"the peer's content integrated by the relayed apply must be stored")
}
