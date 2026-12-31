package crdt

import (
	"bytes"
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// outOfStateRoom is a document of client 99 holding client 7's "ab", and,
// unless control, client 7's "cd" parked behind a gap and client 9's deletion
// of a character the room lacks parked too. fill fills the gap.
func outOfStateRoom(t *testing.T, on, control bool) (room *Doc, fill []byte) {
	t.Helper()
	writer := New(WithClientID(7))
	txt := writer.GetText("t")
	writer.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "ab", nil) })
	ab := EncodeStateAsUpdateV1(writer, nil)
	sv := writer.StateVector()
	writer.Transact(func(txn *Transaction) { txt.Insert(txn, 2, "xy", nil) })
	fill = EncodeStateAsUpdateV1(writer, sv)
	sv = writer.StateVector()
	writer.Transact(func(txn *Transaction) { txt.Insert(txn, 4, "cd", nil) })
	cd := EncodeStateAsUpdateV1(writer, sv)

	deleter := New(WithClientID(9))
	require.NoError(t, ApplyUpdateV1(deleter, EncodeStateAsUpdateV1(writer, nil), nil))
	before := deleter.StateVector()
	dtxt := deleter.GetText("t")
	deleter.Transact(func(txn *Transaction) { dtxt.Delete(txn, 2, 1) }) // the "x"
	deletion := EncodeStateAsUpdateV1(deleter, before)

	room = New(WithClientID(99))
	room.SetParkedOutOfState(on)
	require.NoError(t, ApplyUpdateV1(room, ab, nil))
	if !control {
		require.NoError(t, ApplyUpdateV1(room, cd, nil))
		require.NoError(t, ApplyUpdateV1(room, deletion, nil))
		require.Equal(t, PendingStats{Items: 1, DeleteRanges: 1, MissingFor: []ClientID{7}}, room.PendingStats())
	}
	return room, fill
}

// On, every encode of the state is that of a room that never received what it
// parks; off, each carries the parked struct and deletion.
func TestUnit_ParkedOutOfState_NoEncodeOfTheStateCarriesWhatIsParked(t *testing.T) {
	control, _ := outOfStateRoom(t, false, true)
	encodes := func(d *Doc) map[string][]byte {
		return map[string][]byte{"V1": EncodeStateAsUpdateV1(d, nil), "V2": EncodeStateAsUpdateV2(d, nil)}
	}
	want := encodes(control)
	for name, on := range map[string]bool{"on": true, "off": false} {
		t.Run(name, func(t *testing.T) {
			room, _ := outOfStateRoom(t, on, false)
			assert.Equal(t, on, room.ParkedOutOfState())
			for form, got := range encodes(room) {
				assert.Equal(t, on, bytes.Equal(got, want[form]), "%s: equal to the state of a room that parked nothing", form)
			}
			assert.Equal(t, 1, room.PendingStats().Items, "the queue still holds what parked")
		})
	}
}

// What is parked is still held: the fill drains it and its commit carries it.
func TestUnit_ParkedOutOfState_TheFillStillLandsWhatIsParked(t *testing.T) {
	room, fill := outOfStateRoom(t, true, false)
	var landed []byte
	room.OnUpdate(func(u []byte, _ any) { landed = u })
	require.NoError(t, ApplyUpdateV1(room, fill, nil))
	assert.Equal(t, "abycd", room.GetText("t").ToString(), "the parked text and deletion land")
	assert.Equal(t, PendingStats{}, room.PendingStats())

	reader, _ := outOfStateRoom(t, false, true)
	require.NoError(t, ApplyUpdateV1(reader, landed, nil))
	assert.Equal(t, "abycd", reader.GetText("t").ToString(), "the fill's commit carries what its drain landed")
}

// A peer capped below what a document has parked applies its state only when
// the parked ranges are out of it.
func TestUnit_ParkedOutOfState_APeerCappedBelowTheParkedRangesTakesTheState(t *testing.T) {
	const limit = 10
	for name, on := range map[string]bool{"on": true, "off": false} {
		t.Run(name, func(t *testing.T) {
			room := New(WithClientID(1), WithMaxPendingItems(math.MaxInt))
			room.SetParkedOutOfState(on)
			txt := room.GetText("t")
			room.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "hello", nil) })
			ds := newDeleteSet()
			for i := range limit + 5 {
				ds.add(ID{Client: 98, Clock: uint64(2 * i)}, 1)
			}
			require.NoError(t, ApplyUpdateV1(room, encodeStructStoreV1(nil, ds, nil), nil))
			require.Equal(t, limit+5, room.PendingStats().DeleteRanges)

			for form, state := range map[string][]byte{"V1": EncodeStateAsUpdateV1(room, nil), "V2": EncodeStateAsUpdateV2(room, nil)} {
				peer := New(WithMaxPendingItems(limit))
				apply := ApplyUpdateV1
				if form == "V2" {
					apply = ApplyUpdateV2
				}
				err := apply(peer, state, nil)
				if on {
					require.NoError(t, err, form)
					assert.Equal(t, "hello", peer.GetText("t").ToString(), form)
					assert.Zero(t, peer.PendingStats().DeleteRanges, form)
				} else if !errors.Is(err, ErrInvalidUpdate) {
					t.Fatalf("%s: err %v, want ErrInvalidUpdate", form, err)
				}
			}
		})
	}
}

// A copy rebuilt from EncodeStateAsUpdateWithSeq's base and the commits after
// it holds what drained, whether or not the base carried it parked.
func TestUnit_ParkedOutOfState_ABaseWithSeqReplaysWhatDrains(t *testing.T) {
	control, _ := outOfStateRoom(t, false, true)
	want, _ := control.EncodeStateAsUpdateWithSeq()
	for name, on := range map[string]bool{"on": true, "off": false} {
		t.Run(name, func(t *testing.T) {
			room, fill := outOfStateRoom(t, on, false)
			base, seq := room.EncodeStateAsUpdateWithSeq()
			assert.Equal(t, on, bytes.Equal(base, want), "equal to the base of a room that parked nothing")

			reader := New()
			require.NoError(t, ApplyUpdateV1(reader, base, nil))
			room.OnCommit(func(c CommittedUpdate) {
				require.Greater(t, c.Seq, seq)
				require.NoError(t, ApplyUpdateV1(reader, c.Update, nil))
			})
			require.NoError(t, ApplyUpdateV1(room, fill, nil))
			assert.Equal(t, "abycd", reader.GetText("t").ToString())
			assert.Equal(t, EncodeStateAsUpdateV1(room, nil), EncodeStateAsUpdateV1(reader, nil))
		})
	}
}
