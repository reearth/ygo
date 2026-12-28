package websocket_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/cluster"
	"github.com/reearth/ygo/crdt"
	ygws "github.com/reearth/ygo/provider/websocket"
)

// A holds the edit only in memory; B got it by relay and does not store it.
func TestInteg_StoredAck_PersistLocalOnlyStillStores(t *testing.T) {
	relay := cluster.NewMemRelay()
	t.Cleanup(func() { _ = relay.Close() })
	st := newSAStore() // shared store
	down := make(chan struct{})
	st.setBlock(down)
	t.Cleanup(func() { close(down) })
	conf := func(s *ygws.Server) { s.PersistLocalOnly = true; require.NoError(t, s.AttachRelay(relay)) }
	_, urlA := saServe(t, st, conf)
	b, urlB := saServe(t, st, conf)
	cb := saDial(t, urlB, false)
	saWait(t, "B room", 2*time.Second, func() bool { return b.GetDoc("r") != nil })
	u := saSole(7, "k")
	ca := saDial(t, urlA, false)
	ca.sendUpdate(t, u)
	saWait(t, "relay to B", 3*time.Second, func() bool { h, _ := crdt.DocContainsUpdateV1(b.GetDoc("r"), u); return h })
	if e, ok := ca.next(300 * time.Millisecond); ok {
		t.Fatalf("A answered %+v", e)
	}
	cb.sendUpdate(t, u) // the client reconnected to B and resends
	if e, ok := cb.next(time.Second); ok && e.status == 1 {
		t.Fatalf("answered 1, store holds edit: %v", st.heldBy(t, e.at, u))
	}
}

func TestInteg_StoredAck_ObserverPanicUnderOnPeerUpdate(t *testing.T) {
	st := newSAStore()
	down := make(chan struct{})
	st.setBlock(down)
	t.Cleanup(func() { close(down) })
	_, url := saServe(t, st, func(s *ygws.Server) {
		s.OnLoadDocument = func(_ context.Context, _ string, d *crdt.Doc) error {
			d.OnUpdate(func([]byte, any) { panic("observer") })
			return nil
		}
		s.OnPeerUpdate = func(_ ygws.PeerUpdateInfo, apply func() error) error { return apply() }
	})
	a := saDial(t, url, false)
	u := saSole(7, "k")
	a.sendUpdate(t, u)
	if e, ok := a.next(time.Second); ok && e.status == 1 {
		t.Fatalf("answered 1, store holds edit: %v", st.heldBy(t, e.at, u))
	}
}

func TestInteg_StoredAck_ParkedHeadQueuedAfterItsStore(t *testing.T) {
	st := newSAStore()
	first, second := saTwo(9)
	hold := make(chan struct{})
	applied := make(chan struct{})
	var once sync.Once
	srv, url := saServe(t, st, func(s *ygws.Server) {
		s.MaxAckDelay = 0 // default
		s.OnPeerUpdate = func(_ ygws.PeerUpdateInfo, apply func() error) error {
			err := apply()
			wait := false
			once.Do(func() { wait = true; close(applied) })
			if wait {
				<-hold
			}
			return err
		}
	})
	a, b := saDial(t, url, false), saDial(t, url, false)
	a.sendUpdate(t, second)
	<-applied
	b.sendUpdate(t, first)
	e, ok := b.next(3 * time.Second)
	require.True(t, ok)
	require.Equal(t, 1, e.status)
	require.True(t, st.heldBy(t, time.Now(), second))
	time.Sleep(200 * time.Millisecond)
	close(hold)
	e, ok = a.next(3 * time.Second)
	require.True(t, ok, "stored update never answered; pending=%d", srv.PendingAcks())
	require.Equal(t, 1, e.status)
}

// Defaults for the ack bounds: an outage outlasting one write queue.
func TestInteg_StoredAck_LargeReleaseKeepsThePeer(t *testing.T) {
	st := newSAStore()
	st.failAll.Store(true)
	srv, url := saServe(t, st, func(s *ygws.Server) { s.MaxPendingAcks, s.MaxAckDelay = 0, 0 })
	a := saDial(t, url, false)
	const n = 5000
	for _, u := range saChain(3, n) {
		a.sendUpdate(t, u)
	}
	saWait(t, "queued", 20*time.Second, func() bool { return srv.PendingAcks() == n })
	st.failAll.Store(false)
	got := 0
	for got < n {
		e, ok := a.next(5 * time.Second)
		require.True(t, ok, "after %d", got)
		require.Equal(t, 1, e.status, "closed code %d after %d of %d answers", e.code, got, n)
		got++
	}
}

type orderStore struct {
	mu   sync.Mutex
	rows [][]byte
}

func (o *orderStore) LoadDoc(string) ([]byte, error) { return nil, nil }
func (o *orderStore) StoreUpdate(_ string, u []byte) error {
	o.mu.Lock()
	o.rows = append(o.rows, append([]byte(nil), u...))
	o.mu.Unlock()
	return nil
}

// Off by default: the strict path stores an OnUpdate observer's own commit
// after the commit it reacts to.
func TestInteg_StrictPersistence_KeepsCommitOrder(t *testing.T) {
	st := &orderStore{}
	s := ygws.NewServerWithPersistence(st)
	s.PersistCoalesceWindow = -1
	ctx := context.Background()
	require.NoError(t, s.Apply(ctx, "r", func(d *crdt.Doc, tx func(func(*crdt.Transaction))) {
		txt := d.GetText("t")
		done := false
		d.OnUpdate(func([]byte, any) {
			if !done {
				done = true
				d.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 1, "b", nil) })
			}
		})
		tx(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "a", nil) })
	}))
	require.NoError(t, s.Shutdown(ctx))
	require.Len(t, st.rows, 2)
	d := crdt.New()
	require.NoError(t, crdt.ApplyUpdateV1(d, st.rows[0], nil))
	require.Equal(t, "a", d.GetText("t").ToString(), "first stored row")
}

// Off by default: a commit whose OnUpdate observer is still running when
// Shutdown returns nil must already be stored.
func TestInteg_Shutdown_StoresACommitBehindASlowObserver(t *testing.T) {
	st := &orderStore{}
	s := ygws.NewServerWithPersistence(st)
	ctx := context.Background()
	in, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Apply(ctx, "r", func(d *crdt.Doc, tx func(func(*crdt.Transaction))) {
			txt := d.GetText("t")
			d.OnUpdate(func([]byte, any) { close(in); <-release })
			tx(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "a", nil) })
		})
	}()
	<-in
	sctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := s.Shutdown(sctx)
	st.mu.Lock()
	n := len(st.rows)
	st.mu.Unlock()
	close(release)
	<-done
	require.NoError(t, err)
	require.Equal(t, 1, n, "rows stored when Shutdown returned nil")
}

// With the smallest queues and budgets, and with answers held, every answer
// still goes out.
func TestInteg_StoredAck_SmallQueuesNeverStrand(t *testing.T) {
	t.Parallel()
	for _, size := range []int{1, 4} {
		for _, budget := range []int64{0, 5} {
			for _, hold := range []bool{false, true} {
				t.Run(fmt.Sprintf("size%d_budget%d_hold%v", size, budget, hold), func(t *testing.T) {
					t.Parallel()
					st := newSAStore()
					st.failAll.Store(true)
					srv, url := saServe(t, st, func(s *ygws.Server) {
						s.MaxPendingAcks, s.MaxAckDelay = 0, 0
						s.PeerWriteQueueSize, s.PeerWriteQueueBytes = size, budget
						if hold {
							s.OnPeerSend = func(i ygws.PeerSendInfo) <-chan struct{} {
								if i.Kind != ygws.PeerSendSyncStatus {
									return nil
								}
								c := make(chan struct{})
								time.AfterFunc(200*time.Microsecond, func() { close(c) })
								return c
							}
						}
					})
					a := saDial(t, url, false)
					time.Sleep(50 * time.Millisecond) // the connect frames leave the queue
					const n = 200
					for _, u := range saChain(3, n) {
						a.sendUpdate(t, u)
					}
					saWait(t, "queued", 10*time.Second, func() bool { return srv.PendingAcks() == n })
					st.failAll.Store(false)
					for got := range n {
						e, ok := a.next(5 * time.Second)
						require.True(t, ok, "stranded after %d", got)
						require.Equal(t, 1, e.status, "code %d after %d", e.code, got)
					}
				})
			}
		}
	}
}
