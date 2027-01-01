package crdt

import (
	"bytes"
	"encoding/hex"
	"math"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/encoding"
)

// Tests for HeldStructsDifferV1: whether an update carries, at a (client,
// clock) a document holds, a struct that differs from the document's.

// typed is the update of the transaction in which doc types text at index of
// root text "t".
func typed(doc *Doc, index int, text string) []byte {
	before := doc.StateVector()
	txt := doc.GetText("t")
	doc.Transact(func(txn *Transaction) { txt.Insert(txn, index, text, nil) })
	return EncodeStateAsUpdateV1(doc, before)
}

// typedIn is typed into root text root.
func typedIn(doc *Doc, root, text string) []byte {
	before := doc.StateVector()
	txt := doc.GetText(root)
	doc.Transact(func(txn *Transaction) { txt.Insert(txn, 0, text, nil) })
	return EncodeStateAsUpdateV1(doc, before)
}

// setKey is the update of the transaction in which doc sets key of m to v.
func setKey(doc *Doc, m *YMap, key string, v any) []byte {
	before := doc.StateVector()
	doc.Transact(func(txn *Transaction) { m.Set(txn, key, v) })
	return EncodeStateAsUpdateV1(doc, before)
}

// holding returns a document of client 99 that applied updates.
func holding(t *testing.T, updates ...[]byte) *Doc {
	t.Helper()
	return clientHolding(t, 99, updates...)
}

// clientHolding returns a document of client that applied updates.
func clientHolding(t *testing.T, client uint64, updates ...[]byte) *Doc {
	t.Helper()
	doc := newTestDoc(client)
	for _, u := range updates {
		require.NoError(t, ApplyUpdateV1(doc, u, nil))
	}
	return doc
}

func differ(t *testing.T, doc *Doc, update []byte, client ClientID, from uint64) bool {
	t.Helper()
	d, err := HeldStructsDifferV1(doc, update, client, from)
	require.NoError(t, err)
	return d
}

// A resend of what the document holds does not differ, whole or in part, and
// however the document merged or split the structs it holds.
func TestUnit_HeldStructsDifferV1_AnEqualResendDoesNotDiffer(t *testing.T) {
	writer := newTestDoc(7)
	a, b, c := typed(writer, 0, "a"), typed(writer, 1, "b"), typed(writer, 2, "c")
	m := writer.GetMap("m")
	key := setKey(writer, m, "k", 1)
	again := setKey(writer, m, "k", "two")
	embed := func() []byte {
		before := writer.StateVector()
		txt := writer.GetText("t")
		writer.Transact(func(txn *Transaction) { txt.InsertEmbed(txn, 0, map[string]any{"img": "x"}, nil) })
		return EncodeStateAsUpdateV1(writer, before)
	}()
	room := holding(t, EncodeStateAsUpdateV1(writer, nil))
	midway := typed(writer, 2, "-") // splits the run "abc" in room once applied
	require.NoError(t, ApplyUpdateV1(room, midway, nil))

	for name, update := range map[string][]byte{
		"the whole state":   EncodeStateAsUpdateV1(writer, nil),
		"one keystroke":     b,
		"the last one":      c,
		"two merged":        mustMerge(t, a, b),
		"a map entry":       key,
		"its overwrite":     again,
		"an embed":          embed,
		"the split's own":   midway,
		"the state from b+": EncodeStateAsUpdateV1(writer, StateVector{7: 1}),
	} {
		assert.False(t, differ(t, room, update, 7, 0), name)
	}
}

// The same client and clock with another content unit, origin, right origin,
// parent or key differs.
func TestUnit_HeldStructsDifferV1_ASecondWriterAtAHeldClockDiffers(t *testing.T) {
	other := newTestDoc(9)
	q := typed(other, 0, "Q")
	creator := newTestDoc(1)
	root := creator.GetMap("m")
	creator.Transact(func(txn *Transaction) {
		root.Set(txn, "x", NewMapPrelim())
		root.Set(txn, "y", NewMapPrelim())
	})
	containers := EncodeStateAsUpdateV1(creator, nil)
	nestedIn := func(doc *Doc, name string) *YMap {
		v, ok := doc.GetMap("m").Get(name)
		require.True(t, ok)
		return v.(*YMap)
	}
	// withQ is a document of client 7 that holds client 9's "Q", and
	// withContainers one that holds client 1's two nested maps.
	withQ := func() *Doc { return clientHolding(t, 7, q) }
	withContainers := func() *Doc { return clientHolding(t, 7, containers) }
	for name, tc := range map[string]struct {
		first, second func() []byte
	}{
		"content unit": {
			first:  func() []byte { return typed(newTestDoc(7), 0, "abc") },
			second: func() []byte { return typed(newTestDoc(7), 0, "abx") },
		},
		"origin": {
			first: func() []byte { return typed(newTestDoc(7), 0, "a") },
			second: func() []byte {
				doc := withQ()
				return typed(doc, 1, "a")
			},
		},
		"right origin": {
			first: func() []byte { return typed(newTestDoc(7), 0, "a") },
			second: func() []byte {
				doc := withQ()
				return typed(doc, 0, "a")
			},
		},
		"root parent": {
			first:  func() []byte { return typedIn(newTestDoc(7), "t", "a") },
			second: func() []byte { return typedIn(newTestDoc(7), "u", "a") },
		},
		"nested parent": {
			first: func() []byte {
				doc := withContainers()
				return setKey(doc, nestedIn(doc, "x"), "k", 1)
			},
			second: func() []byte {
				doc := withContainers()
				return setKey(doc, nestedIn(doc, "y"), "k", 1)
			},
		},
		"key": {
			first: func() []byte {
				doc := newTestDoc(7)
				return setKey(doc, doc.GetMap("m"), "k1", 1)
			},
			second: func() []byte {
				doc := newTestDoc(7)
				return setKey(doc, doc.GetMap("m"), "k2", 1)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			first, second := tc.first(), tc.second()
			room := holding(t, q, containers, first)
			assert.False(t, differ(t, room, first, 7, 0), "the first writer's own update")
			assert.True(t, differ(t, room, second, 7, 0), "the second writer's")
		})
	}
}

// A struct the document does not hold is not compared: one past the
// document's clock, one parked in its pending queue, one of another client,
// and a clock before from.
func TestUnit_HeldStructsDifferV1_AStructTheDocDoesNotHoldIsNotCompared(t *testing.T) {
	first := newTestDoc(7)
	ab := typed(first, 0, "ab")
	typed(first, 2, "cde")
	late := typed(first, 5, "f")
	room := holding(t, ab, late)
	require.Equal(t, 1, room.PendingStats().Items, "the room parks the struct at clock 5")

	second := newTestDoc(7)
	typed(second, 0, "ab")
	typed(second, 2, "CDE")
	lateSecond := typed(second, 5, "F")
	assert.False(t, differ(t, room, EncodeStateAsUpdateV1(second, StateVector{7: 2}), 7, 0),
		"clocks 2 to 4 are past what the room holds")
	assert.False(t, differ(t, room, lateSecond, 7, 0), "clock 5 is parked, not held")
	assert.False(t, differ(t, room, EncodeStateAsUpdateV1(second, nil), 7, 0),
		"the units the room holds are equal")

	third := newTestDoc(7)
	xy := typed(third, 0, "xy")
	assert.True(t, differ(t, room, xy, 7, 0))
	assert.True(t, differ(t, room, xy, 7, 1), "clock 1 is compared from 1")
	assert.False(t, differ(t, room, xy, 7, 2), "no clock from 2 is held")
	assert.False(t, differ(t, room, xy, 8, 0), "client 8's structs only are compared")
	assert.False(t, differ(t, newTestDoc(99), xy, 7, 0), "a document holding nothing")
}

// Deleted content keeps its origins, which are compared, and not its
// content, which is not.
func TestUnit_HeldStructsDifferV1_DeletedContentIsComparedByItsOrigins(t *testing.T) {
	first := newTestDoc(7)
	abc := typed(first, 0, "abc")
	room := holding(t, abc)
	txt := room.GetText("t")
	room.Transact(func(txn *Transaction) { txt.Delete(txn, 0, 3) })
	require.Empty(t, txt.ToString())

	assert.False(t, differ(t, room, abc, 7, 0), "the deleted run sent again")
	assert.False(t, differ(t, room, typed(newTestDoc(7), 0, "xyz"), 7, 0),
		"other content at the same clocks and origins: the room no longer holds the content")
	withQ := clientHolding(t, 7, typed(newTestDoc(9), 0, "Q"))
	assert.True(t, differ(t, room, typed(withQ, 1, "abc"), 7, 0), "another origin still differs")
}

// An update that does not decode returns an error and false, and no prefix
// of a valid update panics.
func TestUnit_HeldStructsDifferV1_AMalformedUpdateErrors(t *testing.T) {
	writer := newTestDoc(7)
	typed(writer, 0, "abc")
	m := writer.GetMap("m")
	setKey(writer, m, "k", map[string]any{"n": 1.5})
	update := EncodeStateAsUpdateV1(writer, nil)
	room := holding(t, update)

	for _, bad := range [][]byte{nil, {0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, update[:len(update)/2]} {
		d, err := HeldStructsDifferV1(room, bad, 7, 0)
		require.ErrorIs(t, err, ErrInvalidUpdate, "%x", bad)
		assert.False(t, d)
	}
	for n := range len(update) {
		require.NotPanics(t, func() {
			if d, err := HeldStructsDifferV1(room, update[:n], 7, 0); err != nil {
				assert.False(t, d)
			}
		}, "the first %d bytes", n)
	}
}

func mustMerge(t *testing.T, updates ...[]byte) []byte {
	t.Helper()
	u, err := MergeUpdatesV1(updates...)
	require.NoError(t, err)
	return u
}

// A split inside a surrogate pair leaves U+FFFD in one copy only, and the
// writer that has not seen the split still resends the pair.
func TestUnit_HeldStructsDifferV1_ASplitSurrogatePairDoesNotDiffer(t *testing.T) {
	writer := newTestDoc(7)
	typed(writer, 0, "a\U0001F600b")
	before := EncodeStateAsUpdateV1(writer, nil)
	other := clientHolding(t, 8, before)
	typed(other, 2, "-")
	room := holding(t, EncodeStateAsUpdateV1(other, nil))
	assert.False(t, differ(t, room, before, 7, 0))
	assert.False(t, differ(t, holding(t, before), EncodeStateAsUpdateV1(other, nil), 7, 0))
}

// Checked after its apply, the second of two racing writers is the one found.
func TestUnit_HeldStructsDifferV1_AfterTheApplyFindsOnlyTheDroppedWriter(t *testing.T) {
	first, second := typed(newTestDoc(7), 0, "one"), typed(newTestDoc(7), 0, "two")
	room := holding(t, first, second)
	assert.Equal(t, "one", room.GetText("t").ToString())
	assert.False(t, differ(t, room, first, 7, 0))
	assert.True(t, differ(t, room, second, 7, 0))
}

// An honest client's state never differs, whatever the room and the client
// split, merged or collected, and whichever encoding carried it.
func TestUnit_HeldStructsDifferV1_RandomHonestResendsDoNotDiffer(t *testing.T) {
	values := []any{1, 1.5, float32(0.5), "s", nil, []byte{1}, map[string]any{"b": 1, "a": []any{2.5}}}
	edit := func(r *rand.Rand, d *Doc) {
		txt, arr, m, x := d.GetText("t"), d.GetArray("a"), d.GetMap("m"), d.GetXmlFragment("x")
		d.Transact(func(txn *Transaction) {
			switch r.Intn(9) {
			case 0, 1:
				txt.Insert(txn, r.Intn(txt.Len()+1), []string{"abc", "a\U0001F600b", "\u00e9"}[r.Intn(3)], nil)
			case 2:
				if n := txt.Len(); n > 0 {
					at := r.Intn(n)
					txt.Delete(txn, at, 1+r.Intn(min(3, n-at)))
				}
			case 3:
				if n := txt.Len(); n > 1 {
					txt.Format(txn, r.Intn(n-1), 1, Attributes{"bold": r.Intn(2) == 0})
				}
			case 4:
				txt.InsertEmbed(txn, r.Intn(txt.Len()+1), map[string]any{"z": 1, "a": 1.5}, nil)
			case 5:
				m.Set(txn, string(rune('a'+r.Intn(3))), values[r.Intn(len(values))])
			case 6:
				arr.Insert(txn, r.Intn(arr.Len()+1), []any{values[r.Intn(len(values))], values[r.Intn(len(values))]})
			case 7:
				if n := arr.Len(); n > 1 {
					arr.Move(txn, r.Intn(n), r.Intn(n))
				}
			case 8:
				if n := arr.Len(); n > 0 {
					arr.Delete(txn, r.Intn(n), 1)
				}
				x.Insert(txn, 0, NewYXmlElement("p"))
			}
		})
	}
	send := func(r *rand.Rand, from, to *Doc) {
		if r.Intn(2) == 0 {
			require.NoError(t, ApplyUpdateV2(to, EncodeStateAsUpdateV2(from, to.StateVector()), nil))
			return
		}
		require.NoError(t, ApplyUpdateV1(to, EncodeStateAsUpdateV1(from, to.StateVector()), nil))
	}
	for seed := range int64(300) {
		r := rand.New(rand.NewSource(seed))
		room := New(WithClientID(99), WithGC(r.Intn(2) == 0))
		clients := make([]*Doc, 3)
		for i := range clients {
			clients[i] = New(WithClientID(ClientID(i+1)), WithGC(r.Intn(2) == 0))
		}
		for range 40 {
			c := clients[r.Intn(len(clients))]
			switch r.Intn(4) {
			case 0, 1:
				edit(r, c)
			case 2:
				send(r, c, room)
			case 3:
				send(r, room, c)
			}
			u := EncodeStateAsUpdateV1(c, nil)
			for id := range len(clients) {
				require.False(t, differ(t, room, u, ClientID(id+1), 0), "seed %d, client %d", seed, id+1)
			}
		}
	}
}

// A document compares what it wrote itself with its own state and with the
// state a peer echoes, whatever Go type it holds the number in.
func TestUnit_HeldStructsDifferV1_OwnNumbersDoNotDiffer(t *testing.T) {
	for _, v := range []any{int64(1 << 40), int64(1 << 31), int64(1<<53 + 1), uint64(1 << 63), float32(0.1), 0.1,
		map[string]any{"size": int64(1 << 32), "n": []any{int64(1 << 40)}}} {
		own := newTestDoc(7)
		arr, m, txt := own.GetArray("a"), own.GetMap("m"), own.GetText("t")
		own.Transact(func(txn *Transaction) {
			arr.Insert(txn, 0, []any{v, "x", v})
			m.Set(txn, "k", v)
			txt.InsertEmbed(txn, 0, map[string]any{"v": v}, Attributes{"w": v})
		})
		state := EncodeStateAsUpdateV1(own, nil)
		assert.False(t, differ(t, own, state, 7, 0), "%T %v, its own state", v, v)
		peer := holding(t, state)
		assert.False(t, differ(t, peer, state, 7, 0), "%T %v, received", v, v)
		viaV2 := newTestDoc(98)
		require.NoError(t, ApplyUpdateV2(viaV2, EncodeStateAsUpdateV2(peer, nil), nil))
		assert.False(t, differ(t, own, EncodeStateAsUpdateV1(viaV2, nil), 7, 0), "%T %v, echoed", v, v)
	}
	a, b := newTestDoc(7), newTestDoc(7)
	arrA, arrB := a.GetArray("a"), b.GetArray("a")
	a.Transact(func(txn *Transaction) { arrA.Insert(txn, 0, []any{int64(1 << 40)}) })
	b.Transact(func(txn *Transaction) { arrB.Insert(txn, 0, []any{int64(1 << 41)}) })
	assert.True(t, differ(t, a, EncodeStateAsUpdateV1(b, nil), 7, 0), "another number")
}

// Yjs holds one number type, so it sends a whole float back as an integer.
func TestUnit_HeldStructsDifferV1_WholeFloatsReturnFromYjsUnchanged(t *testing.T) {
	own := newTestDoc(7)
	arr := own.GetArray("a")
	own.Transact(func(txn *Transaction) {
		arr.Insert(txn, 0, []any{float32(1), float64(1), float64(1 << 40),
			map[string]any{"b": float64(2), "a": []any{float32(3)}}, int64(1 << 40), 0.5})
	})
	// Y.encodeStateAsUpdate after Y.applyUpdate of own's state, yjs 13.
	echoed, err := hex.DecodeString("0101070008010161067d017d017c538000007602016175017d0301627d027c538000007c3f00000000")
	require.NoError(t, err)
	assert.False(t, differ(t, own, echoed, 7, 0))

	other := bytes.Replace(echoed, []byte{0x7d, 0x03}, []byte{0x7d, 0x04}, 1)
	assert.True(t, differ(t, own, other, 7, 0), "another nested number")
}

func TestUnit_SameAny_ComparesNumbersByValue(t *testing.T) {
	const big = int64(1 << 60)
	for _, tc := range []struct {
		a, b any
		want bool
	}{
		{int64(1), float32(1), true},
		{float64(1), int64(1), true},
		{float32(0.5), 0.5, true},
		{math.NaN(), math.NaN(), true},
		{big, float64(big), true},
		{big, big + 1, false},
		{big + 1, float64(big), false},
		{int64(math.MaxInt64), float64(1 << 63), false},
		{int64(1), encoding.BigInt(1), false},
		{int64(1), true, false},
		{int64(1), nil, false},
		{[]any{int64(1)}, []any{int64(1), int64(1)}, false},
		{map[string]any{"a": int64(1)}, map[string]any{"b": int64(1)}, false},
		{[]byte{1}, []byte{1}, true},
	} {
		assert.Equal(t, tc.want, sameAny(tc.a, tc.b), "%T %v, %T %v", tc.a, tc.a, tc.b, tc.b)
		assert.Equal(t, tc.want, sameAny(tc.b, tc.a), "%T %v, %T %v", tc.b, tc.b, tc.a, tc.a)
	}
}

// JSON.stringify writes -0 as 0, so Yjs echoes an embed or a format value of -0
// as 0.
func TestUnit_HeldStructsDifferV1_NegativeZeroReturnsFromYjsAsZero(t *testing.T) {
	own := newTestDoc(7)
	txt := own.GetText("t")
	zero := math.Copysign(0, -1)
	own.Transact(func(txn *Transaction) {
		txt.InsertEmbed(txn, 0, map[string]any{"v": zero}, Attributes{"w": zero})
	})
	room := holding(t, EncodeStateAsUpdateV1(own, nil))
	// Y.encodeStateAsUpdate after Y.applyUpdate of own's state, yjs 13.
	echoed, err := hex.DecodeString("010307000601017401770130850700077b2276223a307d8607010177046e756c6c00")
	require.NoError(t, err)
	assert.False(t, differ(t, own, echoed, 7, 0))
	assert.False(t, differ(t, room, echoed, 7, 0))

	other := bytes.Replace(echoed, []byte(`{"v":0}`), []byte(`{"v":1}`), 1)
	assert.True(t, differ(t, room, other, 7, 0), "another embed")
	other = bytes.Replace(echoed, []byte("\x01w\x010"), []byte("\x01w\x011"), 1)
	require.NotEqual(t, echoed, other)
	assert.True(t, differ(t, room, other, 7, 0), "another format value")
}
