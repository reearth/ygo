package websocket_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

// Tests of Server.StoredAck: a SyncStatus 1 is sent only once a store holding
// what it answers has committed. Each store the adapter below commits is logged
// with its time, so an answer can be checked against what was stored when it
// arrived.

var errSATransient = errors.New("store unavailable")

// saStore is a PersistenceAdapter and CompactableAdapter whose stores can fail,
// block or fail permanently, and which logs every committed store.
type saStore struct {
	mu        sync.Mutex
	rows      [][]byte
	log       []saLogged
	calls     int
	failNext  int
	failProb  float64
	delayMax  time.Duration
	permanent error
	block     chan struct{}
	compacts  int
	// compactEntered, when set, is closed by the first Compact, which then
	// waits on compactBlock.
	compactEntered chan struct{}
	compactBlock   chan struct{}
	// gates, when set, hold the next stores in order: each call takes the
	// first gate and waits on it.
	gates   []chan struct{}
	rnd     *rand.Rand
	failAll atomic.Bool
}

type saLogged struct {
	at time.Time
	u  []byte
}

func newSAStore() *saStore { return &saStore{rnd: rand.New(rand.NewPCG(1, 2))} }

func (s *saStore) LoadDoc(string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.rows) == 0 {
		return nil, nil
	}
	return crdt.MergeUpdatesV1(s.rows...)
}

func (s *saStore) StoreUpdate(_ string, u []byte) error {
	s.mu.Lock()
	s.calls++
	if s.permanent != nil {
		err := s.permanent
		s.mu.Unlock()
		return err
	}
	fail := s.failAll.Load() || (s.failProb > 0 && s.rnd.Float64() < s.failProb)
	if s.failNext > 0 {
		s.failNext--
		fail = true
	}
	var d time.Duration
	if s.delayMax > 0 {
		d = time.Duration(s.rnd.Int64N(int64(s.delayMax)))
	}
	b := s.block
	var gate chan struct{}
	if len(s.gates) > 0 {
		gate, s.gates = s.gates[0], s.gates[1:]
	}
	s.mu.Unlock()
	if b != nil {
		<-b
	}
	if gate != nil {
		<-gate
	}
	time.Sleep(d)
	if fail {
		return errSATransient
	}
	s.mu.Lock()
	c := append([]byte(nil), u...)
	s.rows = append(s.rows, c)
	s.log = append(s.log, saLogged{at: time.Now(), u: c})
	s.mu.Unlock()
	return nil
}

func (s *saStore) Compact(context.Context, string) error {
	s.mu.Lock()
	if s.compactEntered != nil {
		entered, block := s.compactEntered, s.compactBlock
		s.compactEntered = nil
		s.mu.Unlock()
		close(entered)
		<-block
		s.mu.Lock()
	}
	defer s.mu.Unlock()
	s.compacts++
	if len(s.rows) < 2 {
		return nil
	}
	m, err := crdt.MergeUpdatesV1(s.rows...)
	if err != nil {
		return err
	}
	s.rows = [][]byte{m}
	return nil
}

func (s *saStore) setBlock(b chan struct{}) {
	s.mu.Lock()
	s.block = b
	s.mu.Unlock()
}

func (s *saStore) stats() (calls, committed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, len(s.log)
}

// storedBy rebuilds a document from every store committed at or before at.
func (s *saStore) storedBy(at time.Time) *crdt.Doc {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := crdt.New()
	for _, l := range s.log {
		if !l.at.After(at) {
			_ = crdt.ApplyUpdateV1(d, l.u, nil)
		}
	}
	return d
}

// heldBy reports whether the stores committed at or before at hold u.
func (s *saStore) heldBy(t *testing.T, at time.Time, u []byte) bool {
	t.Helper()
	held, err := crdt.DocContainsUpdateV1(s.storedBy(at), u)
	require.NoError(t, err)
	return held
}

// heldAt is heldBy for a goroutine other than the test's: an update that does
// not decode is not held.
func (s *saStore) heldAt(at time.Time, u []byte) bool {
	held, err := crdt.DocContainsUpdateV1(s.storedBy(at), u)
	return err == nil && held
}

// reload rebuilds the room as a load of the store would.
func (s *saStore) reload(t *testing.T) *crdt.Doc {
	t.Helper()
	d := crdt.New()
	data, err := s.LoadDoc("r")
	require.NoError(t, err)
	if data != nil {
		require.NoError(t, crdt.ApplyUpdateV1(d, data, nil))
	}
	return d
}

// saServe starts a StoredAck server on room "r". A request with header
// X-Read-Only: 1 is admitted read-only. configure runs before serving.
func saServe(t *testing.T, st ygws.PersistenceAdapter, configure func(*ygws.Server)) (*ygws.Server, string) {
	t.Helper()
	srv := ygws.NewServerWithPersistence(st)
	srv.HocuspocusFraming = true
	srv.PersistCoalesceWindow = 20 * time.Millisecond
	srv.PersistCoalesceMaxWait = 60 * time.Millisecond
	srv.RoomIdleTimeout = time.Minute
	srv.StoredAck = true
	srv.RetainedRetryFirst = 100 * time.Millisecond
	srv.RetainedRetryMax = 400 * time.Millisecond
	srv.MaxAckDelay = 20 * time.Second
	srv.MaxPendingAcks = 500
	srv.MaxParkedAckBytes = 2 << 20
	srv.AckLimitClose = ygws.PeerClose{Code: 4503, Reason: "full"}
	srv.AllowedOrigins = []string{"*"}
	srv.Authorize = func(r *http.Request) (ygws.ConnectionConfig, bool) {
		return ygws.ConnectionConfig{ReadOnly: r.Header.Get("X-Read-Only") == "1"}, true
	}
	if configure != nil {
		configure(srv)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(func() {
		// Stops the sweeper and any retry; a store the test left failing or
		// blocked ends it at the deadline.
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})
	return srv, "ws" + strings.TrimPrefix(ts.URL, "http") + "/r"
}

// saEvent is a SyncStatus answer (status 0 or 1) or the connection's close
// (status -1, with its code; 1006 without a close frame).
type saEvent struct {
	status int
	code   int
	at     time.Time
}

type saClient struct {
	conn   *gws.Conn
	events chan saEvent
}

func saDial(t *testing.T, url string, readOnly bool) *saClient {
	t.Helper()
	h := http.Header{}
	if readOnly {
		h.Set("X-Read-Only", "1")
	}
	conn, resp, err := gws.DefaultDialer.Dial(url, h)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	c := &saClient{conn: conn, events: make(chan saEvent, 2048)}
	go func() {
		defer close(c.events)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				code := gws.CloseAbnormalClosure
				var ce *gws.CloseError
				if errors.As(err, &ce) {
					code = ce.Code
				}
				c.events <- saEvent{status: -1, code: code, at: time.Now()}
				return
			}
			dec := encoding.NewDecoder(data)
			_, _ = dec.ReadVarString()
			if tag, _ := dec.ReadVarUint(); tag == tagSyncStatus {
				f, _ := dec.ReadVarUint()
				c.events <- saEvent{status: int(f), at: time.Now()}
			}
		}
	}()
	t.Cleanup(func() { _ = conn.Close() })
	return c
}

func (c *saClient) send(t *testing.T, msg []byte) {
	t.Helper()
	require.NoError(t, c.conn.WriteMessage(gws.BinaryMessage, hpFrame("r", tagSync, msg)))
}

func (c *saClient) sendUpdate(t *testing.T, u []byte) { t.Helper(); c.send(t, ygsync.EncodeUpdate(u)) }

func (c *saClient) sendStep2(t *testing.T, u []byte) {
	t.Helper()
	c.send(t, encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(ygsync.MsgSyncStep2)
		enc.WriteVarBytes(u)
	}))
}

// next returns the next event within d; ok is false when none came.
func (c *saClient) next(d time.Duration) (saEvent, bool) {
	select {
	case e, ok := <-c.events:
		return e, ok
	case <-time.After(d):
		return saEvent{}, false
	}
}

func saWait(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	require.Eventually(t, cond, d, 10*time.Millisecond, "timed out waiting for %s", what)
}

// saTwo returns two updates of one client; second depends on first.
func saTwo(client uint64) (first, second []byte) {
	d := crdt.New(crdt.WithClientID(crdt.ClientID(client)))
	txt := d.GetText("t")
	d.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "a", nil) })
	first = crdt.EncodeStateAsUpdateV1(d, nil)
	sv := d.StateVector()
	d.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 1, "b", nil) })
	second = crdt.EncodeStateAsUpdateV1(d, sv)
	return first, second
}

// saSole returns an update of its own client that depends on nothing.
func saSole(client uint64, key string) []byte {
	d := crdt.New(crdt.WithClientID(crdt.ClientID(client)))
	m := d.GetMap("m")
	d.Transact(func(txn *crdt.Transaction) { m.Set(txn, key, "v") })
	return crdt.EncodeStateAsUpdateV1(d, nil)
}

// saChain returns n updates of one client, each depending on the one before.
func saChain(client uint64, n int) [][]byte {
	d := crdt.New(crdt.WithClientID(crdt.ClientID(client)))
	txt := d.GetText(fmt.Sprintf("t%d", client))
	out := make([][]byte, 0, n)
	for i := range n {
		sv := d.StateVector()
		d.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, i, "x", nil) })
		out = append(out, crdt.EncodeStateAsUpdateV1(d, sv))
	}
	return out
}

// saEvents records OnAckEvent by kind.
type saEvents struct {
	mu    sync.Mutex
	kinds map[ygws.AckKind]int
}

func recordAckEvents(srv *ygws.Server) *saEvents {
	e := &saEvents{kinds: map[ygws.AckKind]int{}}
	srv.OnAckEvent = func(ev ygws.AckEvent) {
		e.mu.Lock()
		e.kinds[ev.Kind]++
		e.mu.Unlock()
	}
	return e
}

func (e *saEvents) count(k ygws.AckKind) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.kinds[k]
}

// A held Update's answer waits for the commit that brought its content, even
// when that commit's own observers have not run yet.
func TestInteg_StoredAck_HeldUpdateWaitsForTheFirstCommitToBeStored(t *testing.T) {
	u1, _ := saTwo(7)
	st := newSAStore()
	gate := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	_, url := saServe(t, st, func(s *ygws.Server) {
		s.OnLoadDocument = func(_ context.Context, _ string, doc *crdt.Doc) error {
			// Before persistence: the first commit stops here, before the
			// persistence observer sees it.
			doc.OnUpdate(func([]byte, any) { once.Do(func() { close(entered); <-gate }) })
			return nil
		}
	})
	a := saDial(t, url, false)
	b := saDial(t, url, false)
	a.sendUpdate(t, u1)
	<-entered
	b.sendUpdate(t, u1)
	_, early := b.next(300 * time.Millisecond)
	close(gate)
	require.False(t, early, "B was answered before A's commit was stored")
	ea, okA := a.next(3 * time.Second)
	eb, okB := b.next(3 * time.Second)
	require.True(t, okA && okB)
	assert.Equal(t, 1, ea.status)
	assert.Equal(t, 1, eb.status)
	assert.True(t, st.heldBy(t, eb.at, u1))
}

// An Update that parks on a missing predecessor is answered only once the
// room holds all of it and that is stored; the handshake's SyncStep2 brings
// the predecessor.
func TestInteg_StoredAck_ParkedUpdateAnsweredOnceHeldAndStored(t *testing.T) {
	u1, u2 := saTwo(7)
	st := newSAStore()
	srv, url := saServe(t, st, nil)
	events := recordAckEvents(srv)
	a := saDial(t, url, false)
	a.sendUpdate(t, u2)
	_, early := a.next(300 * time.Millisecond)
	require.False(t, early, "a parked Update was answered")
	calls, _ := st.stats()
	assert.Equal(t, 0, calls, "nothing of a wholly parked update is stored")
	a.sendStep2(t, u1)
	for range 2 {
		e, ok := a.next(3 * time.Second)
		require.True(t, ok)
		require.Equal(t, 1, e.status)
		assert.True(t, st.heldBy(t, e.at, u2))
	}
	assert.Equal(t, "ab", st.reload(t).GetText("t").ToString())
	assert.Equal(t, 1, events.count(ygws.AckParkedUpdate))
	assert.Equal(t, 0, srv.PendingAcks())
}

// A read-only peer's SyncStep2 the room holds is answered 1 only once the
// room's state holding it is stored.
func TestInteg_StoredAck_ReadOnlySyncStep2WaitsForTheStore(t *testing.T) {
	u1, _ := saTwo(7)
	st := newSAStore()
	blk := make(chan struct{})
	st.setBlock(blk)
	_, url := saServe(t, st, nil)
	w := saDial(t, url, false)
	w.sendUpdate(t, u1)
	saWait(t, "the store", 2*time.Second, func() bool { c, _ := st.stats(); return c > 0 })
	ro := saDial(t, url, true)
	ro.sendStep2(t, u1)
	_, earlyW := w.next(200 * time.Millisecond)
	_, earlyRO := ro.next(200 * time.Millisecond)
	close(blk)
	require.False(t, earlyW || earlyRO, "answered before the store committed")
	ew, okW := w.next(3 * time.Second)
	er, okR := ro.next(3 * time.Second)
	require.True(t, okW && okR)
	assert.Equal(t, 1, ew.status)
	assert.Equal(t, 1, er.status)
	assert.True(t, st.heldBy(t, er.at, u1))
}

// One failed store, a writer that sends nothing more, and a second peer that
// keeps the room from emptying: the retained batch is stored on its own timer.
func TestInteg_StoredAck_RetainedBatchStoredOnItsOwnTimer(t *testing.T) {
	u1, _ := saTwo(7)
	st := newSAStore()
	st.failNext = 1
	_, url := saServe(t, st, func(s *ygws.Server) { s.MaxAckDelay = 2 * time.Second })
	w := saDial(t, url, false)
	v := saDial(t, url, true)
	w.sendUpdate(t, u1)
	e, ok := w.next(3 * time.Second)
	require.True(t, ok)
	require.Equal(t, 1, e.status, "answered by the retry, not closed")
	calls, committed := st.stats()
	assert.Equal(t, 2, calls)
	assert.Equal(t, 1, committed)
	_, closed := v.next(50 * time.Millisecond)
	assert.False(t, closed)
	_, more := w.next(2500 * time.Millisecond)
	assert.False(t, more, "no close after the answer")
}

// A parked head holds back only its own peer's later answers; its peer is
// closed once at MaxAckDelay, and the reconnect's SyncStep2 is answered with
// no further close.
func TestInteg_StoredAck_ParkedHeadBlocksOnlyItsPeer(t *testing.T) {
	u1, u2 := saTwo(7)
	x, y := saSole(21, "x"), saSole(22, "y")
	st := newSAStore()
	srv, url := saServe(t, st, func(s *ygws.Server) { s.MaxAckDelay = time.Second })
	events := recordAckEvents(srv)
	a := saDial(t, url, false)
	b := saDial(t, url, false)
	a.sendUpdate(t, u2) // parks
	a.sendUpdate(t, x)  // stored, but queued behind the parked answer
	b.sendUpdate(t, y)
	eb, ok := b.next(time.Second)
	require.True(t, ok)
	assert.Equal(t, 1, eb.status, "an unrelated peer is not held up")
	ea, ok := a.next(3 * time.Second)
	require.True(t, ok)
	assert.Equal(t, -1, ea.status, "no answer passes the parked head")
	assert.Equal(t, 4503, ea.code)
	assert.Equal(t, 1, events.count(ygws.AckClosedByBound))

	a2 := saDial(t, url, false)
	all, err := crdt.MergeUpdatesV1(u1, u2, x)
	require.NoError(t, err)
	a2.sendStep2(t, all)
	e, ok := a2.next(3 * time.Second)
	require.True(t, ok)
	assert.Equal(t, 1, e.status)
	_, more := a2.next(1500 * time.Millisecond)
	assert.False(t, more, "the reconnect was closed again")
	assert.Equal(t, "ab", st.reload(t).GetText("t").ToString())
	saWait(t, "no answer waiting", time.Second, func() bool { return srv.PendingAcks() == 0 })
}

type saFixture struct {
	Name       string   `json:"name"`
	ServerBase string   `json:"serverBase"`
	Step2      string   `json:"step2"`
	Own        []string `json:"own"`
	ClientText string   `json:"clientText"`
}

func saFixtures(t *testing.T) []saFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "storedack_step2_yjs_fixtures.json"))
	require.NoError(t, err)
	var out []saFixture
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotEmpty(t, out)
	return out
}

func saHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

// Real yjs SyncStep2s of a client holding pending foreign content: the 1 comes
// once the integrated part is stored, and every edit the client made is in it.
func TestCompat_StoredAck_SyncStep2OwnEditsAreStoredWhenAnswered(t *testing.T) {
	for _, fx := range saFixtures(t) {
		t.Run(fx.Name, func(t *testing.T) {
			st := newSAStore()
			st.rows = [][]byte{saHex(t, fx.ServerBase)}
			srv, url := saServe(t, st, nil)
			events := recordAckEvents(srv)
			for range 2 { // a reconnect is answered as well: no close loop
				a := saDial(t, url, false)
				a.sendStep2(t, saHex(t, fx.Step2))
				e, ok := a.next(3 * time.Second)
				require.True(t, ok)
				require.Equal(t, 1, e.status)
				stored := st.storedBy(e.at)
				require.NoError(t, crdt.ApplyUpdateV1(stored, saHex(t, fx.ServerBase), nil))
				for i, own := range fx.Own {
					held, err := crdt.DocContainsUpdateV1(stored, saHex(t, own))
					require.NoError(t, err)
					assert.True(t, held, "own edit %d not stored when answered", i)
				}
				_ = a.conn.Close()
			}
			assert.Positive(t, events.count(ygws.AckStep2ParkedRemainder))
		})
	}
}

// An error wrapping ErrStorePermanent closes every peer with its PeerClose,
// answers nothing and unloads the room; a transient error is retried instead.
func TestInteg_StoredAck_PermanentStoreFailureClosesTheRoom(t *testing.T) {
	for _, permanent := range []bool{true, false} {
		t.Run(fmt.Sprintf("permanent=%v", permanent), func(t *testing.T) {
			u1, _ := saTwo(7)
			st := newSAStore()
			if permanent {
				st.permanent = fmt.Errorf("document gone: %w: %w", ygws.ErrStorePermanent,
					&ygws.PeerClose{Code: 4410, Reason: "gone"})
			} else {
				st.permanent = errSATransient
			}
			srv, url := saServe(t, st, nil)
			w := saDial(t, url, false)
			v := saDial(t, url, true)
			w.sendUpdate(t, u1)
			ew, okW := w.next(time.Second)
			ev, okV := v.next(time.Second)
			if !permanent {
				assert.False(t, okW || okV, "a transient failure closes nobody")
				saWait(t, "retries", 2*time.Second, func() bool { c, _ := st.stats(); return c >= 3 })
				assert.NotNil(t, srv.GetDoc("r"))
				return
			}
			require.True(t, okW && okV)
			assert.Equal(t, -1, ew.status, "nothing is answered")
			assert.Equal(t, 4410, ew.code)
			assert.Equal(t, 4410, ev.code)
			saWait(t, "room unloaded", 2*time.Second, func() bool { return srv.GetDoc("r") == nil })
			calls, _ := st.stats()
			assert.Equal(t, 1, calls)
			assert.Equal(t, 0, srv.PendingAcks())
		})
	}
}

func TestInteg_StoredAck_CountBoundCloses(t *testing.T) {
	st := newSAStore()
	blk := make(chan struct{})
	st.setBlock(blk)
	defer close(blk)
	srv, url := saServe(t, st, func(s *ygws.Server) { s.MaxPendingAcks = 5 })
	a := saDial(t, url, false)
	for i := range 6 {
		a.sendUpdate(t, saSole(uint64(100+i), "k"))
	}
	e, ok := a.next(2 * time.Second)
	require.True(t, ok)
	assert.Equal(t, -1, e.status)
	assert.Equal(t, 4503, e.code)
	saWait(t, "no answer waiting", time.Second, func() bool { return srv.PendingAcks() == 0 })
}

func TestInteg_StoredAck_ParkedBytesBoundCloses(t *testing.T) {
	_, u2 := saTwo(7)
	st := newSAStore()
	_, url := saServe(t, st, func(s *ygws.Server) { s.MaxParkedAckBytes = len(u2) + len(u2)/2 })
	a := saDial(t, url, false)
	a.sendUpdate(t, u2) // parks, within the bound
	_, early := a.next(200 * time.Millisecond)
	require.False(t, early)
	_, u2b := saTwo(8)
	a.sendUpdate(t, u2b) // parks too, past the bound
	e, ok := a.next(2 * time.Second)
	require.True(t, ok)
	assert.Equal(t, -1, e.status)
	assert.Equal(t, 4503, e.code)
}

// Shutdown's final flush stores the batch; a tab resending to the next server
// is answered at once from the loaded state, storing nothing more.
func TestInteg_StoredAck_ResendAfterShutdownAnsweredFromTheStore(t *testing.T) {
	u1, _ := saTwo(7)
	st := newSAStore()
	srv, url := saServe(t, st, func(s *ygws.Server) {
		s.PersistCoalesceWindow, s.PersistCoalesceMaxWait = 10*time.Second, 10*time.Second
	})
	a := saDial(t, url, false)
	a.sendUpdate(t, u1)
	_, early := a.next(200 * time.Millisecond)
	require.False(t, early)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, srv.Shutdown(ctx))
	_, committed := st.stats()
	require.Equal(t, 1, committed)

	_, url2 := saServe(t, st, nil)
	b := saDial(t, url2, false)
	b.sendStep2(t, u1)
	e, ok := b.next(time.Second)
	require.True(t, ok)
	assert.Equal(t, 1, e.status)
	_, committed = st.stats()
	assert.Equal(t, 1, committed, "a held resend stores nothing")
}

func TestInteg_StoredAck_ShutdownRetriesTheFinalStore(t *testing.T) {
	u1, _ := saTwo(7)
	st := newSAStore()
	srv, url := saServe(t, st, func(s *ygws.Server) {
		s.PersistCoalesceWindow, s.PersistCoalesceMaxWait = 10*time.Second, 10*time.Second
	})
	a := saDial(t, url, false)
	a.sendUpdate(t, u1)
	saWait(t, "the update applied", 2*time.Second, func() bool { return srv.PendingAcks() == 1 })
	st.mu.Lock()
	st.failNext = 2
	st.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, srv.Shutdown(ctx))
	calls, committed := st.stats()
	assert.Equal(t, 3, calls)
	assert.Equal(t, 1, committed)
}

// Under StoredAck a load whose OnLoadDocument changed the document fails:
// nothing would store what the hook wrote. Without Hocuspocus framing StoredAck
// is ignored.
func TestInteg_StoredAck_LoadHookThatWritesFailsTheLoad(t *testing.T) {
	for _, tc := range []struct{ storedAck, framing bool }{{true, true}, {false, true}, {true, false}} {
		t.Run(fmt.Sprintf("storedAck=%v framing=%v", tc.storedAck, tc.framing), func(t *testing.T) {
			_, url := saServe(t, newSAStore(), func(s *ygws.Server) {
				s.StoredAck, s.HocuspocusFraming = tc.storedAck, tc.framing
				s.OnLoadDocument = func(_ context.Context, _ string, doc *crdt.Doc) error {
					m := doc.GetMap("m")
					doc.Transact(func(txn *crdt.Transaction) { m.Set(txn, "seed", "v") })
					return nil
				}
			})
			conn, resp, err := gws.DefaultDialer.Dial(url, nil)
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if tc.storedAck && tc.framing {
				require.Error(t, err)
				assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
				return
			}
			require.NoError(t, err)
			_ = conn.Close()
		})
	}
}

// Concurrent writers, a read-only peer, server-side writes, compaction and
// random store failures: every frame is answered 1, never before a store
// holding it committed.
func TestInteg_StoredAck_ConcurrentWritersAnsweredOnlyWhenStored(t *testing.T) {
	for _, hook := range []bool{false, true} {
		t.Run(fmt.Sprintf("hook=%v", hook), func(t *testing.T) {
			st := newSAStore()
			st.failProb, st.delayMax = 0.25, 15*time.Millisecond
			srv, url := saServe(t, st, func(s *ygws.Server) {
				s.CompactEvery = 3
				if hook {
					var mu sync.Mutex // applies one update at a time
					s.OnPeerUpdate = func(_ ygws.PeerUpdateInfo, apply func() error) error {
						mu.Lock()
						defer mu.Unlock()
						return apply()
					}
				}
			})
			const writers, each = 6, 100
			var wg sync.WaitGroup
			var early, answered, other atomic.Int64
			for w := range writers {
				ups := saChain(uint64(100+w), each)
				c := saDial(t, url, false)
				wg.Add(1)
				go func() {
					defer wg.Done()
					go func() {
						for _, u := range ups {
							if c.conn.WriteMessage(gws.BinaryMessage, hpFrame("r", tagSync, ygsync.EncodeUpdate(u))) != nil {
								return
							}
							time.Sleep(time.Duration(rand.IntN(10)) * time.Millisecond)
						}
					}()
					for i := range each {
						e, ok := c.next(25 * time.Second)
						if !ok || e.status != 1 {
							other.Add(1)
							return
						}
						answered.Add(1)
						if !st.heldAt(e.at, ups[i]) {
							early.Add(1)
						}
					}
				}()
			}
			stop := make(chan struct{})
			var serverWrites atomic.Int64
			go func() {
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					case <-time.After(7 * time.Millisecond):
					}
					if srv.Apply(context.Background(), "r", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
						m := doc.GetMap("srv")
						transact(func(txn *crdt.Transaction) { m.Set(txn, fmt.Sprintf("k%d", i), i) })
					}) == nil {
						serverWrites.Add(1)
					}
				}
			}()
			ro := saDial(t, url, true)
			probe := saChain(100, 1)[0]
			for range 20 {
				ro.sendStep2(t, probe)
				time.Sleep(10 * time.Millisecond)
			}
			for range 20 {
				e, ok := ro.next(25 * time.Second)
				require.True(t, ok)
				if e.status == 1 {
					assert.True(t, st.heldBy(t, e.at, probe), "read-only peer answered 1 before stored")
				}
			}
			wg.Wait()
			close(stop)
			assert.Zero(t, early.Load(), "answers before their store")
			assert.Zero(t, other.Load(), "frames not answered 1")
			assert.Equal(t, int64(writers*each), answered.Load())
			assert.Positive(t, serverWrites.Load())
		})
	}
}

// A peer leaving while its flush is in the store does not hold up another's.
func TestInteg_StoredAck_PeerClosedDuringAFlush(t *testing.T) {
	st := newSAStore()
	blk := make(chan struct{})
	st.setBlock(blk)
	_, url := saServe(t, st, nil)
	a := saDial(t, url, false)
	b := saDial(t, url, false)
	ua, ub := saSole(1, "a"), saSole(2, "b")
	a.sendUpdate(t, ua)
	b.sendUpdate(t, ub)
	saWait(t, "the store", 2*time.Second, func() bool { c, _ := st.stats(); return c > 0 })
	_ = a.conn.Close()
	time.Sleep(50 * time.Millisecond)
	close(blk)
	e, ok := b.next(3 * time.Second)
	require.True(t, ok)
	require.Equal(t, 1, e.status)
	assert.True(t, st.heldBy(t, e.at, ub))
}

// A room loaded again numbers its commits afresh: a store the new residency
// has not made answers nothing.
func TestInteg_StoredAck_ReloadNumbersCommitsAfresh(t *testing.T) {
	st := newSAStore()
	srv, url := saServe(t, st, nil)
	ups := saChain(1, 40)
	a := saDial(t, url, false)
	for _, u := range ups[:30] {
		a.sendUpdate(t, u)
	}
	for range 30 {
		e, ok := a.next(3 * time.Second)
		require.True(t, ok)
		require.Equal(t, 1, e.status)
	}
	_ = a.conn.Close()
	saWait(t, "room unloaded", 5*time.Second, func() bool {
		err := srv.CloseRoom("r", false)
		return (err == nil || errors.Is(err, ygws.ErrRoomNotFound)) && srv.GetDoc("r") == nil
	})
	blk := make(chan struct{})
	st.setBlock(blk)
	b := saDial(t, url, false)
	b.sendUpdate(t, ups[5]) // held by the loaded state
	e, ok := b.next(time.Second)
	require.True(t, ok)
	assert.Equal(t, 1, e.status)
	b.sendUpdate(t, ups[30]) // new, with the store blocked
	_, early := b.next(300 * time.Millisecond)
	close(blk)
	require.False(t, early, "answered with the store blocked")
	e, ok = b.next(3 * time.Second)
	require.True(t, ok)
	assert.Equal(t, 1, e.status)
}

// OnRetainedBatch follows a residency: told false when a retry stores the
// batch (and the room, without peers, idles and unloads), and when a forced
// close evicts the room with its batch unstored.
func TestInteg_StoredAck_RetainedStateFollowsTheResidency(t *testing.T) {
	st := newSAStore()
	st.failAll.Store(true)
	var mu sync.Mutex
	retained := map[*crdt.Doc]bool{}
	srv, url := saServe(t, st, func(s *ygws.Server) {
		s.RoomIdleTimeout = 300 * time.Millisecond
		s.OnRetainedBatch = func(_ string, doc *crdt.Doc, on bool) {
			mu.Lock()
			defer mu.Unlock()
			if on {
				retained[doc] = true
			} else {
				delete(retained, doc)
			}
		}
	})
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(retained) }

	a := saDial(t, url, false)
	a.sendUpdate(t, saSole(1, "a"))
	saWait(t, "retained", 2*time.Second, func() bool { return count() == 1 })
	_ = a.conn.Close() // the last-peer flush fails: resident, not idle
	time.Sleep(400 * time.Millisecond)
	require.NotNil(t, srv.GetDoc("r"), "a room with a failed last-peer flush was unloaded")
	st.failAll.Store(false)
	saWait(t, "the retry's store", 3*time.Second, func() bool { _, c := st.stats(); return c == 1 })
	saWait(t, "idle unload after the retry", 5*time.Second, func() bool { return srv.GetDoc("r") == nil })
	assert.Equal(t, 0, count())

	st.failAll.Store(true)
	b := saDial(t, url, false)
	b.sendUpdate(t, saSole(2, "b"))
	saWait(t, "retained", 3*time.Second, func() bool { return count() == 1 })
	require.NoError(t, srv.CloseRoom("r", true))
	callsAtClose, _ := st.stats()
	time.Sleep(600 * time.Millisecond)
	callsAfter, _ := st.stats()
	assert.Equal(t, callsAtClose, callsAfter, "the retry timer outlived the room")
	assert.Equal(t, 0, count(), "the evicted residency still counts as retained")
}

// In eager-evict mode a room whose last-peer flush failed is evicted once a
// retry stores its batch.
func TestInteg_StoredAck_EagerModeEvictsAfterTheRetry(t *testing.T) {
	st := newSAStore()
	st.failAll.Store(true)
	srv, url := saServe(t, st, func(s *ygws.Server) { s.RoomIdleTimeout = 0 })
	a := saDial(t, url, false)
	a.sendUpdate(t, saSole(1, "a"))
	saWait(t, "a failed store", 2*time.Second, func() bool { c, _ := st.stats(); return c > 0 })
	_ = a.conn.Close()
	time.Sleep(300 * time.Millisecond)
	require.NotNil(t, srv.GetDoc("r"), "evicted with its batch unstored")
	st.failAll.Store(false)
	saWait(t, "eviction after the retry", 5*time.Second, func() bool { return srv.GetDoc("r") == nil })
	_, committed := st.stats()
	assert.Equal(t, 1, committed)
}

// Shutdown while answers wait on a slow store: every update is stored, and no
// 1 arrives before its store.
func TestInteg_StoredAck_ShutdownWithAnswersWaiting(t *testing.T) {
	st := newSAStore()
	blk := make(chan struct{})
	st.setBlock(blk)
	srv, url := saServe(t, st, nil)
	clients := make([]*saClient, 4)
	ups := make([][]byte, 4)
	for i := range clients {
		clients[i] = saDial(t, url, false)
		ups[i] = saSole(uint64(10+i), "k")
		clients[i].sendUpdate(t, ups[i])
	}
	saWait(t, "the store", 2*time.Second, func() bool { c, _ := st.stats(); return c > 0 })
	saWait(t, "every update applied", 2*time.Second, func() bool { return srv.PendingAcks() == len(clients) })
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done <- srv.Shutdown(ctx)
	}()
	time.Sleep(200 * time.Millisecond)
	close(blk)
	require.NoError(t, <-done)
	for i, c := range clients {
		for {
			e, ok := c.next(time.Second)
			if !ok || e.status == -1 {
				break
			}
			if e.status == 1 {
				assert.True(t, st.heldBy(t, e.at, ups[i]), "peer %d answered before stored", i)
			}
		}
	}
	d := st.reload(t)
	for _, u := range ups {
		held, err := crdt.DocContainsUpdateV1(d, u)
		require.NoError(t, err)
		assert.True(t, held)
	}
}

// A retained batch merges the updates that arrive during an outage; none is
// answered before the merged store commits.
func TestInteg_StoredAck_RetainedBatchMergesLaterUpdates(t *testing.T) {
	st := newSAStore()
	st.failAll.Store(true)
	_, url := saServe(t, st, nil)
	ups := saChain(1, 6)
	a := saDial(t, url, false)
	a.sendUpdate(t, ups[0])
	saWait(t, "the first failure", 2*time.Second, func() bool { c, _ := st.stats(); return c >= 1 })
	for _, u := range ups[1:] {
		a.sendUpdate(t, u)
		time.Sleep(30 * time.Millisecond)
	}
	_, early := a.next(300 * time.Millisecond)
	require.False(t, early, "answered during the outage")
	st.failAll.Store(false)
	for i := range ups {
		e, ok := a.next(3 * time.Second)
		require.True(t, ok)
		require.Equal(t, 1, e.status)
		assert.True(t, st.heldBy(t, e.at, ups[i]), "frame %d answered before stored", i)
	}
}

// An Update with an integrable part and a parked part waits for the parked
// part, which another peer's update completes, and for that to be stored.
func TestInteg_StoredAck_PartlyParkedUpdateWaitsForItsParkedPart(t *testing.T) {
	st := newSAStore()
	_, url := saServe(t, st, nil)
	u1, u2 := saTwo(9)
	partly, err := crdt.MergeUpdatesV1(saSole(11, "k"), u2)
	require.NoError(t, err)
	a := saDial(t, url, false)
	b := saDial(t, url, false)
	a.sendUpdate(t, partly)
	_, early := a.next(300 * time.Millisecond)
	require.False(t, early, "a partly parked Update was answered")
	blk := make(chan struct{})
	st.setBlock(blk)
	b.sendUpdate(t, u1)
	_, early = a.next(300 * time.Millisecond)
	close(blk)
	require.False(t, early, "answered while the dependency was unstored")
	e, ok := a.next(3 * time.Second)
	require.True(t, ok)
	require.Equal(t, 1, e.status)
	assert.True(t, st.heldBy(t, e.at, partly))
}

// An Update that stops at MaxIntegrateScan failed, so it is answered 0 at once,
// even while the store holds nothing of what it landed; the resends land one
// bound more each, and the one that completes it is answered 1 once the store
// holds all of it.
func TestInteg_StoredAck_ScanBoundTripAnswered0(t *testing.T) {
	const l, n = 200, 4
	state := crdt.EncodeStateAsUpdateV1(unmergedText(t, l), nil)
	update := scanningUpdate(t, n)
	st := newSAStore()
	srv, url := saServe(t, st, func(s *ygws.Server) { s.MaxIntegrateScan = 3 * l / 2 })
	a := saDial(t, url, false)
	a.sendUpdate(t, state)
	e, ok := a.next(3 * time.Second)
	require.True(t, ok)
	require.Equal(t, 1, e.status)

	blk := make(chan struct{})
	st.setBlock(blk)
	a.sendUpdate(t, update)
	e, ok = a.next(3 * time.Second)
	require.True(t, ok, "a tripped Update waited for the store")
	require.Equal(t, 0, e.status)
	require.Greater(t, len(srv.GetDoc("r").GetText("t").ToString()), l, "the trip landed part of the update")
	close(blk)

	statuses := []int{0}
	for e.status == 0 && len(statuses) <= n {
		a.sendUpdate(t, update)
		e, ok = a.next(3 * time.Second)
		require.True(t, ok)
		statuses = append(statuses, e.status)
	}
	require.Equal(t, 1, e.status, "the resends never completed the update: %v", statuses)
	assert.True(t, st.heldBy(t, e.at, update), "answered 1 before the store held the update")
	assert.Equal(t, 0, srv.PendingAcks())
}

// A peer that sends only what the store holds is still closed at MaxAckDelay
// while another peer's commit is unstored: its SyncStep2 cannot be told from a
// resend, so its answer waits for the stored prefix.
func TestInteg_StoredAck_CleanJoinerClosedAtTheTimeBoundDuringAnOutage(t *testing.T) {
	st := newSAStore()
	_, url := saServe(t, st, func(s *ygws.Server) { s.MaxAckDelay = 1500 * time.Millisecond })
	w := saDial(t, url, false)
	base := saChain(1, 2)
	w.sendUpdate(t, base[0])
	e, ok := w.next(2 * time.Second)
	require.True(t, ok)
	require.Equal(t, 1, e.status)
	st.failAll.Store(true)
	w.sendUpdate(t, base[1])
	time.Sleep(100 * time.Millisecond)
	j := saDial(t, url, false)
	j.sendStep2(t, base[0])
	e, ok = j.next(4 * time.Second)
	require.True(t, ok)
	assert.Equal(t, -1, e.status)
	assert.Equal(t, 4503, e.code)
}

// The strict per-update path keeps a failed update in order and stores it on
// the retry timer; answers follow.
func TestInteg_StoredAck_StrictPathRetainsAndRetriesInOrder(t *testing.T) {
	st := newSAStore()
	st.failNext = 2
	_, url := saServe(t, st, func(s *ygws.Server) { s.PersistCoalesceWindow = -1 })
	ups := saChain(1, 3)
	a := saDial(t, url, false)
	for _, u := range ups {
		a.sendUpdate(t, u)
	}
	for i := range ups {
		e, ok := a.next(3 * time.Second)
		require.True(t, ok)
		require.Equal(t, 1, e.status)
		assert.True(t, st.heldBy(t, e.at, ups[i]), "frame %d answered before stored", i)
	}
	_, committed := st.stats()
	assert.Equal(t, 3, committed)
}

// The stored prefix is contiguous: a later commit stored while an earlier one
// has not reached the worker releases nothing numbered with the earlier one.
func TestInteg_StoredAck_StoredPrefixIsContiguous(t *testing.T) {
	u1, _ := saTwo(7)
	x := saSole(21, "x")
	st := newSAStore()
	gate := make(chan struct{})
	entered := make(chan struct{})
	var first atomic.Bool
	_, url := saServe(t, st, func(s *ygws.Server) {
		s.OnLoadDocument = func(_ context.Context, _ string, doc *crdt.Doc) error {
			// Holds only the first commit before the persistence observer;
			// later commits pass.
			doc.OnUpdate(func([]byte, any) {
				if first.CompareAndSwap(false, true) {
					close(entered)
					<-gate
				}
			})
			return nil
		}
	})
	a := saDial(t, url, false)
	b := saDial(t, url, false)
	c := saDial(t, url, false)
	a.sendUpdate(t, u1) // commit 1, held before the worker sees it
	<-entered
	b.sendUpdate(t, u1) // held content: numbered 1
	time.Sleep(50 * time.Millisecond)
	c.sendUpdate(t, x) // commit 2: reaches the worker and is stored
	saWait(t, "commit 2 stored", 2*time.Second, func() bool { _, n := st.stats(); return n == 1 })
	_, early := b.next(300 * time.Millisecond)
	_, earlyC := c.next(10 * time.Millisecond)
	close(gate)
	require.False(t, early, "B was answered for commit 1 while only commit 2 was stored")
	require.False(t, earlyC, "C was answered while commit 1 below it was unstored")
	for _, cl := range []*saClient{a, b, c} {
		e, ok := cl.next(3 * time.Second)
		require.True(t, ok)
		assert.Equal(t, 1, e.status)
	}
}

// A parked answer re-checked at a release that stored an earlier commit waits
// for the commit that completed it, still unstored at that release.
func TestInteg_StoredAck_ParkedAnswerWaitsForTheCommitThatCompletedIt(t *testing.T) {
	u1, u2 := saTwo(7)
	st := newSAStore()
	g1, g2 := make(chan struct{}), make(chan struct{})
	st.gates = []chan struct{}{g1, g2}
	_, url := saServe(t, st, nil)
	a := saDial(t, url, false)
	b := saDial(t, url, false)
	a.sendUpdate(t, u2) // parks
	b.sendUpdate(t, saSole(21, "x"))
	saWait(t, "the first store", 2*time.Second, func() bool { c, _ := st.stats(); return c == 1 })
	b.sendUpdate(t, u1) // completes A's update in a commit the busy worker has not taken
	time.Sleep(50 * time.Millisecond)
	close(g1) // the first store commits and releases; the completing commit is unstored
	saWait(t, "the second store", 2*time.Second, func() bool { c, _ := st.stats(); return c == 2 })
	_, early := a.next(300 * time.Millisecond)
	close(g2)
	require.False(t, early, "A was answered before the commit completing its update was stored")
	e, ok := a.next(3 * time.Second)
	require.True(t, ok)
	assert.Equal(t, 1, e.status)
	assert.True(t, st.heldBy(t, e.at, u2))
}

// The bytes a parked answer holds against MaxParkedAckBytes are given back
// when it is sent and when its peer leaves.
func TestInteg_StoredAck_ParkedBytesGivenBack(t *testing.T) {
	u1, u2 := saTwo(7)
	_, v2 := saTwo(8)
	_, w2 := saTwo(9)
	st := newSAStore()
	_, url := saServe(t, st, func(s *ygws.Server) { s.MaxParkedAckBytes = len(u2) + len(u2)/2 })
	a := saDial(t, url, false)
	a.sendUpdate(t, u2) // parks
	a.sendStep2(t, u1)  // completes it: both answered
	for range 2 {
		e, ok := a.next(2 * time.Second)
		require.True(t, ok)
		require.Equal(t, 1, e.status)
	}
	a.sendUpdate(t, v2) // parks again: the first one's bytes must be free
	_, closed := a.next(300 * time.Millisecond)
	require.False(t, closed, "the bytes of a sent parked answer still count")
	_ = a.conn.Close()
	time.Sleep(200 * time.Millisecond)
	b := saDial(t, url, false)
	b.sendUpdate(t, w2) // parks: the departed peer's bytes must be free
	_, closed = b.next(300 * time.Millisecond)
	require.False(t, closed, "the bytes of a departed peer's parked answer still count")
}

// While a caller such as Apply is inside a room whose store failed
// permanently, the room cannot close yet: its peers and any joiner get the
// stored close, nothing more of it is stored, and the instance is gone once
// the caller leaves.
func TestInteg_StoredAck_PermanentFailureWithACallerInside(t *testing.T) {
	st := newSAStore()
	st.permanent = fmt.Errorf("gone: %w: %w", ygws.ErrStorePermanent, &ygws.PeerClose{Code: 4410, Reason: "gone"})
	srv, url := saServe(t, st, nil)
	w := saDial(t, url, false)
	inside, write, wrote, leave := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	applyDone := make(chan error, 1)
	go func() {
		applyDone <- srv.Apply(context.Background(), "r", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
			close(inside)
			<-write
			m := doc.GetMap("srv")
			transact(func(txn *crdt.Transaction) { m.Set(txn, "late", 1) })
			close(wrote)
			<-leave
		})
	}()
	<-inside
	w.sendUpdate(t, saSole(1, "a"))
	e, ok := w.next(2 * time.Second)
	require.True(t, ok)
	assert.Equal(t, -1, e.status)
	assert.Equal(t, 4410, e.code)

	j := saDial(t, url, false) // joins the same instance while it cannot close
	e, ok = j.next(2 * time.Second)
	require.True(t, ok)
	assert.Equal(t, 4410, e.code, "a joiner of the failed instance gets its close")

	close(write)
	<-wrote
	time.Sleep(200 * time.Millisecond) // past the coalescing window
	calls, _ := st.stats()
	assert.Equal(t, 1, calls, "a room that failed permanently was stored again")

	close(leave)
	require.NoError(t, <-applyDone)
	saWait(t, "the instance gone", 3*time.Second, func() bool { return srv.GetDoc("r") == nil })
}

// While a retry is pending, new updates join the retained batch without
// arming the coalescing timers: the retry timer alone drives the next store.
func TestInteg_StoredAck_RetryTimerAloneDrivesARetainedBatch(t *testing.T) {
	st := newSAStore()
	st.failAll.Store(true)
	_, url := saServe(t, st, func(s *ygws.Server) {
		s.RetainedRetryFirst, s.RetainedRetryMax = time.Second, time.Second
	})
	ups := saChain(1, 5)
	a := saDial(t, url, false)
	a.sendUpdate(t, ups[0])
	saWait(t, "the first failure", 2*time.Second, func() bool { c, _ := st.stats(); return c == 1 })
	for _, u := range ups[1:] {
		a.sendUpdate(t, u)
		time.Sleep(40 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	calls, _ := st.stats()
	assert.Equal(t, 1, calls, "a store before the retry timer fired")
	st.failAll.Store(false)
	for range ups {
		e, ok := a.next(3 * time.Second)
		require.True(t, ok)
		require.Equal(t, 1, e.status)
	}
}

// A flush's answers are sent before the compaction it triggers runs.
func TestInteg_StoredAck_AnswersReleasedBeforeCompaction(t *testing.T) {
	st := newSAStore()
	st.compactEntered, st.compactBlock = make(chan struct{}), make(chan struct{})
	block := st.compactBlock
	defer close(block)
	_, url := saServe(t, st, func(s *ygws.Server) { s.CompactEvery = 1 })
	a := saDial(t, url, false)
	a.sendUpdate(t, saSole(1, "a"))
	e, ok := a.next(2 * time.Second)
	require.True(t, ok, "the answer waited for the compaction")
	assert.Equal(t, 1, e.status)
}

// Without StoredAck answers do not wait for the store.
func TestInteg_StoredAck_OffAnswersAtOnce(t *testing.T) {
	st := newSAStore()
	blk := make(chan struct{})
	st.setBlock(blk)
	defer close(blk)
	srv, url := saServe(t, st, func(s *ygws.Server) { s.StoredAck = false })
	a := saDial(t, url, false)
	a.sendUpdate(t, saSole(1, "a"))
	e, ok := a.next(time.Second)
	require.True(t, ok)
	assert.Equal(t, 1, e.status)
	assert.Equal(t, 0, srv.PendingAcks())
}
