package websocket

import (
	"sync"

	"github.com/reearth/ygo/crdt"
)

// stateAnswers builds a room's answers to SyncStep1. Encoding holds the
// document lock, so when many peers join at once those that ask for the same
// state share one answer, and one answer is encoded at a time so that writers
// get the lock in between.
type stateAnswers struct {
	encoding sync.Mutex // held while an answer is encoded

	mu sync.Mutex
	// next holds, per state vector, the answer whose encode has not started.
	next map[string]*stateAnswer
}

// stateAnswer is one answer. Its other fields are read once done is closed.
type stateAnswer struct {
	done  chan struct{}
	frame []byte // shared by the peers it goes to, so never modified
	built bool   // false when the encode panicked
}

// frame returns the answer to state vector sv, which encode builds unless a
// peer that asked for the same state is about to.
func (s *stateAnswers) frame(sv []byte, encode func() []byte) []byte {
	for {
		a, lead := s.join(sv)
		if lead {
			s.build(sv, a, encode)
		}
		<-a.done
		if a.built {
			return a.frame
		}
	}
}

// join returns the next answer to sv, and whether the caller must build it.
func (s *stateAnswers) join(sv []byte) (a *stateAnswer, lead bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.next[string(sv)]; ok {
		return a, false
	}
	if s.next == nil {
		s.next = make(map[string]*stateAnswer)
	}
	a = &stateAnswer{done: make(chan struct{})}
	s.next[string(sv)] = a
	return a, true
}

// build encodes a, closed to new peers first: one that asks later may have sent
// an edit the encode misses.
func (s *stateAnswers) build(sv []byte, a *stateAnswer, encode func() []byte) {
	s.encoding.Lock()
	defer s.encoding.Unlock()
	defer close(a.done)
	s.mu.Lock()
	delete(s.next, string(sv))
	s.mu.Unlock()
	a.frame = encode()
	a.built = true
}

// answerSyncStep1 sends the peer what the room's document holds beyond the
// encoded state vector of its SyncStep1.
func (p *peer) answerSyncStep1(svBytes []byte) {
	// Decoded before the answer queues, so a large vector delays only its sender.
	sv, err := crdt.DecodeStateVectorV1(svBytes)
	if err != nil {
		p.server.log().Debug("discarded unappliable sync message",
			"room", p.roomName, "err", err)
		return
	}
	p.write(p.room.answers.frame(svBytes, func() []byte {
		return syncFrame(encodeSyncStep2Msg(crdt.EncodeStateAsUpdateV1(p.room.doc, sv)))
	}))
}
