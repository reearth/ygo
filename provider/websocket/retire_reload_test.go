package websocket

import (
	"context"
	"errors"
	"net/http/httptest"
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
// runs before an update is kept and onLoad before a load.
type logStore struct {
	mu      sync.Mutex
	updates [][]byte
	onStore func()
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
		f()
	}
	l.mu.Lock()
	l.updates = append(l.updates, append([]byte(nil), update...))
	l.mu.Unlock()
	return nil
}

// holdNextStore holds the next StoreUpdate until release, which the test's
// cleanup also calls; storing closes when it starts.
func (l *logStore) holdNextStore(t *testing.T) (storing <-chan struct{}, release func()) {
	t.Helper()
	started, held := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(held) }) }
	t.Cleanup(release)
	l.mu.Lock()
	l.onStore = func() {
		l.mu.Lock()
		l.onStore = nil
		l.mu.Unlock()
		close(started)
		<-held
	}
	l.mu.Unlock()
	return started, release
}

// lateEditAtForceClose force-closes a room while a peer that joined during
// the close's flush commits an edit, and holds the old worker's exit flush,
// which stores that edit, until releaseExit; closed reports the close.
func lateEditAtForceClose(t *testing.T) (s *Server, store *logStore, rm *room, releaseExit func(), closed <-chan error) {
	t.Helper()
	store = &logStore{}
	s = NewServerWithPersistence(store)
	s.PersistCoalesceWindow = time.Hour
	s.PersistCoalesceMaxWait = time.Hour
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)

	writeAndLeave(t, s, "r", "a")
	s.rmu.RLock()
	rm = s.rooms["r"]
	s.rmu.RUnlock()

	flushing, releaseFlush := store.holdNextStore(t)
	done := make(chan error, 1)
	go func() { done <- s.CloseRoom("r", true) }()
	awaitStore(t, flushing)

	c, _, err := gws.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/r", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.True(t, waitFor(func() bool { return peerCount(s, "r") == 1 }), "the late peer never registered")
	d := crdt.New(crdt.WithClientID(1000))
	txt := d.GetText("t")
	d.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "b", nil) })
	require.NoError(t, c.WriteMessage(gws.BinaryMessage, encodeBroadcastWire(crdt.EncodeStateAsUpdateV1(d, nil))))
	require.True(t, waitFor(func() bool { return len(rm.doc.GetText("t").ToString()) == 2 }), "the late peer's edit never applied")

	exiting, releaseExit := store.holdNextStore(t)
	releaseFlush()
	awaitStore(t, exiting)
	return s, store, rm, releaseExit, done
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

func requireClosed(t *testing.T, closed <-chan error) {
	t.Helper()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the force close never returned")
	}
}

// A force close deletes the room while a peer that joined during its flush
// still has an edit on its way to the store. A reload of the room in that
// window loads only once the old room has stored it.
func TestCloseRoom_Force_ReloadWaitsForLatePeerEdit(t *testing.T) {
	s, store, rm, releaseExit, closed := lateEditAtForceClose(t)
	var exitDone, loadedEarly atomic.Bool
	store.mu.Lock()
	store.onLoad = func() { loadedEarly.Store(!exitDone.Load()) }
	store.mu.Unlock()

	type result struct {
		text string
		err  error
	}
	reloaded := make(chan result, 1)
	go func() {
		text, err := readRoom(context.Background(), s, "r")
		reloaded <- result{text, err}
	}()
	require.True(t, waitFor(func() bool {
		s.rmu.RLock()
		defer s.rmu.RUnlock()
		cur, ok := s.rooms["r"]
		return ok && cur != rm
	}), "the reload never started")
	time.Sleep(20 * time.Millisecond) // room for an unguarded load to run early

	exitDone.Store(true)
	releaseExit()
	requireClosed(t, closed)
	select {
	case got := <-reloaded:
		require.NoError(t, got.err)
		assert.False(t, loadedEarly.Load(), "the reload read the store before the old room stored its last edit")
		assert.Equal(t, rm.doc.GetText("t").ToString(), got.text, "the reloaded room lost the late peer's edit")
	case <-time.After(5 * time.Second):
		t.Fatal("the reload never finished")
	}
}

// A reload whose context ends while it waits on the old room returns the
// context's error and leaves no room behind; a later reload sees the edit.
func TestCloseRoom_Force_CancelledReloadStopsWaiting(t *testing.T) {
	s, _, rm, releaseExit, closed := lateEditAtForceClose(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, err := readRoom(ctx, s, "r")
		errc <- err
	}()
	select {
	case err := <-errc:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled reload kept waiting on the old room")
	}
	assert.Equal(t, 0, roomCount(s), "the cancelled reload left its room behind")

	releaseExit()
	requireClosed(t, closed)
	got, err := readRoom(context.Background(), s, "r")
	require.NoError(t, err)
	assert.Equal(t, rm.doc.GetText("t").ToString(), got)
}
