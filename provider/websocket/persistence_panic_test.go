package websocket

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
)

// panickingClock is a fakeClock whose timers of duration at panic as they are
// created.
type panickingClock struct {
	*fakeClock
	at time.Duration
}

func (c panickingClock) newTimer(d time.Duration) wsTimer {
	if d == c.at {
		panic("timer exploded")
	}
	return c.fakeClock.newTimer(d)
}

// failRoomAdapter is a recordAdapter whose stores for room fail transiently.
type failRoomAdapter struct {
	recordAdapter
	room string
}

func (a *failRoomAdapter) StoreUpdate(name string, u []byte) error {
	if name == a.room {
		return errors.New("store unavailable")
	}
	return a.recordAdapter.StoreUpdate(name, u)
}

func (a *failRoomAdapter) StoreUpdateContext(ctx context.Context, name string, u []byte) error {
	if name == a.room {
		return errors.New("store unavailable")
	}
	return a.recordAdapter.StoreUpdateContext(ctx, name, u)
}

// logBuffer is a bytes.Buffer safe for the standard logger's writes from
// several goroutines.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) count(s string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Count(b.buf.String(), s)
}

// captureLog routes the standard logger to a buffer until t ends.
func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	b := &logBuffer{}
	prev := log.Writer()
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(prev) })
	return b
}

// resident reports whether name holds instance r.
func resident(s *Server, name string, r *room) bool {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	return s.rooms[name] == r
}

// A merge that panics falls back to storing each update by itself, as a merge
// error does: nothing is lost, and the room stays open.
func TestPersistCoalesce_MergePanicFallsBack(t *testing.T) {
	logs := captureLog(t)
	a := &recordAdapter{}
	fc := newFakeClock()
	s := newCoalesceServer(a, fc, 50*time.Millisecond, 500*time.Millisecond)
	s.mergeFn = func(...[]byte) ([]byte, error) { panic("merge exploded") }
	r, _, err := s.getOrCreateRoom(context.Background(), "doc1")
	require.NoError(t, err)

	const n = 3
	for batch := 1; batch <= 2; batch++ {
		for range n {
			applyEdit(r, "q", 0)
		}
		var last *fakeTimer
		for range n {
			last = fc.nextTimerOfDur(t, 50*time.Millisecond)
		}
		last.fire()
		assert.Eventually(t, func() bool { return a.count() == batch*n }, time.Second, 5*time.Millisecond,
			"a merge panic should fall back to individual stores")
	}
	assert.Equal(t, 1, logs.count("MergeUpdates panic for room"), "a merge that keeps panicking logs its stack once")
	assert.Equal(t, 2, logs.count("storing individually"), "each fallback is reported")
	assert.False(t, r.permanent.Load(), "a merge panic must not end the room")
	assert.True(t, resident(s, "doc1", r), "a merge panic must not close the room")
	require.NoError(t, s.Shutdown(context.Background()))
}

// Any other panic in a room's persistence worker ends that room instance as a
// permanent store failure does, answers a flush waiting on the worker, and
// leaves the process and every other room running.
func TestPersistCoalesce_WorkerPanicEndsOnlyItsRoom(t *testing.T) {
	const window, retry = 50 * time.Millisecond, 7 * time.Millisecond
	a := &failRoomAdapter{room: "doc1"}
	fc := newFakeClock()
	s := newCoalesceServer(a, fc, window, 500*time.Millisecond)
	s.clock = panickingClock{fakeClock: fc, at: retry} // arming the retry timer panics
	s.RetainedRetryFirst = retry
	r, _, err := s.getOrCreateRoom(context.Background(), "doc1")
	require.NoError(t, err)
	other, _, err := s.getOrCreateRoom(context.Background(), "doc2")
	require.NoError(t, err)
	s.releaseInflight(r) // no caller stays inside, so the room can be closed
	s.releaseInflight(other)

	applyEdit(r, "x", 0)
	fc.nextTimerOfDur(t, window) // the edit is in the batch
	ack := make(chan bool, 1)
	r.flushReq <- ack // the store fails, and arming its retry panics
	select {
	case ok := <-ack:
		assert.True(t, ok, "a dropped batch reports success, as a permanent failure's does")
	case <-time.After(2 * time.Second):
		t.Fatal("the flush waiting on the panicked worker was never answered")
	}

	assert.Eventually(t, func() bool { return !resident(s, "doc1", r) }, 2*time.Second, 5*time.Millisecond,
		"the room whose worker panicked should be closed")
	assert.True(t, r.permanent.Load())
	assert.Equal(t, wsCodeResetConnection, r.permanentClose.Code, "its peers reconnect and resend")
	<-r.persistDone

	applyEdit(r, "y", 0) // a late commit to the ended instance is not stored
	applyEdit(other, "z", 0)
	fc.nextTimerOfDur(t, window).fire()
	assert.Eventually(t, func() bool { return a.count() == 1 }, time.Second, 5*time.Millisecond,
		"another room's edit should still be stored")
	assert.True(t, resident(s, "doc2", other))
	require.NoError(t, s.Shutdown(context.Background()))
	assert.Equal(t, 1, a.count(), "nothing of the ended room reached the store")
}

// On the strict path (no coalescing), a panic while the worker serves an
// on-demand flush answers that flush and ends the room.
func TestPersistStrict_WorkerPanicAnswersTheFlush(t *testing.T) {
	const retry = 7 * time.Millisecond
	a := &failRoomAdapter{room: "doc1"}
	fc := newFakeClock()
	s := newCoalesceServer(a, fc, -1, 0)
	s.clock = panickingClock{fakeClock: fc, at: 2 * retry} // the retry's first backoff panics
	s.RetainedRetryFirst, s.RetainedRetryMax = retry, time.Second
	r, _, err := s.getOrCreateRoom(context.Background(), "doc1")
	require.NoError(t, err)
	s.releaseInflight(r)

	applyEdit(r, "x", 0)
	fc.nextTimerOfDur(t, retry) // the store failed and its retry is armed
	ack := make(chan bool, 1)
	r.flushReq <- ack // the store fails again, and arming the doubled wait panics
	select {
	case ok := <-ack:
		assert.True(t, ok)
	case <-time.After(2 * time.Second):
		t.Fatal("the flush waiting on the panicked worker was never answered")
	}
	assert.Eventually(t, func() bool { return !resident(s, "doc1", r) }, 2*time.Second, 5*time.Millisecond)
	assert.True(t, r.permanent.Load())
}

// A panic while a failed room is being closed, on that close's own goroutine,
// is logged; the instance stays failed and the process goes on.
func TestUnit_DropRoomPermanent_PanicIsContained(t *testing.T) {
	logs := captureLog(t)
	s := NewServer()
	r, _, err := s.getOrCreateRoom(context.Background(), "r")
	require.NoError(t, err)
	s.releaseInflight(r)
	r.mu.Lock()
	r.peers[nil] = struct{}{} // closing it panics
	r.mu.Unlock()

	s.failPermanently(r, "r", fmt.Errorf("gone: %w", ErrStorePermanent))
	assert.Eventually(t, func() bool { return logs.count("ClosePermanent panic for room") == 1 }, 2*time.Second, 5*time.Millisecond)
	assert.True(t, r.permanent.Load(), "the instance stays failed")
}

// panicOnWriter panics on a write that contains match.
type panicOnWriter struct{ match string }

func (w panicOnWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.match) {
		panic("log writer exploded")
	}
	return len(p), nil
}

// OnRetainedBatch still hears that the batch is gone when logging the worker's
// panic panics too.
func TestPersistStrict_WorkerPanicEndsRetentionWhenTheLogPanics(t *testing.T) {
	prev := log.Writer()
	log.SetOutput(panicOnWriter{match: "PersistenceWorker panic"})
	t.Cleanup(func() { log.SetOutput(prev) })

	const retry = 7 * time.Millisecond
	fc := newFakeClock()
	s := newCoalesceServer(&failRoomAdapter{room: "doc1"}, fc, -1, 0)
	s.clock = panickingClock{fakeClock: fc, at: 2 * retry}
	s.RetainedRetryFirst, s.RetainedRetryMax = retry, time.Second
	retained := make(chan bool, 4)
	s.OnRetainedBatch = func(_ string, _ *crdt.Doc, on bool) { retained <- on }
	r, _, err := s.getOrCreateRoom(context.Background(), "doc1")
	require.NoError(t, err)
	s.releaseInflight(r)

	applyEdit(r, "x", 0)
	fc.nextTimerOfDur(t, retry)
	r.flushReq <- make(chan bool, 1) // the store fails again, and arming the doubled wait panics
	<-r.persistDone
	require.Len(t, retained, 2)
	assert.True(t, <-retained)
	assert.False(t, <-retained, "the dropped batch is no longer retained")
}
