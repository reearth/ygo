package crdt

import (
	"sort"

	"github.com/reearth/ygo/encoding"
)

// This file implements struct-level merge / diff / state-vector extraction for
// V1 updates (and, in merge_v2.go, the V2 columnar format). The previous
// MergeUpdatesV1 / DiffUpdateV1 applied updates to a temporary Doc and
// re-encoded its INTEGRATED state, which silently dropped any struct whose
// dependency was missing (it parked in store.pending and was never emitted) —
// corrupting the common partial-diff case (#125). These functions instead
// operate at the struct level, like Yjs mergeUpdates / diffUpdate: decode every
// struct WITHOUT integrating, merge per client (dedup/slice overlaps, preserve
// clock gaps as skip structs), and re-encode — so non-integrable structs are
// preserved verbatim for a downstream consumer that already has their deps.

// decodeStructsV1 decodes every struct in a V1 update into per-client,
// clock-ordered slices (without integrating) plus the update's delete set.
// scratch is a throwaway Doc used only to resolve parent type names during
// per-struct decode; it is never mutated structurally.
func decodeStructsV1(scratch *Doc, update []byte) (map[ClientID][]*Item, DeleteSet, error) {
	dec := encoding.NewDecoder(update)
	limit := itemLimit(len(update))
	numClients, err := dec.ReadVarUint()
	if err != nil {
		return nil, DeleteSet{}, wrapUpdateErr(err)
	}
	if numClients > limit {
		return nil, DeleteSet{}, ErrInvalidUpdate
	}
	// Don't pre-size by numClients: it's attacker-controlled (a tiny update can
	// claim up to minItemLimit clients), so a size hint would amplify allocation.
	// The map grows as real groups are read.
	out := make(map[ClientID][]*Item)
	total := uint64(0)
	for i := uint64(0); i < numClients; i++ {
		numStructs, err := dec.ReadVarUint()
		if err != nil {
			return nil, DeleteSet{}, wrapUpdateErr(err)
		}
		total += numStructs
		if total > limit {
			return nil, DeleteSet{}, ErrInvalidUpdate
		}
		start, err := readID(dec)
		if err != nil {
			return nil, DeleteSet{}, wrapUpdateErr(err)
		}
		client, clock := start.Client, start.Clock
		// A later group for the client replaces earlier ones, as in apply (yjs parity).
		var structs []*Item
		for j := uint64(0); j < numStructs; j++ {
			item, err := decodeItem(dec, scratch, client, clock)
			if err != nil {
				return nil, DeleteSet{}, wrapUpdateErr(err)
			}
			if clock, err = structEnd(clock, structLen(item.Content)); err != nil {
				return nil, DeleteSet{}, err
			}
			// Skip structs are clock-range placeholders, not content. Drop them
			// from the struct list — advancing clock above leaves a gap that the
			// encoder re-emits as a skip (Yjs filterSkips). Carrying them would
			// later hand a contentSkip to encodeItem, which can't encode it.
			if _, isSkip := item.Content.(*contentSkip); isSkip {
				continue
			}
			structs = append(structs, item)
		}
		out[client] = structs
	}
	ds, err := decodeDeleteSet(dec)
	if err != nil {
		return nil, DeleteSet{}, wrapUpdateErr(err)
	}
	return out, ds, nil
}

// sliceItemFront drops item's first offset clocks, as Yjs sliceStruct does.
func sliceItemFront(item *Item, offset int) {
	// A GC placeholder must stay origin-less so it re-encodes as a GC struct.
	// Every other struct takes the clock before the cut as its origin, as Yjs
	// sliceStruct does, also one whose parent is unresolved and that names
	// only a right origin. Skip structs never reach here — they're filtered
	// out during decode.
	hadAnchor := !item.isGCOrphan()
	suffix := item.Content.Splice(offset)
	item.ID.Clock += uint64(offset)
	if hadAnchor {
		item.Origin = &ID{Client: item.ID.Client, Clock: item.ID.Clock - 1}
	}
	item.Content = suffix
}

// dedupClientStructs sorts a client's structs by clock and removes/slices
// overlaps so the result is non-overlapping and clock-ascending. Clock GAPS are
// preserved (the encoder emits skip structs for them). buildMergeStore hands
// it a client's structs only when no update carries one below the end of an
// earlier update's; mergeOverlapping takes the others.
func dedupClientStructs(items []*Item) []*Item {
	// Sort by clock, longest-first on ties, so the longer of two structs on
	// one clock is kept. mergeOverlapping sorts in this order too.
	sort.Slice(items, func(i, j int) bool {
		if items[i].ID.Clock != items[j].ID.Clock {
			return items[i].ID.Clock < items[j].ID.Clock
		}
		return items[i].Content.Len() > items[j].Content.Len()
	})
	out := items[:0]
	var covEnd uint64
	hasCov := false
	for _, it := range items {
		end := it.ID.Clock + uint64(it.Content.Len())
		if hasCov && end <= covEnd {
			continue // fully covered by an earlier struct
		}
		if hasCov && it.ID.Clock < covEnd {
			sliceItemFront(it, int(covEnd-it.ID.Clock))
		}
		out = append(out, it)
		covEnd = end
		hasCov = true
	}
	return out
}

// carriedStruct is a struct an update carried, with its place among its
// client's structs in the order the updates carried them, and its clocks as
// carried.
type carriedStruct struct {
	item       *Item
	seq        int
	clock, end uint64
	done       bool // kept, or covered by kept structs
}

// mergeOverlapping is dedupClientStructs for a client whose updates carry
// structs over clocks an earlier update's structs carry, with items in the
// order the updates carried them. Where two different insertions (see
// sameInsertionAt) claim one clock, it keeps the earlier update's struct;
// elsewhere it keeps the struct dedupClientStructs keeps. It cuts the struct
// it keeps at that clock, and chooses again at the struct's end.
//
// For example, keystrokes a, b, c and d at clocks 0-3, one struct each, then
// a struct P at clocks 1-5 whose right origin no update carries:
// dedupClientStructs keeps a and P, Yjs's mergeUpdatesV2 keeps a, b and P cut
// at 2, and this keeps a, b, c, d and P cut at 4. A reader then holds "abcd",
// as a document that applies the updates in order does. Keeping more than Yjs
// here is deliberate.
//
// Two groups of one client in one update never reach here: decode keeps the
// last of them, as Yjs's apply does.
func mergeOverlapping(items []*Item) []*Item {
	carried := make([]carriedStruct, len(items))
	for i, it := range items {
		carried[i] = carriedStruct{item: it, seq: i, clock: it.ID.Clock, end: it.ID.Clock + uint64(it.Content.Len())}
	}
	// Sort as dedupClientStructs does, so both keep the same struct where no
	// two insertions claim a clock.
	sort.Slice(carried, func(i, j int) bool {
		if carried[i].clock != carried[j].clock {
			return carried[i].clock < carried[j].clock
		}
		return carried[i].end > carried[j].end
	})
	var covEnd uint64
	held := func(i int) bool { return carried[i].done || carried[i].end <= covEnd }
	// earliest orders by update the structs that start at or before covEnd. A
	// held one leaves it when it reaches the top.
	earliest := candidateHeap{less: func(a, b int) bool { return carried[a].seq < carried[b].seq }}
	out := items[:0]
	first := 0 // the first struct in dedupClientStructs' order not held
	for next := 0; next < len(carried); {
		// At the start, or after a gap, a first struct of length zero is kept,
		// as dedupClientStructs keeps it.
		covEnd = carried[next].clock
		if carried[next].end == covEnd {
			carried[next].done = true
			out = append(out, carried[next].item)
		}
		for {
			for ; next < len(carried) && carried[next].clock <= covEnd; next++ {
				earliest.push(next)
			}
			for first < next && held(first) {
				first++
			}
			if first == next {
				break
			}
			// first is in the heap and not held, so this never empties it.
			for held(earliest.idx[0]) {
				earliest.pop()
			}
			keep := first
			if e := earliest.idx[0]; e != first && !sameInsertionAt(carried[first].item, carried[e].item, covEnd) {
				keep = e
			}
			carried[keep].done = true
			it := carried[keep].item
			if it.ID.Clock < covEnd {
				sliceItemFront(it, int(covEnd-it.ID.Clock))
			}
			out = append(out, it)
			covEnd = carried[keep].end
		}
	}
	return out
}

// sameInsertionAt reports whether two structs that both hold clock at name
// the same origin there, and the same right origin, parent and key, as two
// copies of one insertion do. A struct that starts before at names there the
// clock before at, as it will once cut at at; a GC struct names nothing.
func sameInsertionAt(a, b *Item, at uint64) bool {
	ao, aHas := originAt(a, at)
	bo, bHas := originAt(b, at)
	return aHas == bHas && ao == bo && a.Parent == b.Parent && a.isGCOrphan() == b.isGCOrphan() &&
		originIDEquals(a.OriginRight, b.OriginRight) && originIDEquals(a.parentID, b.parentID) &&
		(a.ParentSub == nil) == (b.ParentSub == nil) && (a.ParentSub == nil || *a.ParentSub == *b.ParentSub)
}

// originAt is the origin it names at clock at, as sliceItemFront would set it.
func originAt(it *Item, at uint64) (ID, bool) {
	switch {
	case it.ID.Clock < at && !it.isGCOrphan():
		return ID{Client: it.ID.Client, Clock: at - 1}, true
	case it.Origin != nil:
		return *it.Origin, true
	}
	return ID{}, false
}

// candidateHeap is a binary heap of indexes into a merge's carried structs,
// least first.
type candidateHeap struct {
	idx  []int
	less func(a, b int) bool
}

func (h *candidateHeap) push(i int) {
	h.idx = append(h.idx, i)
	for c := len(h.idx) - 1; c > 0; {
		p := (c - 1) / 2
		if !h.less(h.idx[c], h.idx[p]) {
			break
		}
		h.idx[c], h.idx[p] = h.idx[p], h.idx[c]
		c = p
	}
}

func (h *candidateHeap) pop() {
	last := len(h.idx) - 1
	h.idx[0] = h.idx[last]
	h.idx = h.idx[:last]
	for p := 0; ; {
		least := p
		if l := 2*p + 1; l < len(h.idx) && h.less(h.idx[l], h.idx[least]) {
			least = l
		}
		if r := 2*p + 2; r < len(h.idx) && h.less(h.idx[r], h.idx[least]) {
			least = r
		}
		if least == p {
			return
		}
		h.idx[p], h.idx[least] = h.idx[least], h.idx[p]
		p = least
	}
}

// encodeStructStoreV1 encodes per-client clock-ordered struct slices plus a
// delete set into a V1 update; a struct's part an earlier one covers is left out. Clock gaps within a
// client are filled with skip structs (info tag 10). sv filters out structs
// fully below the receiver's state.
func encodeStructStoreV1(perClient map[ClientID][]*Item, ds DeleteSet, sv StateVector) []byte {
	clients := make([]ClientID, 0, len(perClient))
	for c, items := range perClient {
		if len(items) > 0 {
			clients = append(clients, c)
		}
	}
	// Yjs writes clients in descending order.
	sort.Slice(clients, func(i, j int) bool { return clients[i] > clients[j] })

	return encoding.EncodeBytes(func(enc *encoding.Encoder) {
		// First pass per client: build the emit sequence (skips for gaps +
		// items above sv) so we can write the exact struct count up front.
		type entry struct {
			item   *Item // nil => skip struct
			offset int
			skip   uint64
		}
		type group struct {
			client     ClientID
			startClock uint64
			entries    []entry
		}
		var groups []group
		for _, c := range clients {
			svClock := sv.Clock(c)
			items := perClient[c]
			var ents []entry
			startClock := uint64(0)
			started := false
			expected := uint64(0)
			for _, it := range items {
				end := it.ID.Clock + uint64(it.Content.Len())
				if end <= svClock {
					continue // already known to the receiver
				}
				offset := 0
				clk := it.ID.Clock
				if clk < svClock {
					offset = int(svClock - clk)
					clk = svClock
				}
				if !started {
					startClock = clk
					expected = clk
					started = true
				}
				if clk < expected {
					// An earlier struct already covers this one's start.
					if end <= expected {
						continue
					}
					offset += int(expected - clk)
					clk = expected
				}
				if clk > expected {
					ents = append(ents, entry{skip: clk - expected})
				}
				ents = append(ents, entry{item: it, offset: offset})
				expected = end
			}
			if started {
				groups = append(groups, group{client: c, startClock: startClock, entries: ents})
			}
		}

		enc.WriteVarUint(uint64(len(groups)))
		for _, g := range groups {
			enc.WriteVarUint(uint64(len(g.entries)))
			enc.WriteVarUint(uint64(g.client))
			enc.WriteVarUint(g.startClock)
			for _, e := range g.entries {
				if e.item == nil {
					enc.WriteUint8(10) // skip struct
					enc.WriteVarUint(e.skip)
					continue
				}
				encodeItem(enc, e.item, e.offset)
			}
		}
		encodeDeleteSet(enc, ds)
	})
}

// buildMergeStore decodes every update into one merged set of per-client struct
// slices (deduped/sliced, gaps preserved) and the union of their delete sets.
func buildMergeStore(updates [][]byte, decode func(*Doc, []byte) (map[ClientID][]*Item, DeleteSet, error)) (map[ClientID][]*Item, DeleteSet, error) {
	scratch := New()
	perClient := make(map[ClientID][]*Item)
	// The clients an update carries structs of below the end of an earlier
	// update's. An update's structs of one client ascend without overlapping,
	// so every other client's structs ascend as carried. Comparing with the
	// last struct alone also flags an update that only fills a gap, which
	// mergeOverlapping merges as dedupClientStructs would. A hostile update
	// whose structs do not ascend can go unflagged, and dedupClientStructs
	// then merges its client as before.
	var overlapping map[ClientID]bool
	mergedDS := newDeleteSet()
	for _, u := range updates {
		structs, ds, err := decode(scratch, u)
		if err != nil {
			return nil, DeleteSet{}, err
		}
		for c, items := range structs {
			if have := perClient[c]; len(have) > 0 && len(items) > 0 {
				if last := have[len(have)-1]; items[0].ID.Clock < last.ID.Clock+uint64(last.Content.Len()) {
					if overlapping == nil {
						overlapping = make(map[ClientID]bool)
					}
					overlapping[c] = true
				}
			}
			perClient[c] = append(perClient[c], items...)
		}
		mergedDS.Merge(ds)
	}
	for c, items := range perClient {
		if overlapping[c] {
			perClient[c] = mergeOverlapping(items)
		} else {
			perClient[c] = dedupClientStructs(items)
		}
	}
	return perClient, mergedDS, nil
}

// MergeUpdatesV1 merges several V1 updates into one. Structs are merged at the
// struct level (preserving non-integrable structs and clock gaps) and delete
// sets are unioned — matching Yjs mergeUpdates. (Previously this applied to a
// temp Doc and re-encoded, silently dropping parked structs; #125.)
func MergeUpdatesV1(updates ...[]byte) ([]byte, error) {
	perClient, ds, err := buildMergeStore(updates, decodeStructsV1)
	if err != nil {
		return nil, err
	}
	return encodeStructStoreV1(perClient, ds, StateVector{}), nil
}

// DiffUpdateV1 returns the portion of update that a peer with state vector sv is
// missing: structs whose clock range extends past sv are kept (sliced at the sv
// boundary), and the full delete set is preserved (deletions are small and
// idempotent — matching Yjs diffUpdate). (Previously this dropped parked
// structs; #125.)
func DiffUpdateV1(update []byte, sv StateVector) ([]byte, error) {
	perClient, ds, err := buildMergeStore([][]byte{update}, decodeStructsV1)
	if err != nil {
		return nil, err
	}
	return encodeStructStoreV1(perClient, ds, sv), nil
}

// EncodeStateVectorFromUpdate extracts the state vector described by a V1 update
// without integrating it: each client's clock is where its structs from clock 0
// first stop, as in Yjs, so a client not carried from clock 0 has no entry (see
// ParseUpdateMeta for every client's range).
func EncodeStateVectorFromUpdate(update []byte) ([]byte, error) {
	return encodeStateVectorFromUpdate(update, false)
}

// encodeStateVectorFromUpdate follows Yjs encodeStateVectorFromUpdate: clients
// keep the update's order, and consecutive groups of a client are one run.
func encodeStateVectorFromUpdate(update []byte, v2 bool) ([]byte, error) {
	type entry struct {
		client ClientID
		clock  uint64
	}
	var entries []entry
	var cur entry
	started, stop := false, false
	err := walkStructRanges(update, v2, func(client ClientID, clock, end uint64, skip bool) {
		if !started || client != cur.client {
			if cur.clock != 0 {
				entries = append(entries, cur)
			}
			cur, stop = entry{client: client}, clock != 0
			if !started && !stop {
				cur.clock = end // Yjs counts a Skip that opens the update
			}
			started = true
		}
		stop = stop || skip
		if !stop {
			cur.clock = end
		}
	})
	if err != nil {
		return nil, err
	}
	if cur.clock != 0 {
		entries = append(entries, cur)
	}
	return encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(uint64(len(entries)))
		for _, e := range entries {
			enc.WriteVarUint(uint64(e.client))
			enc.WriteVarUint(e.clock)
		}
	}), nil
}

// ParseUpdateMeta returns, without applying a V1 update or reading its delete
// set, the clock each client's structs start at (from) and end before (to), as
// Yjs parseUpdateMeta does, though Skips may leave clocks between them out and
// several groups of one client, which no Yjs encoder writes, count as one range.
func ParseUpdateMeta(update []byte) (from, to StateVector, err error) {
	return parseUpdateMeta(update, false)
}

// ParseUpdateMetaV2 is ParseUpdateMeta for a V2 update.
func ParseUpdateMetaV2(update []byte) (from, to StateVector, err error) {
	return parseUpdateMeta(update, true)
}

func parseUpdateMeta(update []byte, v2 bool) (from, to StateVector, err error) {
	from, to = make(StateVector), make(StateVector)
	err = walkStructRanges(update, v2, func(client ClientID, clock, end uint64, _ bool) {
		if start, seen := from[client]; !seen || clock < start {
			from[client] = clock
		}
		to[client] = max(to[client], end)
	})
	if err != nil {
		return nil, nil, err
	}
	return from, to, nil
}

// walkStructRanges calls visit with the clocks of each struct in wire order,
// Skips included, under the decoders' bounds. It does not read the delete set.
func walkStructRanges(update []byte, v2 bool, visit func(client ClientID, clock, end uint64, skip bool)) error {
	s := newPendingScanner(update, v2)
	if s.err != nil {
		return wrapUpdateErr(scanReason(s.err))
	}
	limit := s.limit()
	groups := s.uint()
	if groups > limit {
		return ErrInvalidUpdate
	}
	var total uint64
	for i := uint64(0); i < groups && s.err == nil; i++ {
		structs := s.uint()
		if structs > limit-total {
			return ErrInvalidUpdate
		}
		total += structs
		client, clock := s.client(), s.uint()
		if s.err == nil && (client > maxClient || clock > maxSafeInteger) {
			return ErrInvalidUpdate
		}
		for j := uint64(0); j < structs; j++ {
			length, skip, deps, numDeps := s.item()
			if s.err != nil {
				break
			}
			for _, dep := range deps[:numDeps] {
				if dep.Client > maxClient || dep.Clock > maxSafeInteger {
					return ErrInvalidUpdate // as readID does
				}
			}
			end, err := structEnd(clock, length)
			if err != nil {
				return err
			}
			visit(client, clock, end, skip)
			clock = end
		}
	}
	if s.err != nil {
		return wrapUpdateErr(scanReason(s.err))
	}
	return nil
}
