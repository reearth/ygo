package websocket_test

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/cluster"
	"github.com/reearth/ygo/crdt"
	ygws "github.com/reearth/ygo/provider/websocket"
	ygsync "github.com/reearth/ygo/sync"
)

// unmergedText is a text of l characters typed in turn by clients 5 and 6, so
// none of its items merge.
func unmergedText(t *testing.T, l int) *crdt.Doc {
	t.Helper()
	a, b := crdt.New(crdt.WithClientID(5)), crdt.New(crdt.WithClientID(6))
	writers := [2]*crdt.Doc{a, b}
	for i := range l {
		from, to := writers[i%2], writers[(i+1)%2]
		text := from.GetText("t")
		from.Transact(func(txn *crdt.Transaction) { text.Insert(txn, text.Len(), "c", nil) })
		require.NoError(t, crdt.ApplyUpdateV1(to, crdt.EncodeStateAsUpdateV1(from, to.StateVector()), nil))
	}
	return a
}

// scanningUpdate is one character from each of n clients, each typed right
// after the first character of unmergedText with its other characters unseen,
// so each scans the whole text.
func scanningUpdate(t *testing.T, n int) []byte {
	t.Helper()
	firstChar := crdt.New(crdt.WithClientID(5))
	text := firstChar.GetText("t")
	firstChar.Transact(func(txn *crdt.Transaction) { text.Insert(txn, 0, "c", nil) })
	updates := make([][]byte, 0, n)
	for i := range n {
		w := crdt.New(crdt.WithClientID(crdt.ClientID(100 + i)))
		require.NoError(t, crdt.ApplyUpdateV1(w, crdt.EncodeStateAsUpdateV1(firstChar, nil), nil))
		wt := w.GetText("t")
		w.Transact(func(txn *crdt.Transaction) { wt.Insert(txn, 1, "x", nil) })
		updates = append(updates, crdt.EncodeStateAsUpdateV1(w, firstChar.StateVector()))
	}
	merged, err := crdt.MergeUpdatesV1(updates...)
	require.NoError(t, err)
	return merged
}

// A server bounds its own peers' updates and not what the relay brings, so a
// bounded node keeps the same part of an update as its unbounded peer node, and
// both converge once a peer of the unbounded node sends the rest.
func TestInteg_MaxIntegrateScan_BoundsPeersNotTheRelay(t *testing.T) {
	const l, n = 200, 4
	base := unmergedText(t, l)
	state := crdt.EncodeStateAsUpdateV1(base, nil)
	update := scanningUpdate(t, n)
	want := crdt.New()
	require.NoError(t, crdt.ApplyUpdateV1(want, state, nil))
	require.NoError(t, crdt.ApplyUpdateV1(want, update, nil))

	relay := cluster.NewMemRelay(cluster.WithBufferSize(1024))
	t.Cleanup(func() { _ = relay.Close() })
	bounded, open := ygws.NewServer(), ygws.NewServer()
	bounded.MaxIntegrateScan = 3 * l / 2 // one item's scan fits, two do not
	for _, srv := range []*ygws.Server{bounded, open} {
		srv.HocuspocusFraming = true
		require.NoError(t, srv.AttachRelay(relay))
	}
	tsBounded, tsOpen := httptest.NewServer(bounded), httptest.NewServer(open)
	t.Cleanup(tsBounded.Close)
	t.Cleanup(tsOpen.Close)

	onBounded := hpDial(t, tsBounded, "room", false, crdt.New())
	hpSend(t, onBounded, "room", tagSync, ygsync.EncodeUpdate(state))
	require.Equal(t, []uint64{1}, syncStatuses(t, onBounded, "room"), "the text scans nothing")
	hpSend(t, onBounded, "room", tagSync, ygsync.EncodeUpdate(update))
	require.Equal(t, []uint64{0}, syncStatuses(t, onBounded, "room"), "the update passes the bound")

	roomText := func(srv *ygws.Server) string {
		if doc := srv.GetDoc("room"); doc != nil {
			return doc.GetText("t").ToString()
		}
		return ""
	}
	kept := roomText(bounded)
	require.Greater(t, len(kept), l, "the bounded node keeps what landed")
	require.Less(t, len(kept), l+n, "the bounded node keeps only what landed")
	require.Eventually(t, func() bool { return roomText(open) == kept }, 5*time.Second, 5*time.Millisecond,
		"the unbounded node applies what the bounded node kept, and nothing more")

	onOpen := hpDial(t, tsOpen, "room", false, crdt.New())
	hpSend(t, onOpen, "room", tagSync, ygsync.EncodeUpdate(update))
	require.Equal(t, []uint64{1}, syncStatuses(t, onOpen, "room"), "the unbounded node applies it whole")
	full := want.GetText("t").ToString()
	assert.Equal(t, full, roomText(open))
	assert.Eventually(t, func() bool { return roomText(bounded) == full }, 5*time.Second, 5*time.Millisecond,
		"the relay brings the rest to the bounded node unbounded")
}
