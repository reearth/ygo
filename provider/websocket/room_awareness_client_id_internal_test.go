package websocket

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/encoding"
)

// Every room gets an independent, cryptographically random, non-zero awareness
// client ID within the 53-bit VarUint range so no peer can guess it by
// asserting client ID 0.
func TestRoomAwarenessClientID_RandomNonZeroAndDistinct(t *testing.T) {
	s := NewServer()
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	const maxSafeClientID = (1 << 53) - 1
	seen := make(map[uint64]struct{}, 16)
	for i := range 16 {
		rm, _, err := s.getOrCreateRoom(context.Background(), fmt.Sprintf("room-%d", i))
		require.NoError(t, err)
		id := rm.awareness.ClientID()
		s.releaseInflight(rm)

		require.NotZero(t, id, "room awareness client ID must be non-zero")
		require.LessOrEqual(t, id, uint64(maxSafeClientID), "room awareness client ID must fit in 53-bit VarUint")

		enc := encoding.NewEncoder()
		enc.WriteVarUint(id)
		got, err := encoding.NewDecoder(enc.Bytes()).ReadVarUint()
		require.NoError(t, err)
		require.Equal(t, id, got)

		_, dup := seen[id]
		require.False(t, dup, "duplicate room awareness client ID: %d", id)
		seen[id] = struct{}{}
	}
}

// Regression test for #329: asserting presence for client ID 0 must behave like
// any other remote client ID — it can be retired by a null update, expired by
// RemoveExpired, and cleanly removed from both the room and observing peers on
// disconnect without diverging.
func TestRoomAwarenessClientID_ZeroDoesNotDivergeOnDisconnectOrExpiry(t *testing.T) {
	t.Run("gate disabled disconnect and peer agreement", func(t *testing.T) {
		s, ts := newConnCapServer(t, -1)
		sender := dialRoomInternal(t, ts, "room")
		observer := dialRoomInternal(t, ts, "room")

		sendAwFrame(t, sender, awFrame(liveEntry(0, 1)))
		waitForLiveID(t, s, 0)
		require.Equal(t, [][2]uint64{{0, 1}}, nextAwarenessEntries(t, observer))

		require.NoError(t, sender.Close())

		// The observer receives the synthesized removal, and the room itself
		// must also drop client ID 0 instead of keeping it live forever.
		require.Equal(t, [][2]uint64{{0, 1}}, nextAwarenessEntries(t, observer))
		require.Eventually(t, func() bool {
			return !roomAwarenessIDs(t, s, "room")[0]
		}, 2*time.Second, 5*time.Millisecond, "room kept client ID 0 live after disconnect")
	})

	t.Run("gate disabled null update and RemoveExpired", func(t *testing.T) {
		s, ts := newConnCapServer(t, -1)
		conn := dialRoomInternal(t, ts, "room")

		// Explicit null update retires client ID 0.
		sendAwFrame(t, conn, awFrame(liveEntry(0, 1)))
		waitForLiveID(t, s, 0)
		sendAwFrame(t, conn, awFrame(nullEntry(0, 2)))
		require.Eventually(t, func() bool {
			return !roomAwarenessIDs(t, s, "room")[0]
		}, 2*time.Second, 5*time.Millisecond, "null update did not retire client ID 0")

		// Re-assert client ID 0 and confirm RemoveExpired retires it too.
		sendAwFrame(t, conn, awFrame(liveEntry(0, 3)))
		waitForLiveID(t, s, 0)

		rm, _, err := s.getOrCreateRoom(context.Background(), "room")
		require.NoError(t, err)
		defer s.releaseInflight(rm)
		rm.awareness.RemoveExpired(0)
		require.False(t, roomAwarenessIDs(t, s, "room")[0], "RemoveExpired skipped client ID 0")
	})

	t.Run("default gate admits and removes client ID 0", func(t *testing.T) {
		s, ts := newConnCapServer(t, 0)
		conn := dialRoomInternal(t, ts, "room")

		sendAwFrame(t, conn, awFrame(liveEntry(0, 1)))
		waitForLiveID(t, s, 0)

		require.NoError(t, conn.Close())
		require.Eventually(t, func() bool {
			return !roomAwarenessIDs(t, s, "room")[0]
		}, 2*time.Second, 5*time.Millisecond, "room kept client ID 0 live after disconnect under default gate")
	})
}
