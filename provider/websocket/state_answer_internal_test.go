package websocket

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
	ygsync "github.com/reearth/ygo/sync"
)

func TestUnit_StateAnswers_SameRequestSharesOneAnswer(t *testing.T) {
	var s stateAnswers
	sv := []byte{0, 1, 0}
	first, lead := s.join(sv)
	require.True(t, lead)
	for range 50 {
		a, lead := s.join([]byte{0, 1, 0})
		require.False(t, lead)
		require.Same(t, first, a)
	}
	other, lead := s.join([]byte{0, 3, 1, 7, 2})
	require.True(t, lead, "a peer that holds something else needs its own answer")
	require.NotSame(t, first, other)

	encodes := 0
	s.build(sv, first, func() []byte { encodes++; return []byte("state") })
	<-first.done
	require.Equal(t, 1, encodes)
	require.Equal(t, "state", string(first.frame))
}

// An answer that began to encode may miss the asker's latest edit.
func TestUnit_StateAnswers_ARequestDuringTheEncodeGetsANewAnswer(t *testing.T) {
	var s stateAnswers
	sv := []byte{0, 1, 0}
	first, _ := s.join(sv)
	s.build(sv, first, func() []byte {
		late, lead := s.join(sv)
		require.True(t, lead)
		require.NotSame(t, first, late)
		return nil
	})
	require.Len(t, s.next, 1, "building an answer must not remove the one after it")
}

func TestUnit_StateAnswers_OneEncodeAtATime(t *testing.T) {
	var s stateAnswers
	var running, total atomic.Int32
	var overlapped atomic.Bool
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.frame([]byte{byte(i)}, func() []byte {
				if running.Add(1) > 1 {
					overlapped.Store(true)
				}
				total.Add(1)
				runtime.Gosched()
				running.Add(-1)
				return nil
			})
		}()
	}
	wg.Wait()
	require.EqualValues(t, 32, total.Load())
	require.False(t, overlapped.Load(), "two answers were encoded at once")
	require.Empty(t, s.next)
}

// A SyncStep1 goes through the room's answers, and one that does not decode is
// dropped without waiting for them.
func TestUnit_StateAnswers_HandleMessage(t *testing.T) {
	p := &peer{server: NewServer(), room: &room{doc: crdt.New()}, writeCh: make(chan []byte, 2)}
	s := &p.room.answers
	s.encoding.Lock()
	p.handleMessage([]byte{0, 0, 1, 5}) // one client promised, none there
	require.Empty(t, s.next)

	done := make(chan struct{})
	go func() {
		defer close(done)
		p.handleMessage(syncFrame(ygsync.EncodeSyncStep1(crdt.New())))
	}()
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.next) == 1
	}, 10*time.Second, time.Millisecond)
	require.Empty(t, p.writeCh)
	s.encoding.Unlock()
	<-done
	want, err := ygsync.EncodeSyncStep2(p.room.doc, ygsync.EncodeSyncStep1(crdt.New()))
	require.NoError(t, err)
	require.Len(t, p.writeCh, 1)
	require.Equal(t, syncFrame(want), <-p.writeCh)
}

// The peers that shared an answer whose encode panicked build their own.
func TestUnit_StateAnswers_PanicDoesNotStrandTheOthers(t *testing.T) {
	var s stateAnswers
	sv := []byte{0}
	a, _ := s.join(sv)
	got := make(chan []byte, 1)
	go func() { got <- s.frame(sv, func() []byte { return []byte("own") }) }()
	// done is unbuffered, so this returns once the goroutine has joined a and
	// waits on it; it then finds a not built, as after a panic.
	a.done <- struct{}{}
	require.Panics(t, func() { s.build(sv, a, func() []byte { panic("encode") }) })
	select {
	case <-a.done:
	default:
		t.Fatal("a panic left the peers that shared the answer waiting")
	}
	require.Equal(t, "own", string(<-got))
}
