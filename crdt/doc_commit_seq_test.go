package crdt

import (
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// waitFor fails t when ch is not closed within a few seconds, so a mutation
// that stops OnCommit firing fails instead of hanging.
func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func seqs(cs []CommittedUpdate) []uint64 {
	out := make([]uint64, len(cs))
	for i, c := range cs {
		out[i] = c.Seq
	}
	return out
}

// Only a commit that adds or deletes something takes a number, and OnCommit
// gets the bytes and origin OnUpdate gets, without an OnUpdate observer too.
func TestUnit_OnCommit_NumbersCommitsThatChangeTheDoc(t *testing.T) {
	doc := newTestDoc(1)
	var got []CommittedUpdate
	doc.OnCommit(func(c CommittedUpdate) { got = append(got, c) })
	txt := doc.GetText("t")

	doc.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "ab", nil) }, "first")
	doc.Transact(func(*Transaction) {}, "no-op")
	doc.Transact(func(txn *Transaction) { txt.Delete(txn, 0, 1) }, "second")
	require.NoError(t, doc.ApplyUpdate(doc.EncodeStateAsUpdate()), "an apply of known content")

	require.Equal(t, []uint64{1, 2}, seqs(got))
	assert.Equal(t, "first", got[0].Origin)
	assert.Equal(t, "second", got[1].Origin)

	replica := newTestDoc(2)
	for _, c := range got {
		require.NoError(t, replica.ApplyUpdate(c.Update))
	}
	assert.Equal(t, "b", replica.GetText("t").ToString())
}

// An update that only parks changes nothing and takes no number; the update
// that fills the gap takes one and carries the parked structs.
func TestUnit_OnCommit_ParkedUpdateTakesNoNumber(t *testing.T) {
	src := newTestDoc(1)
	srcTxt := src.GetText("t")
	src.Transact(func(txn *Transaction) { srcTxt.Insert(txn, 0, "hello", nil) })
	first := src.EncodeStateAsUpdate()
	sv := src.StateVector()
	src.Transact(func(txn *Transaction) { srcTxt.Insert(txn, 5, " world", nil) })
	second := EncodeStateAsUpdateV1(src, sv)

	doc := newTestDoc(2)
	var got []CommittedUpdate
	doc.OnCommit(func(c CommittedUpdate) { got = append(got, c) })
	require.NoError(t, doc.ApplyUpdate(second))
	assert.Empty(t, got, "a parked update commits nothing")
	_, seq := doc.EncodeStateAsUpdateWithSeq()
	assert.Zero(t, seq)

	require.NoError(t, doc.ApplyUpdate(first))
	require.Equal(t, []uint64{1}, seqs(got))
	replica := newTestDoc(3)
	require.NoError(t, replica.ApplyUpdate(got[0].Update))
	assert.Equal(t, "hello world", replica.GetText("t").ToString())
}

// A parked update that also deletes an item the doc holds commits that
// deletion, so it takes a number.
func TestUnit_OnCommit_ParkedUpdateWithADeletionIsNumbered(t *testing.T) {
	src := newTestDoc(1)
	srcTxt := src.GetText("t")
	src.Transact(func(txn *Transaction) { srcTxt.Insert(txn, 0, "hello", nil) })
	first := src.EncodeStateAsUpdate()
	sv := src.StateVector()
	src.Transact(func(txn *Transaction) { srcTxt.Insert(txn, 5, "X", nil) })
	gap := EncodeStateAsUpdateV1(src, sv)
	sv = src.StateVector()
	src.Transact(func(txn *Transaction) {
		srcTxt.Delete(txn, 0, 1)
		srcTxt.Insert(txn, 5, "Y", nil)
	})
	parkedWithDelete := EncodeStateAsUpdateV1(src, sv)

	doc := newTestDoc(2)
	require.NoError(t, doc.ApplyUpdate(first))
	var got []CommittedUpdate
	doc.OnCommit(func(c CommittedUpdate) { got = append(got, c) })
	require.NoError(t, doc.ApplyUpdate(parkedWithDelete))
	require.Equal(t, []uint64{2}, seqs(got))
	assert.Equal(t, "ello", doc.GetText("t").ToString())

	require.NoError(t, doc.ApplyUpdate(gap))
	require.Equal(t, []uint64{2, 3}, seqs(got))
	assert.Equal(t, srcTxt.ToString(), doc.GetText("t").ToString())
}

// An empty array insert stores nothing, as in Yjs, and the decoder drops a
// peer's zero-length struct: neither takes a number.
func TestUnit_OnCommit_EmptyContentTakesNoNumber(t *testing.T) {
	doc := newTestDoc(1)
	var got []CommittedUpdate
	doc.OnCommit(func(c CommittedUpdate) { got = append(got, c) })
	updates := 0
	doc.OnUpdate(func([]byte, any) { updates++ })
	arr := doc.GetArray("a")
	events := 0
	arr.Observe(func(YArrayEvent) { events++ })

	doc.Transact(func(txn *Transaction) {
		arr.Push(txn, nil)
		arr.Insert(txn, 0, []any{})
	})
	assert.Empty(t, doc.store.clients[doc.clientID], "an empty insert stores no item")
	assert.Zero(t, events)

	// One struct from client 7 at clock 0 in root "a": a ContentAny of
	// length zero, and an empty delete set.
	zeroLength := []byte{1, 1, 7, 0, wireAny, 1, 1, 'a', 0, 0}
	require.NoError(t, doc.ApplyUpdate(zeroLength))
	assert.Empty(t, doc.store.clients[7])
	assert.Empty(t, got)
	assert.Zero(t, updates)
	_, seq := doc.EncodeStateAsUpdateWithSeq()
	assert.Zero(t, seq)
}

// A struct of length zero advances no clock, so it does not count as a
// change.
func TestUnit_StructStore_AppendCountsStructsThatAdvanceAClock(t *testing.T) {
	s := newStructStore()
	s.Append(&Item{ID: ID{Client: 1, Clock: 0}, Content: NewContentAny()})
	assert.Zero(t, s.appended)
	s.Append(&Item{ID: ID{Client: 1, Clock: 0}, Content: NewContentAny(1)})
	assert.Equal(t, uint64(1), s.appended)
}

// Observers run after the unlock, so a slow observer of one commit can see
// the next commit's observers run first. The numbers still give the order.
func TestUnit_OnCommit_SeqOrdersCommitsDeliveredOutOfOrder(t *testing.T) {
	doc := newTestDoc(1)
	txt := doc.GetText("t")
	var mu sync.Mutex
	var delivered []CommittedUpdate
	release := make(chan struct{})
	firstCalled := make(chan struct{})
	doc.OnCommit(func(c CommittedUpdate) {
		if c.Origin == "first" {
			close(firstCalled)
			<-release
		}
		mu.Lock()
		delivered = append(delivered, c)
		mu.Unlock()
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		doc.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "first", nil) }, "first")
	}()
	waitFor(t, firstCalled, "the first commit's OnCommit")
	doc.Transact(func(txn *Transaction) { txt.Insert(txn, 5, " second", nil) }, "second")
	close(release)
	waitFor(t, done, "the first commit to return")

	require.Len(t, delivered, 2)
	assert.Equal(t, "second", delivered[0].Origin, "delivered out of commit order")
	sort.Slice(delivered, func(i, j int) bool { return delivered[i].Seq < delivered[j].Seq })
	require.Equal(t, []uint64{1, 2}, seqs(delivered))

	// Rendered in sequence order, each commit is credited with its own text.
	replica := newTestDoc(2)
	renders := make([]string, 0, len(delivered))
	for _, c := range delivered {
		require.NoError(t, replica.ApplyUpdate(c.Update))
		renders = append(renders, replica.GetText("t").ToString())
	}
	assert.Equal(t, []string{"first", "first second"}, renders)
}

// A reader registers, takes a base with its number, and replays the updates
// numbered after it: it holds the document. One base is taken at a fixed
// point mid-stream; up to 15 more are taken while the writers run, and each must hold
// exactly the commits numbered up to its own number.
func TestUnit_OnCommit_BaseThenReplayMatchesTheDoc(t *testing.T) {
	doc := newTestDoc(1)
	m := doc.GetMap("m")
	for i := 0; i < 5; i++ {
		doc.Transact(func(txn *Transaction) { m.Set(txn, fmt.Sprint("pre", i), i) })
	}
	pre, preSeq := doc.EncodeStateAsUpdateWithSeq()
	require.Equal(t, uint64(5), preSeq)

	var mu sync.Mutex
	var got []CommittedUpdate
	doc.OnCommit(func(c CommittedUpdate) {
		mu.Lock()
		got = append(got, c)
		mu.Unlock()
	})

	type base struct {
		update []byte
		seq    uint64
	}
	var bases []base
	const writers, perWriter = 4, 100
	var halfway, all sync.WaitGroup
	resume := make(chan struct{})
	for w := 0; w < writers; w++ {
		halfway.Add(1)
		all.Add(1)
		go func() {
			defer all.Done()
			for i := 0; i < perWriter; i++ {
				if i == perWriter/2 {
					halfway.Done()
					<-resume
				}
				doc.Transact(func(txn *Transaction) { m.Set(txn, fmt.Sprintf("w%d-%d", w, i), i) })
			}
		}()
	}
	halfway.Wait()
	u, s := doc.EncodeStateAsUpdateWithSeq()
	require.Equal(t, uint64(5+writers*perWriter/2), s, "the fixed base counts every commit before it")
	bases = append(bases, base{u, s})
	close(resume)
	finished := make(chan struct{})
	go func() { all.Wait(); close(finished) }()
	for running := true; running && len(bases) < 16; {
		select {
		case <-finished:
			running = false
		default:
			u, s := doc.EncodeStateAsUpdateWithSeq()
			bases = append(bases, base{u, s})
		}
	}
	waitFor(t, finished, "the writers")

	mu.Lock()
	defer mu.Unlock()
	sort.Slice(got, func(i, j int) bool { return got[i].Seq < got[j].Seq })
	require.Len(t, got, writers*perWriter)
	for i, c := range got {
		require.Equal(t, uint64(6+i), c.Seq, "numbers have no gaps")
	}

	for _, b := range bases {
		fromBase := newTestDoc(2)
		require.NoError(t, fromBase.ApplyUpdate(b.update))
		// The commits numbered up to the base's number, replayed in order,
		// give the same state the base holds.
		fromStream := newTestDoc(3)
		require.NoError(t, fromStream.ApplyUpdate(pre))
		for _, c := range got {
			if c.Seq > b.seq {
				break
			}
			require.NoError(t, fromStream.ApplyUpdate(c.Update))
		}
		require.Equal(t, fromStream.GetMap("m").Entries(), fromBase.GetMap("m").Entries(), "base numbered %d", b.seq)

		for _, c := range got {
			if c.Seq <= b.seq {
				continue
			}
			require.NoError(t, fromBase.ApplyUpdate(c.Update))
			require.Zero(t, fromBase.PendingStats().Items, "seq %d applied in order parks nothing", c.Seq)
		}
		require.Equal(t, doc.GetMap("m").Entries(), fromBase.GetMap("m").Entries(), "base numbered %d, replayed", b.seq)
	}
}

// The format cleanup a remote change starts is a commit of its own, with a
// nil origin, numbered after the change.
func TestUnit_OnCommit_FormatCleanupTakesTheNextNumber(t *testing.T) {
	a, b := newTestDoc(1), newTestDoc(2)
	at, bt := a.GetText("t"), b.GetText("t")
	a.Transact(func(txn *Transaction) { at.Insert(txn, 0, "abc", nil) })
	syncText(t, a, b, nil)
	a.Transact(func(txn *Transaction) { at.Delete(txn, 0, 3) })
	b.Transact(func(txn *Transaction) { bt.Format(txn, 2, 1, Attributes{"bold": true}) })
	_, before := b.EncodeStateAsUpdateWithSeq()

	var got []CommittedUpdate
	var updates []any
	b.OnCommit(func(c CommittedUpdate) { got = append(got, c) })
	b.OnUpdate(func(_ []byte, o any) { updates = append(updates, o) })
	syncText(t, a, b, "remote")

	require.Len(t, got, 2)
	assert.Equal(t, []uint64{before + 1, before + 2}, seqs(got))
	assert.Equal(t, []any{"remote", nil}, []any{got[0].Origin, got[1].Origin})
	assert.Equal(t, []any{got[0].Origin, got[1].Origin}, updates, "OnUpdate sees the same commits")
}

// A panicking fn still commits what it did, numbered, before the panic
// reaches the caller; a later commit takes the next number.
func TestUnit_OnCommit_PanickingTransactionIsNumbered(t *testing.T) {
	doc := newTestDoc(1)
	txt := doc.GetText("t")
	var got []CommittedUpdate
	doc.OnCommit(func(c CommittedUpdate) { got = append(got, c) })

	p := recoverPanic(func() {
		doc.Transact(func(txn *Transaction) {
			txt.Insert(txn, 0, "partial", nil)
			panic("boom")
		})
	})
	require.Equal(t, "boom", p)
	doc.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "x", nil) })
	assert.Equal(t, []uint64{1, 2}, seqs(got))
}

// A panicking observer does not stop OnCommit, which runs last.
func TestUnit_OnCommit_RunsAfterAPanickingObserver(t *testing.T) {
	doc := newTestDoc(1)
	m := doc.GetMap("m")
	var order []string
	m.Observe(func(YMapEvent) { order = append(order, "type"); panic("observer") })
	doc.OnUpdate(func([]byte, any) { order = append(order, "update") })
	doc.OnCommit(func(CommittedUpdate) { order = append(order, "commit") })

	p := recoverPanic(func() { doc.Transact(func(txn *Transaction) { m.Set(txn, "k", "v") }) })
	assert.Equal(t, "observer", p)
	assert.Equal(t, []string{"type", "update", "commit"}, order)
}

func TestUnit_OnCommit_UnsubscribeAndDestroy(t *testing.T) {
	doc := newTestDoc(1)
	m := doc.GetMap("m")
	var a, b int
	unA := doc.OnCommit(func(CommittedUpdate) { a++ })
	doc.OnCommit(func(CommittedUpdate) { b++ })
	doc.Transact(func(txn *Transaction) { m.Set(txn, "k", 1) })
	unA()
	unA()
	doc.Transact(func(txn *Transaction) { m.Set(txn, "k", 2) })
	assert.Equal(t, 1, a)
	assert.Equal(t, 2, b)

	// Numbers count commits whether or not anything observes them.
	_, seq := doc.EncodeStateAsUpdateWithSeq()
	assert.Equal(t, uint64(2), seq)

	doc.Destroy()
	assert.Empty(t, doc.onCommit)
}

// Numbers advance with no observer registered, so a reader whose base was
// taken before it registered sees a gap instead of silently missing commits.
func TestUnit_OnCommit_NumbersAdvanceWithoutObservers(t *testing.T) {
	doc := newTestDoc(1)
	m := doc.GetMap("m")
	_, baseSeq := doc.EncodeStateAsUpdateWithSeq()
	doc.Transact(func(txn *Transaction) { m.Set(txn, "missed", 1) })
	var got []CommittedUpdate
	doc.OnCommit(func(c CommittedUpdate) { got = append(got, c) })
	doc.Transact(func(txn *Transaction) { m.Set(txn, "seen", 1) })
	require.Len(t, got, 1)
	assert.Equal(t, baseSeq+2, got[0].Seq, "the missed commit shows as a gap")
}

// CommitSeq is the number of the doc's last commit. A commit has its number
// before its observers run, so a reader on another goroutine reads it while
// those observers are still held; a commit that changes nothing leaves it.
func TestUnit_CommitSeq_IsTheLastCommitsNumberBeforeItsObserversRun(t *testing.T) {
	doc := newTestDoc(1)
	txt := doc.GetText("t")
	assert.Zero(t, doc.CommitSeq(), "a new doc has made no commit")

	held := make(chan struct{})
	release := make(chan struct{})
	doc.OnCommit(func(c CommittedUpdate) {
		if c.Origin == "held" {
			close(held)
			<-release
		}
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		doc.Transact(func(txn *Transaction) { txt.Insert(txn, 0, "a", nil) }, "held")
	}()
	waitFor(t, held, "the commit's OnCommit")
	assert.Equal(t, uint64(1), doc.CommitSeq(), "the commit is numbered while its observers are held")
	close(release)
	waitFor(t, done, "the commit to return")

	doc.Transact(func(*Transaction) {}, "no-op")
	assert.Equal(t, uint64(1), doc.CommitSeq(), "a commit that changes nothing takes no number")
	doc.Transact(func(txn *Transaction) { txt.Insert(txn, 1, "b", nil) })
	_, seq := doc.EncodeStateAsUpdateWithSeq()
	assert.Equal(t, uint64(2), seq)
	assert.Equal(t, seq, doc.CommitSeq(), "the number EncodeStateAsUpdateWithSeq reads")
}
