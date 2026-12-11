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
	<-firstCalled
	doc.Transact(func(txn *Transaction) { txt.Insert(txn, 5, " second", nil) }, "second")
	close(release)
	<-done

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
// numbered after it: it holds the document, whatever ran concurrently.
func TestUnit_OnCommit_BaseThenReplayMatchesTheDoc(t *testing.T) {
	doc := newTestDoc(1)
	m := doc.GetMap("m")
	for i := 0; i < 5; i++ {
		doc.Transact(func(txn *Transaction) { m.Set(txn, fmt.Sprint("pre", i), i) })
	}

	var mu sync.Mutex
	var got []CommittedUpdate
	doc.OnCommit(func(c CommittedUpdate) {
		mu.Lock()
		got = append(got, c)
		mu.Unlock()
	})

	var wg sync.WaitGroup
	start := make(chan struct{})
	const writers, perWriter = 4, 25
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < perWriter; i++ {
				doc.Transact(func(txn *Transaction) { m.Set(txn, fmt.Sprintf("w%d-%d", w, i), i) })
			}
		}()
	}
	close(start)
	time.Sleep(time.Millisecond)
	base, baseSeq := doc.EncodeStateAsUpdateWithSeq()
	wg.Wait()

	assert.GreaterOrEqual(t, baseSeq, uint64(5), "the base counts the commits before the reader")
	mu.Lock()
	defer mu.Unlock()
	sort.Slice(got, func(i, j int) bool { return got[i].Seq < got[j].Seq })
	require.Len(t, got, writers*perWriter)
	for i, c := range got {
		require.Equal(t, uint64(6+i), c.Seq, "numbers have no gaps")
	}

	replica := newTestDoc(2)
	require.NoError(t, replica.ApplyUpdate(base))
	for _, c := range got {
		if c.Seq <= baseSeq {
			continue
		}
		require.NoError(t, replica.ApplyUpdate(c.Update))
		require.Zero(t, replica.PendingStats().Items, "seq %d applied in order parks nothing", c.Seq)
	}
	assert.Equal(t, doc.GetMap("m").Entries(), replica.GetMap("m").Entries())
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
