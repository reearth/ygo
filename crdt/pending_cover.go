package crdt

import (
	"cmp"
	"slices"
	"sort"
)

// The pending queue parks a re-sent struct once, as Yjs does, since reconnects and stored states re-send parked structs.

// clockSpan is the clocks [start, end) of one client.
type clockSpan struct{ start, end uint64 }

// pendingCover is the clock spans a pending queue holds per client, with GC
// structs kept apart because only a parked GC struct holds a GC copy.
type pendingCover struct {
	spans map[ClientID]*spanList
	gc    map[ClientID]*spanList
}

// spanBlock is the most spans a spanList block holds before it splits.
const spanBlock = 1024

// spanList is a client's sorted, coalesced spans, kept in blocks so an insert
// moves at most one block and the block list, not every span after it.
type spanList struct{ blocks [][]clockSpan }

// newSpanList holds the sorted, coalesced spans.
func newSpanList(spans []clockSpan) *spanList {
	l := &spanList{}
	for len(spans) > 0 {
		n := min(len(spans), spanBlock/2)
		l.blocks = append(l.blocks, slices.Clone(spans[:n]))
		spans = spans[n:]
	}
	return l
}

// all is the list's spans in order, in a new slice.
func (l *spanList) all() []clockSpan {
	if l == nil {
		return nil
	}
	var out []clockSpan
	for _, b := range l.blocks {
		out = append(out, b...)
	}
	return out
}

// first is the position of the first span whose end is above clock, or at or
// above it when touch; b is len(l.blocks) when there is none.
func (l *spanList) first(clock uint64, touch bool) (b, k int) {
	if l == nil {
		return 0, 0
	}
	past := func(sp clockSpan) bool { return sp.end > clock || touch && sp.end == clock }
	b = sort.Search(len(l.blocks), func(i int) bool { return past(l.blocks[i][len(l.blocks[i])-1]) })
	if b == len(l.blocks) {
		return b, 0
	}
	blk := l.blocks[b]
	return b, sort.Search(len(blk), func(i int) bool { return past(blk[i]) })
}

// at is the span at a position first returned, if there is one.
func (l *spanList) at(b, k int) (clockSpan, bool) {
	if l == nil || b >= len(l.blocks) {
		return clockSpan{}, false
	}
	return l.blocks[b][k], true
}

// add adds [start, end), merging the spans it overlaps or touches.
func (l *spanList) add(start, end uint64) {
	b, k := l.first(start, true)
	if sp, ok := l.at(b, k); !ok || sp.start > end {
		l.insertAt(b, k, clockSpan{start, end})
		return
	}
	merged := clockSpan{min(start, l.blocks[b][k].start), end}
	for {
		sp, ok := l.at(b, k)
		if !ok || sp.start > merged.end {
			break
		}
		merged.end = max(merged.end, sp.end)
		l.blocks[b] = slices.Delete(l.blocks[b], k, k+1)
		if len(l.blocks[b]) == 0 {
			l.blocks = slices.Delete(l.blocks, b, b+1)
		} else if k == len(l.blocks[b]) {
			b, k = b+1, 0
		}
	}
	b, k = l.first(merged.start, false)
	l.insertAt(b, k, merged)
}

// insertAt puts sp at the position, splitting a block that grows past spanBlock.
func (l *spanList) insertAt(b, k int, sp clockSpan) {
	if len(l.blocks) == 0 {
		l.blocks = [][]clockSpan{{sp}}
		return
	}
	if b == len(l.blocks) {
		b, k = b-1, len(l.blocks[b-1])
	}
	blk := slices.Insert(l.blocks[b], k, sp)
	if len(blk) <= spanBlock {
		l.blocks[b] = blk
		return
	}
	half := len(blk) / 2
	l.blocks[b] = slices.Clip(blk[:half])
	l.blocks = slices.Insert(l.blocks, b+1, slices.Clone(blk[half:]))
}

// isGCStruct reports whether it is a GC placeholder (wire tag 0).
func isGCStruct(it *Item) bool { return it.Deleted && it.isGCOrphan() }

func (c *pendingCover) of(gc bool) map[ClientID]*spanList {
	if gc {
		return c.gc
	}
	return c.spans
}

// coverOf is p's cover, built on first use and kept current by addCover.
func (p *pendingUpdate) coverOf() *pendingCover {
	if p.cover == nil {
		p.cover = &pendingCover{spans: spanLists(sortedSpans(p.items, false)), gc: spanLists(sortedSpans(p.items, true))}
	}
	return p.cover
}

// spanLists keeps each client's sorted spans in a spanList.
func spanLists(m map[ClientID][]clockSpan) map[ClientID]*spanList {
	out := make(map[ClientID]*spanList, len(m))
	for c, spans := range m {
		out[c] = newSpanList(spans)
	}
	return out
}

// sortedSpans is the merged spans of items (GC structs only when gcOnly) per
// client, built in one pass for structs in clock order.
func sortedSpans(items []*Item, gcOnly bool) map[ClientID][]clockSpan {
	spans := make(map[ClientID][]clockSpan)
	var unsorted map[ClientID]bool
	var client ClientID
	var list []clockSpan
	have := false
	for _, it := range items {
		if gcOnly && !isGCStruct(it) {
			continue
		}
		start := it.ID.Clock
		end := start + uint64(it.Content.Len())
		if end <= start {
			continue
		}
		if !have || it.ID.Client != client {
			if have {
				spans[client] = list
			}
			client, list, have = it.ID.Client, spans[it.ID.Client], true
		}
		switch n := len(list); {
		case n > 0 && start >= list[n-1].start && start <= list[n-1].end:
			list[n-1].end = max(list[n-1].end, end)
		case n > 0 && start < list[n-1].start:
			if unsorted == nil {
				unsorted = make(map[ClientID]bool)
			}
			unsorted[client] = true
			list = append(list, clockSpan{start, end})
		default:
			list = append(list, clockSpan{start, end})
		}
	}
	if have {
		spans[client] = list
	}
	for c := range unsorted {
		spans[c] = coalesce(spans[c])
	}
	return spans
}

// coalesce sorts list and merges the spans that overlap or touch.
func coalesce(list []clockSpan) []clockSpan {
	slices.SortFunc(list, func(a, b clockSpan) int { return cmp.Compare(a.start, b.start) })
	merged := list[:1]
	for _, s := range list[1:] {
		if last := &merged[len(merged)-1]; s.start <= last.end {
			last.end = max(last.end, s.end)
		} else {
			merged = append(merged, s)
		}
	}
	return merged
}

// addCover adds the clocks of items just parked in p to p's cover, if any.
func (p *pendingUpdate) addCover(items []*Item) {
	if p.cover == nil {
		return
	}
	for _, it := range items {
		insertSpan(p.cover.spans, it)
		if isGCStruct(it) {
			insertSpan(p.cover.gc, it)
		}
	}
}

// insertSpan adds its clocks to m, merging the spans they overlap or touch.
func insertSpan(m map[ClientID]*spanList, it *Item) {
	start := it.ID.Clock
	end := start + uint64(it.Content.Len())
	if end <= start {
		return
	}
	l := m[it.ID.Client]
	if l == nil {
		l = &spanList{}
		m[it.ID.Client] = l
	}
	l.add(start, end)
}

// heldUntil is the first clock of [max(clock, from), end) of client that p
// does not hold (as GC structs, when gc), or end; p may be nil.
func (p *pendingUpdate) heldUntil(client ClientID, clock, from, end uint64, gc bool) uint64 {
	start := max(clock, from)
	if p == nil || start >= end {
		return start
	}
	l := p.coverOf().of(gc)[client]
	sp, ok := l.at(l.first(start, false))
	if !ok || sp.start > start {
		return start
	}
	return min(sp.end, end)
}

// holds reports whether p holds every clock of [max(clock, from), end) of
// client (as GC structs, when gc), so a struct spanning them parks nothing.
func (p *pendingUpdate) holds(client ClientID, clock, from, end uint64, gc bool) bool {
	return p.heldUntil(client, clock, from, end, gc) >= end
}

// heldTailFrom is where the span of p holding end-1 of [start, end) starts,
// when it starts after start, or else end.
func (p *pendingUpdate) heldTailFrom(client ClientID, start, end uint64, gc bool) uint64 {
	l := p.coverOf().of(gc)[client]
	sp, ok := l.at(l.first(end, true))
	if !ok || sp.start >= end || sp.start <= start {
		return end
	}
	return sp.start
}

// unparked trims only item's held front and tail, so an arrival spanning a gap in the queue's clocks parks the clocks past the gap again.
func unparked(s *StructStore, item *Item, from uint64) *Item {
	p := s.pending
	if p == nil {
		return item
	}
	client := item.ID.Client
	gc := isGCStruct(item)
	end := item.ID.Clock + uint64(item.Content.Len())
	at := p.heldUntil(client, item.ID.Clock, from, end, gc)
	if at >= end {
		return nil
	}
	if at > max(item.ID.Clock, from) {
		sliceItemFront(item, int(at-item.ID.Clock))
	}
	if tail := p.heldTailFrom(client, max(at, item.ID.Clock), end, gc); tail < end {
		item.Content.Splice(int(tail - item.ID.Clock))
	}
	return item
}
