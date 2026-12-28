package websocket

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// requireUnlocked fails unless both the server's room lock and rm's lock are
// free.
func requireUnlocked(t *testing.T, s *Server, rm *room) {
	t.Helper()
	require.True(t, s.rmu.TryLock(), "the server's room lock is still held after a panic under it")
	s.rmu.Unlock()
	require.True(t, rm.mu.TryLock(), "the room's lock is still held after a panic under it")
	rm.mu.Unlock()
}

// A panic while CloseRoom admits the close (here a nil peer, which
// peerHandles dereferences) releases both locks, so every other room of the
// server is still served.
func TestUnit_CloseRoom_AdmissionPanicReleasesLocks(t *testing.T) {
	s := NewServer()
	rm, _, err := s.getOrCreateRoom(context.Background(), "r")
	require.NoError(t, err)
	s.releaseInflight(rm)
	rm.mu.Lock()
	rm.peers[nil] = struct{}{}
	rm.mu.Unlock()

	require.Panics(t, func() { _ = s.CloseRoom("r", true) })
	requireUnlocked(t, s, rm)
}

// A panic in a pass of the close, after its flush, releases both locks too.
func TestUnit_CloseRoom_PassPanicReleasesLocks(t *testing.T) {
	s := NewServer()
	rm, _, err := s.getOrCreateRoom(context.Background(), "r")
	require.NoError(t, err)
	s.releaseInflight(rm)
	rm.mu.Lock()
	rm.peers[nil] = struct{}{}
	rm.applying = 1 // the pass collects the peers to wait for
	epoch := rm.epoch
	rm.mu.Unlock()

	require.Panics(t, func() { s.closePass(context.Background(), rm, "r", nil, true, epoch, true, false) })
	requireUnlocked(t, s, rm)
}
