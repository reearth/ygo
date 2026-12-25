package websocket

import (
	"context"
	"errors"
	"math/rand"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
)

// logStore keeps every stored update and loads their merge; onStore, when set,
// runs before an update is kept and can refuse it, and onLoad runs before a load.
type logStore struct {
	mu      sync.Mutex
	updates [][]byte
	onStore func() error
	onLoad  func()
}

func (l *logStore) LoadDoc(string) ([]byte, error) {
	l.mu.Lock()
	f := l.onLoad
	l.mu.Unlock()
	if f != nil {
		f()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.updates) == 0 {
		return nil, nil
	}
	return crdt.MergeUpdatesV1(l.updates...)
}

func (l *logStore) StoreUpdate(_ string, update []byte) error {
	l.mu.Lock()
	f := l.onStore
	l.mu.Unlock()
	if f != nil {
		if err := f(); err != nil {
			return err
		}
	}
	l.mu.Lock()
	l.updates = append(l.updates, append([]byte(nil), update...))
	l.mu.Unlock()
	return nil
}

func (l *logStore) setOnStore(f func() error) {
	l.mu.Lock()
	l.onStore = f
	l.mu.Unlock()
}

// holdNextStore holds the next StoreUpdate until release, which the test's
// cleanup also calls; storing closes when it starts.
func (l *logStore) holdNextStore(t *testing.T) (storing <-chan struct{}, release func()) {
	t.Helper()
	started, held := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(held) }) }
	t.Cleanup(release)
	l.setOnStore(func() error {
		l.setOnStore(nil)
		close(started)
		<-held
		return nil
	})
	return started, release
}

// loadedBefore reports, once release has run, whether a load read the store
// before it.
func (l *logStore) loadedBefore() (release func(), early func() bool) {
	var released, loadedEarly atomic.Bool
	l.mu.Lock()
	l.onLoad = func() { loadedEarly.Store(loadedEarly.Load() || !released.Load()) }
	l.mu.Unlock()
	return func() { released.Store(true) }, loadedEarly.Load
}

func newLogServer(t *testing.T, configure func(*Server)) (*Server, *logStore, string) {
	t.Helper()
	store := &logStore{}
	s := NewServerWithPersistence(store)
	s.PersistCoalesceWindow = time.Hour
	s.PersistCoalesceMaxWait = time.Hour
	if configure != nil {
		configure(s)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return s, store, "ws" + strings.TrimPrefix(ts.URL, "http") + "/r"
}

func residentRoom(s *Server, name string) *room {
	s.rmu.RLock()
	defer s.rmu.RUnlock()
	return s.rooms[name]
}

// dialAndEdit joins url as a new client and sends it an insert of text.
func dialAndEdit(t *testing.T, url, text string, client crdt.ClientID) *gws.Conn {
	t.Helper()
	c, _, err := gws.DefaultDialer.Dial(url, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	if text != "" {
		d := crdt.New(crdt.WithClientID(client))
		txt := d.GetText("t")
		d.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, text, nil) })
		require.NoError(t, c.WriteMessage(gws.BinaryMessage, encodeBroadcastWire(crdt.EncodeStateAsUpdateV1(d, nil))))
	}
	return c
}

// readRoom returns the room's text through Apply, which loads it if needed.
func readRoom(ctx context.Context, s *Server, name string) (string, error) {
	var got string
	err := s.Apply(ctx, name, func(doc *crdt.Doc, _ func(func(*crdt.Transaction))) {
		got = doc.GetText("t").ToString()
	})
	if errors.Is(err, ErrNoChanges) {
		err = nil
	}
	return got, err
}

type readResult struct {
	text string
	err  error
}

func readRoomAsync(s *Server, name string) <-chan readResult {
	ch := make(chan readResult, 1)
	go func() {
		text, err := readRoom(context.Background(), s, name)
		ch <- readResult{text, err}
	}()
	return ch
}

// awaitReloadStarted waits for a placeholder that replaces old to either wait
// for old's worker or load early.
func awaitReloadStarted(t *testing.T, s *Server, old *room, loadedEarly func() bool) {
	t.Helper()
	require.True(t, waitFor(func() bool {
		cur := residentRoom(s, "r")
		return cur != nil && cur != old && (loaderParked() || loadedEarly())
	}), "the reload never started")
}

// loaderParked reports whether a goroutine is blocked in loadRoom itself, which
// receives only from its predecessor's retirement.
func loaderParked() bool {
	buf := make([]byte, 1<<16)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for _, g := range strings.Split(string(buf), "\n\n") {
		lines := strings.Split(g, "\n")
		if !strings.Contains(lines[0], "[chan receive") {
			continue
		}
		for _, l := range lines[1:] {
			if strings.HasPrefix(l, "\t") || strings.HasPrefix(l, "runtime.") {
				continue
			}
			if strings.HasPrefix(l, "github.com/reearth/ygo/provider/websocket.(*Server).loadRoom(") {
				return true
			}
			break
		}
	}
	return false
}

// serverClosed returns a channel closed once the server has closed c.
func serverClosed(c *gws.Conn) <-chan struct{} {
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}()
	return gone
}

func awaitResult[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("%s never finished", what)
		var zero T
		return zero
	}
}

// A reload after a force close waits for a late peer's edit to be stored.
func TestCloseRoom_Force_ReloadWaitsForLatePeerEdit(t *testing.T) {
	s, store, url := newLogServer(t, nil)
	writeAndLeave(t, s, "r", "a")
	rm := residentRoom(s, "r")

	flushing, releaseFlush := store.holdNextStore(t)
	closed := make(chan error, 1)
	go func() { closed <- s.CloseRoom("r", true) }()
	awaitStore(t, flushing)

	dialAndEdit(t, url, "b", 1000)
	require.True(t, waitFor(func() bool { return len(rm.doc.GetText("t").ToString()) == 2 }), "the late peer's edit never applied")

	// The old worker's exit flush stores b; hold it while the room reloads.
	exiting, releaseExit := store.holdNextStore(t)
	releaseFlush()
	awaitStore(t, exiting)
	exitDone, loadedEarly := store.loadedBefore()
	reloaded := readRoomAsync(s, "r")
	awaitReloadStarted(t, s, rm, loadedEarly)

	exitDone()
	releaseExit()
	require.NoError(t, awaitResult(t, closed, "the force close"))
	got := awaitResult(t, reloaded, "the reload")
	require.NoError(t, got.err)
	assert.False(t, loadedEarly(), "the reload read the store before the old room stored its last edit")
	assert.Equal(t, rm.doc.GetText("t").ToString(), got.text, "the reloaded room lost the late peer's edit")
}

// A close whose flush failed deletes the room with the batch still to store,
// which the old worker retries as it exits; a reload waits for that retry.
func TestCloseRoom_ReloadWaitsForFailedFlushRetry(t *testing.T) {
	for _, cancelClose := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "cancel after removal"}[cancelClose], func(t *testing.T) {
			s, store, _ := newLogServer(t, func(s *Server) { s.CancelRoomCloseWaits = cancelClose })
			writeAndLeave(t, s, "r", "a")
			rm := residentRoom(s, "r")

			started, held := make(chan struct{}), make(chan struct{})
			releaseExit := sync.OnceFunc(func() { close(held) })
			t.Cleanup(releaseExit)
			var calls atomic.Int32
			store.setOnStore(func() error {
				switch calls.Add(1) {
				case 1:
					return errors.New("store unavailable")
				case 2:
					close(started)
					<-held
				}
				return nil
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			closed := make(chan error, 1)
			go func() {
				if cancelClose {
					closed <- s.CloseRoomContext(ctx, "r", false)
				} else {
					closed <- s.CloseRoom("r", false)
				}
			}()
			awaitStore(t, started)
			if cancelClose {
				cancel()
				require.ErrorIs(t, awaitResult(t, closed, "the close to stop waiting for the retry"), context.Canceled)
			}
			exitDone, loadedEarly := store.loadedBefore()
			reloaded := readRoomAsync(s, "r")
			awaitReloadStarted(t, s, rm, loadedEarly)

			exitDone()
			releaseExit()
			if !cancelClose {
				require.NoError(t, awaitResult(t, closed, "the close"))
			}
			got := awaitResult(t, reloaded, "the reload")
			require.NoError(t, got.err)
			assert.False(t, loadedEarly(), "the reload read the store before the old room retried its failed flush")
			assert.Equal(t, "a", got.text)
		})
	}
}

// A hook running on a late peer's connection can Apply its own room after a
// force close deleted it: the reload does not wait for that connection to end.
func TestCloseRoom_Force_LatePeerHookCanApplyItsRoom(t *testing.T) {
	for _, hookName := range []string{"OnPeerUpdate", "OnFirstPeer"} {
		t.Run(hookName, func(t *testing.T) {
			var (
				old     atomic.Pointer[room]
				srv     atomic.Pointer[Server]
				applied = make(chan struct{})
				result  = make(chan readResult, 1)
			)
			// applyAfterDelete waits for the force close to delete the room,
			// then reads it through Apply, which loads a new one.
			applyAfterDelete := func() {
				s := srv.Load()
				if !waitFor(func() bool { return residentRoom(s, "r") != old.Load() }) {
					result <- readResult{err: errors.New("the room was never deleted")}
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				text, err := readRoom(ctx, s, "r")
				result <- readResult{text, err}
			}
			s, store, url := newLogServer(t, func(s *Server) {
				switch hookName {
				case "OnPeerUpdate":
					s.OnPeerUpdate = func(_ PeerUpdateInfo, apply func() error) error {
						err := apply()
						close(applied)
						applyAfterDelete()
						return err
					}
				case "OnFirstPeer":
					s.OnFirstPeer = func(context.Context, string) {
						if old.Load() != nil {
							applyAfterDelete()
						}
					}
				}
			})
			srv.Store(s)
			writeAndLeave(t, s, "r", "a")
			rm := residentRoom(s, "r")
			old.Store(rm)

			flushing, releaseFlush := store.holdNextStore(t)
			closed := make(chan error, 1)
			go func() { closed <- s.CloseRoom("r", true) }()
			awaitStore(t, flushing)

			want := "a"
			if hookName == "OnPeerUpdate" {
				dialAndEdit(t, url, "b", 1000)
				awaitResult(t, applied, "the late peer's edit")
				want = rm.doc.GetText("t").ToString()
			} else {
				dialAndEdit(t, url, "", 0)
				require.True(t, waitFor(func() bool { return peerCount(s, "r") == 1 }), "the late peer never registered")
			}
			releaseFlush()

			got := awaitResult(t, result, "the hook's Apply")
			require.NoError(t, got.err, "the hook's Apply waited on its own connection")
			assert.Equal(t, want, got.text)
			require.NoError(t, awaitResult(t, closed, "the force close"))
		})
	}
}

// A late peer's update applied once the reload may load is refused, so it
// never lands in the old room behind the reload's back.
func TestCloseRoom_Force_LateApplyAfterReloadMayLoadIsRefused(t *testing.T) {
	var (
		old      atomic.Pointer[room]
		srv      atomic.Pointer[Server]
		entered  = make(chan struct{})
		applyErr = make(chan error, 1)
	)
	s, store, url := newLogServer(t, func(s *Server) {
		s.OnPeerUpdate = func(_ PeerUpdateInfo, apply func() error) error {
			close(entered)
			rm := old.Load()
			if !waitFor(func() bool {
				s := srv.Load()
				s.rmu.RLock()
				defer s.rmu.RUnlock()
				return rm.retired != nil
			}) {
				applyErr <- errors.New("the room never retired")
				return nil
			}
			select {
			case <-rm.retired:
			case <-time.After(5 * time.Second):
			}
			err := apply()
			applyErr <- err
			return err
		}
	})
	srv.Store(s)
	writeAndLeave(t, s, "r", "a")
	rm := residentRoom(s, "r")
	old.Store(rm)

	flushing, releaseFlush := store.holdNextStore(t)
	closed := make(chan error, 1)
	go func() { closed <- s.CloseRoom("r", true) }()
	awaitStore(t, flushing)
	dialAndEdit(t, url, "b", 1000)
	awaitResult(t, entered, "the late peer's update")
	releaseFlush()
	// Reload as soon as the room is gone, so the reload waits on the old one.
	require.True(t, waitFor(func() bool { return residentRoom(s, "r") != rm }), "the room was never deleted")
	reloaded := readRoomAsync(s, "r")

	err := awaitResult(t, applyErr, "the late apply")
	require.NoError(t, awaitResult(t, closed, "the force close"))
	got := awaitResult(t, reloaded, "the reload")
	require.NoError(t, got.err)
	require.ErrorIs(t, err, errRoomClosed, "an update was applied to the old room after the reload could load")
	assert.NotContains(t, got.text, "b", "a refused update reached the store")
}

// A force close does not remove a room while a late peer's update is still
// being applied: it waits for the apply with the room resident, so an
// observer of that apply can Apply the room, and then stores the update.
func TestCloseRoom_Force_WaitsForApplyInFlight(t *testing.T) {
	s, store, url := newLogServer(t, nil)
	writeAndLeave(t, s, "r", "a")
	rm := residentRoom(s, "r")
	var armed atomic.Bool
	blocked, unblock := make(chan struct{}), make(chan struct{})
	var unblockOnce sync.Once
	release := func() { unblockOnce.Do(func() { close(unblock) }) }
	t.Cleanup(release)
	observerRead := make(chan readResult, 1)
	// Type observers fire before the persistence observer, so this holds the
	// late peer's apply before its update reaches the worker.
	rm.doc.GetText("t").Observe(func(crdt.YTextEvent) {
		if armed.CompareAndSwap(true, false) {
			close(blocked)
			<-unblock
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			text, err := readRoom(ctx, s, "r")
			observerRead <- readResult{text, err}
		}
	})

	flushing, releaseFlush := store.holdNextStore(t)
	closed := make(chan error, 1)
	go func() { closed <- s.CloseRoom("r", true) }()
	awaitStore(t, flushing)
	armed.Store(true)
	late := serverClosed(dialAndEdit(t, url, "b", 1000))
	awaitResult(t, blocked, "the late peer's apply")

	releaseFlush()
	awaitResult(t, late, "the close of the late peer")
	select {
	case err := <-closed:
		t.Fatalf("the close returned %v during an apply", err)
	default:
	}
	assert.Same(t, rm, residentRoom(s, "r"), "the close removed the room during an apply")

	release()
	got := awaitResult(t, observerRead, "the observer's Apply")
	require.NoError(t, got.err)
	require.NoError(t, awaitResult(t, closed, "the force close"))
	reloaded, err := readRoom(context.Background(), s, "r")
	require.NoError(t, err)
	assert.Equal(t, rm.doc.GetText("t").ToString(), reloaded, "the reloaded room lost the late peer's edit")
	assert.Len(t, reloaded, 2)
}

// Clients reconnecting together during a force close's flush send their state
// as they join; the close waits for those updates rather than refusing, and
// stores them.
func TestCloseRoom_Force_ReconnectBurstDoesNotRefuse(t *testing.T) {
	s, store, url := newLogServer(t, nil)
	writeAndLeave(t, s, "r", "a")
	rm := residentRoom(s, "r")
	// Hold the first update's apply, so one is in flight when the flush ends.
	var armed atomic.Bool
	blocked, unblock := make(chan struct{}), make(chan struct{})
	var unblockOnce sync.Once
	release := func() { unblockOnce.Do(func() { close(unblock) }) }
	t.Cleanup(release)
	rm.doc.GetText("t").Observe(func(crdt.YTextEvent) {
		if armed.CompareAndSwap(true, false) {
			close(blocked)
			<-unblock
		}
	})

	flushing, releaseFlush := store.holdNextStore(t)
	closed := make(chan error, 1)
	go func() { closed <- s.CloseRoom("r", true) }()
	awaitStore(t, flushing)

	const clients = 30
	big := strings.Repeat("x", 4096)
	conns := make([]*gws.Conn, clients)
	gone := make([]<-chan struct{}, clients)
	updates := make([][]byte, clients)
	for i := range conns {
		c, _, err := gws.DefaultDialer.Dial(url, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		conns[i] = c
		gone[i] = serverClosed(c)
		d := crdt.New(crdt.WithClientID(crdt.ClientID(1000 + i)))
		txt := d.GetText("t")
		d.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, big, nil) })
		updates[i] = encodeBroadcastWire(crdt.EncodeStateAsUpdateV1(d, nil))
	}
	require.True(t, waitFor(func() bool { return peerCount(s, "r") == clients }), "the clients never registered")
	armed.Store(true)
	var wg sync.WaitGroup
	for i, c := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = c.WriteMessage(gws.BinaryMessage, updates[i])
		}()
	}
	wg.Wait()
	awaitResult(t, blocked, "the first update's apply")
	releaseFlush()
	// The close closes the peers only once it waits for the held apply.
	select {
	case <-gone[0]:
	case err := <-closed:
		t.Fatalf("the close returned %v while an apply was held", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the close never waited for the held apply")
	}
	release()

	require.NoError(t, awaitResult(t, closed, "the force close"), "a reconnect burst refused the force close")
	reloaded, err := readRoom(context.Background(), s, "r")
	require.NoError(t, err)
	assert.Equal(t, rm.doc.GetText("t").ToString(), reloaded, "the reloaded room lost edits applied during the close")
}

// scatteredState returns an update of thousands of items, so each apply of
// it takes a while and concurrent applies overlap.
func scatteredState() []byte {
	src := crdt.New(crdt.WithClientID(1))
	txt := src.GetText("t")
	rnd := rand.New(rand.NewSource(1))
	for range 5000 {
		pos := rnd.Intn(txt.Len() + 1)
		src.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, pos, "x", nil) })
	}
	return encodeBroadcastWire(crdt.EncodeStateAsUpdateV1(src, nil))
}

// sendUntilClosed sends msg on c back to back until c fails or stop closes.
func sendUntilClosed(c *gws.Conn, msg []byte, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		if c.WriteMessage(gws.BinaryMessage, msg) != nil {
			return
		}
	}
}

// forceCloseUnderLoad force-closes "r" during a held flush while load runs,
// and returns the close's result once load has some update being applied.
func forceCloseUnderLoad(t *testing.T, load func(s *Server, url string, stop <-chan struct{}, wg *sync.WaitGroup)) error {
	t.Helper()
	s, store, url := newLogServer(t, nil)
	writeAndLeave(t, s, "r", "a")
	flushing, releaseFlush := store.holdNextStore(t)
	closed := make(chan error, 1)
	go func() { closed <- s.CloseRoom("r", true) }()
	awaitStore(t, flushing)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	t.Cleanup(func() {
		close(stop)
		wg.Wait()
	})
	load(s, url, stop, &wg)
	require.True(t, waitFor(func() bool {
		rm := residentRoom(s, "r")
		rm.mu.Lock()
		defer rm.mu.Unlock()
		return rm.applying > 0
	}), "no update was being applied")
	releaseFlush()
	// The close ends after a bounded number of passes, each waiting out an
	// apply, so a starved runner can take seconds; only a close that never
	// ends fails, with the goroutines dumped once it is slow to tell the two
	// apart.
	select {
	case err := <-closed:
		return err
	case <-time.After(5 * time.Second):
	}
	buf := make([]byte, 1<<20)
	t.Logf("the force close is still running after 5s:\n%s", buf[:runtime.Stack(buf, true)])
	select {
	case err := <-closed:
		return err
	case <-time.After(55 * time.Second):
		t.Fatal("the load held the force close")
		return nil
	}
}

// Late peers that keep sending while a force close waits for their updates do
// not hold it: it closes the peers sending them.
func TestCloseRoom_Force_ContinuousSendersDoNotHoldTheClose(t *testing.T) {
	msg := scatteredState()
	err := forceCloseUnderLoad(t, func(_ *Server, url string, stop <-chan struct{}, wg *sync.WaitGroup) {
		for range 8 {
			c, _, err := gws.DefaultDialer.Dial(url, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.Close() })
			wg.Add(1)
			go func() {
				defer wg.Done()
				sendUntilClosed(c, msg, stop)
			}()
		}
	})
	require.NoError(t, err)
}

// Peers that keep joining and sending do not hold a force close, which may
// still return ErrRoomInUse.
func TestCloseRoom_Force_JoinStreamDoesNotHoldTheClose(t *testing.T) {
	msg := scatteredState()
	err := forceCloseUnderLoad(t, func(_ *Server, url string, stop <-chan struct{}, wg *sync.WaitGroup) {
		for range 32 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					c, _, err := gws.DefaultDialer.Dial(url, nil)
					if err != nil {
						continue
					}
					sendUntilClosed(c, msg, stop)
					_ = c.Close()
				}
			}()
		}
	})
	if err != nil {
		require.ErrorIs(t, err, ErrRoomInUse)
	}
}
