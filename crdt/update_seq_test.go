package crdt

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// twoInserts returns two updates of one client: first inserts "a" into text
// "t", second inserts "b" after it, so second depends on first.
func twoInserts(t *testing.T, client uint64) (first, second []byte) {
	t.Helper()
	d := newTestDoc(client)
	txt := d.GetText("t")
	d.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "a", nil) })
	first = EncodeStateAsUpdateV1(d, nil)
	sv := d.StateVector()
	d.Transact(func(txn *Transaction) { txt.Insert(txn, 1, "b", nil) })
	second = EncodeStateAsUpdateV1(d, sv)
	return first, second
}

// soleMapSet returns an update of its own client that sets key in map "m".
func soleMapSet(t *testing.T, client uint64, key string) []byte {
	t.Helper()
	d := newTestDoc(client)
	m := d.GetMap("m")
	d.Transact(func(txn *Transaction) { m.Set(txn, key, "v") })
	return EncodeStateAsUpdateV1(d, nil)
}

func TestUnit_ApplyUpdateV1Seq_ReportsHeldParkedAndSeq(t *testing.T) {
	first, second := twoInserts(t, 7)
	_, orphan := twoInserts(t, 9)
	partly, err := MergeUpdatesV1(soleMapSet(t, 11, "k"), orphan)
	require.NoError(t, err)

	doc := newTestDoc(1)
	steps := []struct {
		name   string
		update []byte
		want   AppliedUpdate
	}{
		{"new content takes the next number", first, AppliedUpdate{Seq: 1}},
		{"held content gets the last number", first, AppliedUpdate{Held: true, Seq: 1}},
		{"wholly parked content takes no number", mapSetMissing(t), AppliedUpdate{Parked: true, Seq: 1}},
		{"a dependency's commit carries what waited on it", second, AppliedUpdate{Seq: 2}},
		{"partly parked content numbers its integrated part", partly, AppliedUpdate{Parked: true, Seq: 3}},
	}
	for _, s := range steps {
		got, err := ApplyUpdateV1Seq(doc, s.update, nil, ApplyOptions{})
		require.NoError(t, err, s.name)
		assert.Equal(t, s.want, got, s.name)
	}
	assert.Equal(t, uint64(3), doc.CommitSeq())
	assert.Equal(t, "ab", doc.GetText("t").ToString())
}

// mapSetMissing returns the second of two map updates of one client, whose
// first is never applied: it parks.
func mapSetMissing(t *testing.T) []byte {
	t.Helper()
	d := newTestDoc(21)
	m := d.GetMap("m2")
	d.Transact(func(txn *Transaction) { m.Set(txn, "x", "1") })
	sv := d.StateVector()
	d.Transact(func(txn *Transaction) { m.Set(txn, "y", "2") })
	return EncodeStateAsUpdateV1(d, sv)
}

func TestUnit_ApplyUpdateV1Seq_ParkedUntilItsDependencyCommits(t *testing.T) {
	first, second := twoInserts(t, 7)
	doc := newTestDoc(1)
	commits := 0
	doc.OnCommit(func(CommittedUpdate) { commits++ })

	res, err := ApplyUpdateV1Seq(doc, second, nil, ApplyOptions{})
	require.NoError(t, err)
	assert.True(t, res.Parked)
	assert.Equal(t, uint64(0), res.Seq)
	assert.Equal(t, 0, commits, "a parked update fires no observer")
	held, seq, err := DocContainsUpdateV1Seq(doc, second)
	require.NoError(t, err)
	assert.False(t, held)
	assert.Equal(t, uint64(0), seq)

	res, err = ApplyUpdateV1Seq(doc, first, nil, ApplyOptions{})
	require.NoError(t, err)
	assert.Equal(t, AppliedUpdate{Seq: 1}, res)
	held, seq, err = DocContainsUpdateV1Seq(doc, second)
	require.NoError(t, err)
	assert.True(t, held, "the dependency's commit integrated what waited on it")
	assert.Equal(t, uint64(1), seq)
}

// A held apply racing the commit that brought its content gets that commit's
// number, even before the commit's observers have run: an observer counting
// commits would still read 0.
func TestUnit_ApplyUpdateV1Seq_HeldBeforeTheFirstCommitsObserversRun(t *testing.T) {
	first, _ := twoInserts(t, 7)
	doc := newTestDoc(1)
	gate := make(chan struct{})
	entered := make(chan struct{})
	observed := 0
	doc.OnUpdate(func([]byte, any) { close(entered); <-gate })
	doc.OnCommit(func(CommittedUpdate) { observed++ })

	done := make(chan AppliedUpdate)
	go func() {
		res, _ := ApplyUpdateV1Seq(doc, first, "A", ApplyOptions{})
		done <- res
	}()
	waitFor(t, entered, "the first commit's observer")
	res, err := ApplyUpdateV1Seq(doc, first, "B", ApplyOptions{})
	require.NoError(t, err)
	assert.Equal(t, AppliedUpdate{Held: true, Seq: 1}, res)
	close(gate)
	assert.Equal(t, uint64(1), (<-done).Seq)
	assert.Equal(t, 1, observed)
}

func TestUnit_ApplyUpdateV1Seq_FailedApplyReportsTheError(t *testing.T) {
	doc := newTestDoc(1)
	res, err := ApplyUpdateV1Seq(doc, []byte{0xff, 0xff, 0xff}, nil, ApplyOptions{})
	require.Error(t, err)
	assert.Nil(t, res.Landed)
	assert.Equal(t, uint64(0), doc.CommitSeq())
}

func TestUnit_DocContainsUpdateV1Seq_RejectsAnUndecodableUpdate(t *testing.T) {
	_, _, err := DocContainsUpdateV1Seq(newTestDoc(1), []byte{0xff, 0xff, 0xff})
	require.ErrorIs(t, err, ErrInvalidUpdate)
}

func TestUnit_Doc_CommitSeq_CountsChangingCommits(t *testing.T) {
	doc := newTestDoc(1)
	assert.Equal(t, uint64(0), doc.CommitSeq())
	txt := doc.GetText("t")
	doc.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "x", nil) })
	doc.Transact(func(*Transaction) {}) // changes nothing, takes no number
	assert.Equal(t, uint64(1), doc.CommitSeq())
}
