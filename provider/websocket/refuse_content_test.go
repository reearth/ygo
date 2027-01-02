package websocket_test

import (
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
)

// contentPeer returns a peer of client 2 holding room's state.
func contentPeer(t *testing.T, room *crdt.Doc) *crdt.Doc {
	t.Helper()
	peer := crdt.New(crdt.WithClientID(2))
	require.NoError(t, crdt.ApplyUpdateV1(peer, crdt.EncodeStateAsUpdateV1(room, nil), nil))
	return peer
}

// embedCount counts the embeds body shows.
func embedCount(doc *crdt.Doc) (n int) {
	for _, d := range doc.GetText("body").ToDelta() {
		if _, text := d.Insert.(string); !text {
			n++
		}
	}
	return n
}

// TestRefuseContent checks the hook of ExampleServer_refuseByContent.
func TestRefuseContent(t *testing.T) {
	t.Parallel()
	image := map[string]any{"image": "x"}
	// The room holds an embed of its own, which peers may send back.
	newRoom := func() *crdt.Doc {
		room := crdt.New(crdt.WithClientID(1))
		body := room.GetText("body")
		room.Transact(func(txn *crdt.Transaction) {
			body.Insert(txn, 0, "hello", nil)
			body.InsertEmbed(txn, 5, image, nil)
		})
		return room
	}
	edit := func(full bool, f func(body *crdt.YText, txn *crdt.Transaction)) func(*testing.T, *crdt.Doc) []byte {
		return func(t *testing.T, room *crdt.Doc) []byte {
			peer := contentPeer(t, room)
			before, body := peer.StateVector(), peer.GetText("body")
			peer.Transact(func(txn *crdt.Transaction) { f(body, txn) })
			if full {
				before = nil
			}
			return crdt.EncodeStateAsUpdateV1(peer, before)
		}
	}
	embed := func(body *crdt.YText, txn *crdt.Transaction) { body.InsertEmbed(txn, 2, image, nil) }

	for _, c := range []struct {
		name   string
		update func(*testing.T, *crdt.Doc) []byte
		refuse string
	}{
		{name: "formatted text", update: edit(false, func(b *crdt.YText, txn *crdt.Transaction) {
			b.Insert(txn, 2, "--", crdt.Attributes{"bold": true})
		})},
		{name: "text with the whole state, the room's embed included", update: edit(true, func(b *crdt.YText, txn *crdt.Transaction) {
			b.Insert(txn, 2, "--", nil)
		})},
		{name: "an embed", refuse: "content *crdt.ContentEmbed", update: edit(false, embed)},
		{name: "an embed with the whole state", refuse: "content *crdt.ContentEmbed", update: edit(true, embed)},
		{name: "an embed before a malformed end", refuse: "malformed update", update: func(t *testing.T, room *crdt.Doc) []byte {
			update := edit(false, embed)(t, room)
			return append(update[:len(update)-1:len(update)-1], 0xff) // in place of the empty delete set
		}},
		{name: "an embed the update deletes", refuse: "content *crdt.ContentEmbed", update: func(t *testing.T, room *crdt.Doc) []byte {
			peer := crdt.New(crdt.WithClientID(2), crdt.WithGC(false))
			require.NoError(t, crdt.ApplyUpdateV1(peer, crdt.EncodeStateAsUpdateV1(room, nil), nil))
			before, body := peer.StateVector(), peer.GetText("body")
			peer.Transact(func(txn *crdt.Transaction) { embed(body, txn) })
			peer.Transact(func(txn *crdt.Transaction) { body.Delete(txn, 2, 1) })
			return crdt.EncodeStateAsUpdateV1(peer, before)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			room := newRoom()
			update := c.update(t, room)
			err := checkContent(room, update, textOnly)
			if c.refuse != "" {
				require.EqualError(t, err, c.refuse)
				return
			}
			require.NoError(t, err)
			require.NoError(t, crdt.ApplyUpdateV1(room, update, nil))
			require.Equal(t, "he--llo", room.GetText("body").ToString()[:7])
		})
	}
}

// TestRefuseContent_CorruptedUpdates checks that no corruption of an update
// with an embed gets the embed past the hook.
func TestRefuseContent_CorruptedUpdates(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(1))
	passed := 0
	for i := range 20_000 {
		room := crdt.New(crdt.WithClientID(1))
		body := room.GetText("body")
		room.Transact(func(txn *crdt.Transaction) { body.Insert(txn, 0, "hello", nil) })
		peer := contentPeer(t, room)
		before, text := peer.StateVector(), peer.GetText("body")
		peer.Transact(func(txn *crdt.Transaction) {
			text.Insert(txn, 1, "ab", nil)
			text.InsertEmbed(txn, 2, 7, nil)
			text.Insert(txn, 6, "c", nil)
		})
		update := crdt.EncodeStateAsUpdateV1(peer, before)
		for range 1 + rng.Intn(3) {
			at := rng.Intn(len(update))
			switch rng.Intn(3) {
			case 0:
				update[at] = byte(rng.Intn(256))
			case 1:
				update[at] = byte(rng.Intn(12))
			default:
				update = append(update[:at:at], update[min(at+1, len(update)):]...)
			}
			if len(update) == 0 {
				break
			}
		}
		if checkContent(room, update, textOnly) != nil {
			continue
		}
		passed++
		_ = crdt.ApplyUpdateV1(room, update, nil)
		require.Zero(t, embedCount(room), "seed %d: % x", i, update)
	}
	require.NotZero(t, passed)
	t.Logf("%d corrupted updates passed the check", passed)
}
