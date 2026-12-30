package crdt

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// heldOver is how many bytes the heap gives back when replace swaps a
// container of doc for one made at its size.
func heldOver(doc *Doc, replace func()) int64 {
	before := heapInUse()
	replace()
	after := heapInUse()
	runtime.KeepAlive(doc)
	return int64(before) - int64(after)
}

// evenRanges is n one-clock ranges, none touching the next.
func evenRanges(n int) []DeleteRange {
	ranges := make([]DeleteRange, n)
	for k := range ranges {
		ranges[k] = DeleteRange{Clock: uint64(2 * k), Len: 1}
	}
	return ranges
}

// Ranges a later frame bridges into one leave the count of the pending cap, so
// their array must go too, or a peer parks past the cap one client at a time.
func TestUnit_PendingDeletes_BridgedRangesKeepNoSlotsForTheirPeak(t *testing.T) {
	const limit, clients = 4096, 32
	doc := New(WithClientID(1), WithMaxPendingItems(limit))
	for c := range clients {
		client := ClientID(100 + c)
		parked := map[ClientID][]DeleteRange{client: evenRanges(limit - clients)}
		require.NoError(t, ApplyUpdateV1(doc, parkedDeleteSetUpdate(parked), nil))
		bridge := map[ClientID][]DeleteRange{client: {{Clock: 0, Len: 2 * limit}}}
		require.NoError(t, ApplyUpdateV1(doc, parkedDeleteSetUpdate(bridge), nil))
	}
	require.Equal(t, clients, doc.PendingStats().DeleteRanges)
	room := 0
	for client, ranges := range doc.store.pendingDs.clients {
		require.Equal(t, []DeleteRange{{Clock: 0, Len: 2 * limit}}, ranges, "client %d", client)
		room += cap(ranges)
	}
	require.LessOrEqual(t, room, 4*clients, "the pending deletes keep the slots of their peak")
}

// A list that stays above a quarter of its array is not copied per apply.
func TestUnit_Shrunk_CopiesOnlyUnderAQuarter(t *testing.T) {
	s := make([]int, 25, 100)
	require.Equal(t, 100, cap(shrunk(s)))
	s[23] = 7
	require.Equal(t, s[:24], shrunk(s[:24]))
	require.Less(t, cap(shrunk(s[:24])), 100)
	require.Nil(t, shrunk(s[:0]))
}

// parkedClients is how many clients the tests below park a delete range of.
const parkedClients = 1024

// drainParkedClients parks one two-clock range of each of parkedClients
// clients, then gives all but the first stuck of them structs of n clocks.
func drainParkedClients(t *testing.T, stuck, n int) *Doc {
	t.Helper()
	doc := New(WithClientID(1))
	sets := make(map[ClientID][]DeleteRange, parkedClients)
	structs := make(map[ClientID][]*Item, parkedClients)
	for c := range parkedClients {
		client := ClientID(100 + c)
		sets[client] = []DeleteRange{{Clock: 0, Len: 2}}
		if c >= stuck {
			structs[client] = []*Item{gcStruct(client, 0, n)}
		}
	}
	require.NoError(t, ApplyUpdateV1(doc, parkedDeleteSetUpdate(sets), nil))
	require.Equal(t, parkedClients, doc.PendingStats().DeleteRanges)
	require.NoError(t, ApplyUpdateV1(doc, structsV1(structs), nil))
	return doc
}

func TestUnit_PendingDeletes_TheMapOfClientsKeepsNoSlotsForItsPeak(t *testing.T) {
	for _, stuck := range []int{0, 1} {
		doc := drainParkedClients(t, stuck, 2)
		require.Equal(t, stuck, doc.PendingStats().DeleteRanges)
		require.Equal(t, stuck, doc.store.pendingDsClientsPeak, "a stale peak copies the map on every retry")
		kept := heldOver(doc, func() {
			fresh := make(map[ClientID][]DeleteRange, stuck)
			for client, ranges := range doc.store.pendingDs.clients {
				fresh[client] = ranges
			}
			doc.store.pendingDs.clients = fresh
		})
		require.LessOrEqual(t, kept, int64(4<<10), "%d clients left", stuck)
	}
}

func TestUnit_PendingDeletes_TheClientsGivenAStructKeepNoSlotsOnceTaken(t *testing.T) {
	doc := drainParkedClients(t, 0, 2)
	require.Nil(t, doc.store.pendingDsMoved, "a cleared map keeps its slots")
}

// Ranges that apply in part are parked again, and still apply once the rest of
// their structs arrive.
func TestUnit_PendingDeletes_PartlyAppliedRangesSurviveTheShrink(t *testing.T) {
	doc := drainParkedClients(t, 0, 1)
	require.Equal(t, parkedClients, doc.PendingStats().DeleteRanges)
	require.Equal(t, parkedClients, doc.store.pendingDsClientsPeak)
	structs := make(map[ClientID][]*Item, parkedClients)
	for c := range parkedClients {
		client := ClientID(100 + c)
		structs[client] = []*Item{gcStruct(client, 1, 1)}
	}
	require.NoError(t, ApplyUpdateV1(doc, structsV1(structs), nil))
	require.Zero(t, doc.PendingStats().DeleteRanges)
	require.Empty(t, doc.store.pendingDs.clients)
}
