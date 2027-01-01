package crdt

import (
	"bytes"
	"maps"
	"reflect"
	"slices"
	"sort"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/reearth/ygo/encoding"
)

// HeldStructsDifferV1 reports whether the V1 update carries, at a clock of
// client from from on that doc also holds, something other than what doc holds
// there. An apply skips clocks the document holds, so a second writer using
// client's ID loses its edits without an error; this tells it from an honest
// resend.
//
// Each clock is compared on its own, so how either side split or merged its
// structs does not matter: the content unit, the origin, the right origin and,
// for a struct without origins, the parent and key. Not compared are clocks doc
// does not hold or only has parked, garbage-collected structs, and the content
// of a unit that either side holds as deleted, so a second writer can go unseen
// there. U+FFFD equals either half of a surrogate pair, since a split between
// the halves leaves it in their place.
//
// Call it after applying update: before, another apply can take the clocks in
// between. It decodes update outside doc's lock and compares under the read
// lock, so do not call it from a Transact callback on doc. The cost is linear in
// update and in the structs it is compared with; a long run of text outside
// ASCII is read from its start. An update that does not decode returns an error
// wrapping ErrInvalidUpdate.
func HeldStructsDifferV1(doc *Doc, update []byte, client ClientID, from uint64) (bool, error) {
	structs, _, err := decodeStructsV1(newScratchDoc(), update)
	if err != nil {
		return false, err
	}
	sent := structs[client]
	if len(sent) == 0 {
		return false, nil
	}
	doc.mu.RLock()
	defer doc.mu.RUnlock()
	held := doc.store.clients[client]
	if len(held) == 0 {
		return false, nil
	}
	last := held[len(held)-1]
	heldEnd := last.ID.Clock + uint64(last.Content.Len())
	var units unitReaders
	for _, u := range sent {
		lo := max(u.ID.Clock, from)
		hi := min(u.ID.Clock+uint64(u.Content.Len()), heldEnd)
		if lo >= hi || u.isGCOrphan() {
			continue
		}
		i := max(sort.Search(len(held), func(i int) bool { return held[i].ID.Clock > lo })-1, 0)
		for ; i < len(held) && held[i].ID.Clock < hi; i++ {
			h := held[i]
			a, b := max(lo, h.ID.Clock), min(hi, h.ID.Clock+uint64(h.Content.Len()))
			if a >= b || h.isGCOrphan() {
				continue
			}
			if unitsDiffer(u, h, a, b, &units) {
				return true, nil
			}
		}
	}
	return false, nil
}

// unitsDiffer is whether u and h differ at clocks [a, b), which both cover.
func unitsDiffer(u, h *Item, a, b uint64, units *unitReaders) bool {
	if unitOrigin(u, a) != unitOrigin(h, a) || optionalID(u.OriginRight) != optionalID(h.OriginRight) {
		return true
	}
	// A unit with no origin and no right origin names its parent and key;
	// one with an origin is placed by it, and its parent is the origin's.
	// Equal origins at a leave h's unit with none either.
	if a == u.ID.Clock && u.Origin == nil && u.OriginRight == nil &&
		(parentOf(u) != parentOf(h) || !parentSubEqual(u.ParentSub, h.ParentSub)) {
		return true
	}
	return contentDiffers(u, h, a-u.ID.Clock, a-h.ID.Clock, b-a, units)
}

// idOrNone is an optional ID as a comparable value.
type idOrNone struct {
	id  ID
	set bool
}

func optionalID(id *ID) idOrNone {
	if id == nil {
		return idOrNone{}
	}
	return idOrNone{id: *id, set: true}
}

// unitOrigin is the origin of item's unit at clock: the item's own origin at
// its first clock, and the unit before it after that, as a split there gives
// the right part.
func unitOrigin(item *Item, clock uint64) idOrNone {
	if clock == item.ID.Clock {
		return optionalID(item.Origin)
	}
	return idOrNone{id: ID{Client: item.ID.Client, Clock: clock - 1}, set: true}
}

// structParent is where an item without origins says it lives: a root type by
// name, or a nested type by the ID of the item holding it.
type structParent struct {
	root   string
	nested idOrNone
}

// parentOf is item's parent as its V1 encoding names it: a struct decoded
// without integrating it holds a root parent as a type and a nested one as
// its parent ID, and an integrated struct holds either as a type.
func parentOf(item *Item) structParent {
	switch {
	case item.Parent != nil && item.Parent.item != nil:
		return structParent{nested: optionalID(&item.Parent.item.ID)}
	case item.Parent != nil:
		return structParent{root: item.Parent.name}
	default:
		return structParent{nested: optionalID(item.parentID)}
	}
}

// contentDiffers is whether n units of u's content from offset ui and of
// h's from offset hi differ. Deleted content on either side is not compared.
func contentDiffers(u, h *Item, ui, hi, n uint64, units *unitReaders) bool {
	uc, hc := u.Content, h.Content
	_, uDeleted := uc.(*ContentDeleted)
	_, hDeleted := hc.(*ContentDeleted)
	if uDeleted || hDeleted {
		return false
	}
	if contentTagOf(uc) != contentTagOf(hc) {
		return true
	}
	switch x := uc.(type) {
	case *ContentString:
		y := hc.(*ContentString)
		if len(x.Str) == x.Len() && len(y.Str) == y.Len() {
			// ASCII: a byte is a unit, so a long run is not converted.
			return x.Str[ui:ui+n] != y.Str[hi:hi+n]
		}
		units.sent.seek(u, x.Str, ui)
		units.held.seek(h, y.Str, hi)
		for range n {
			if !sameUnit(units.sent.next(), units.held.next()) {
				return true
			}
		}
		return false
	case *ContentAny:
		y := hc.(*ContentAny)
		return !sameAnys(x.Vals[ui:ui+n], y.Vals[hi:hi+n])
	case *ContentJSON:
		y := hc.(*ContentJSON)
		return !sameEncoding(NewContentJSON(x.Vals[ui:ui+n]...), NewContentJSON(y.Vals[hi:hi+n]...))
	default:
		// Every other content is one unit long.
		return !sameEncoding(uc, hc)
	}
}

// sameUnit is whether two UTF-16 units can come from one writer: a split inside
// a surrogate pair leaves U+FFFD for each half, on one side only until both
// have split there.
func sameUnit(a, b uint16) bool {
	return a == b ||
		a == utf8.RuneError && utf16.IsSurrogate(rune(b)) ||
		b == utf8.RuneError && utf16.IsSurrogate(rune(a))
}

// sameEncoding is whether a and b, contents of one kind, encode alike, at once
// or after a decode: a number its own document still holds as a Go integer can
// be written in another form than one that was received.
func sameEncoding(a, b Content) bool {
	x, y := encodedContent(a), encodedContent(b)
	if bytes.Equal(x, y) {
		return true
	}
	tag := contentTagOf(a)
	x, errX := reencoded(tag, x)
	y, errY := reencoded(tag, y)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}

// sameAnys is whether a and b are equal once encoded and decoded. Numbers are
// compared by value: Yjs sends a float it received as an integer when it is one.
func sameAnys(a, b []any) bool {
	x, y := encodedContent(NewContentAny(a...)), encodedContent(NewContentAny(b...))
	if bytes.Equal(x, y) {
		return true
	}
	tag := contentTagOf(&ContentAny{})
	c, errC := decodeContent(encoding.NewDecoder(x), newScratchDoc(), tag)
	d, errD := decodeContent(encoding.NewDecoder(y), newScratchDoc(), tag)
	if errC != nil || errD != nil {
		return false
	}
	return slices.EqualFunc(c.(*ContentAny).Vals, d.(*ContentAny).Vals, sameAny)
}

// sameAny compares two decoded values.
func sameAny(a, b any) bool {
	switch x := a.(type) {
	case []any:
		y, ok := b.([]any)
		return ok && slices.EqualFunc(x, y, sameAny)
	case map[string]any:
		y, ok := b.(map[string]any)
		return ok && maps.EqualFunc(x, y, sameAny)
	case []byte:
		y, ok := b.([]byte)
		return ok && bytes.Equal(x, y)
	case int64, float32, float64:
		return sameNumber(a, b)
	default:
		return reflect.DeepEqual(a, b)
	}
}

// sameNumber compares two decoded numbers without rounding one integer into
// another.
func sameNumber(a, b any) bool {
	i, aInt := a.(int64)
	j, bInt := b.(int64)
	if aInt && bInt {
		return i == j
	}
	x, okX := floatOf(a)
	y, okY := floatOf(b)
	switch {
	case !okX || !okY:
		return false
	case aInt:
		return x == y && y < 1<<63 && int64(y) == i
	case bInt:
		return x == y && x < 1<<63 && int64(x) == j
	default:
		return x == y || x != x && y != y //nolint:staticcheck // NaN
	}
}

func floatOf(v any) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	default:
		return 0, false
	}
}

// reencoded is encoded, a content of kind tag, decoded and encoded again.
func reencoded(tag byte, encoded []byte) ([]byte, error) {
	c, err := decodeContent(encoding.NewDecoder(encoded), newScratchDoc(), tag)
	if err != nil {
		return nil, err
	}
	return encodedContent(c), nil
}

// encodedContent is c as an item's V1 encoding writes it.
func encodedContent(c Content) []byte {
	return encoding.EncodeBytes(func(enc *encoding.Encoder) { encodeContent(enc, c, 0) })
}

// unitReaders holds each side's place in the string last compared, since
// comparisons go forward and mostly stay in one of them.
type unitReaders struct {
	sent, held unitReader
}

// unitReader reads the UTF-16 units of item's string in order, without
// converting the string.
type unitReader struct {
	item *Item
	rest string
	low  uint16 // the low half of the pair next has begun, 0 when none
	at   uint64 // the unit next returns
}

// seek moves r to unit at of item's string str.
func (r *unitReader) seek(item *Item, str string, at uint64) {
	if r.item != item || at < r.at {
		*r = unitReader{item: item, rest: str}
	}
	for r.at < at {
		r.next()
	}
}

func (r *unitReader) next() uint16 {
	r.at++
	if low := r.low; low != 0 {
		r.low = 0
		return low
	}
	c, size := utf8.DecodeRuneInString(r.rest)
	r.rest = r.rest[size:]
	if c > 0xffff {
		high, low := utf16.EncodeRune(c)
		r.low = uint16(low)
		return uint16(high)
	}
	return uint16(c)
}
