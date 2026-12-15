package crdt

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// B holds a marker that A's deletion leaves redundant, as in
// TestUnit_YText_FormatCleanup_IsLocalFollowUpTxn, where the default cleans it
// up. With the cleanup off, the remote update is B's only transaction and
// update, and the marker stays.
func TestUnit_YText_WithoutFormatCleanup_RemoteApplyMakesNoCommit(t *testing.T) {
	a := newTestDoc(1)
	b := New(WithClientID(2), WithFormatCleanup(false))
	at, bt := a.GetText("t"), b.GetText("t")
	a.Transact(func(txn *Transaction) { at.Insert(txn, 0, "abc", nil) })
	syncText(t, a, b, nil)
	a.Transact(func(txn *Transaction) { at.Delete(txn, 0, 3) })
	b.Transact(func(txn *Transaction) { bt.Format(txn, 2, 1, Attributes{"bold": true}) })

	var origins []any
	var updates int
	b.OnAfterTransaction(func(txn *Transaction) { origins = append(origins, txn.Origin) })
	b.OnUpdate(func([]byte, any) { updates++ })
	syncText(t, a, b, "remote")
	assert.Equal(t, []any{"remote"}, origins, "no cleanup transaction")
	assert.Equal(t, 1, updates, "no cleanup update")
	assert.Equal(t, 2, countLiveContentFormat(b), "the redundant marker stays")
}

// A server's copy reads its text and applies what two editors send, but no
// editor receives the copy's own updates. The copy integrates the editors'
// concurrent changes in its own order, so its cleanup deletes a marker neither
// editor deletes, and its text renders differently, as in Yjs. With the
// cleanup off the copy holds exactly the editors' state.
func TestUnit_YText_WithoutFormatCleanup_ServerCopyOfTwoEditors(t *testing.T) {
	bold, boldOff, italic := Attributes{"bold": true}, Attributes{"bold": nil}, Attributes{"italic": true}
	for _, cleanup := range []bool{true, false} {
		t.Run(fmt.Sprintf("cleanup=%t", cleanup), func(t *testing.T) {
			a, b := newTestDoc(1), newTestDoc(2)
			server := New(WithClientID(3), WithFormatCleanup(cleanup))
			serverText := server.GetText("t")
			var toA, toB [][]byte
			a.OnUpdate(func(update []byte, _ any) {
				toB = append(toB, update)
				require.NoError(t, ApplyUpdateV1(server, update, nil))
			})
			b.OnUpdate(func(update []byte, _ any) {
				toA = append(toA, update)
				require.NoError(t, ApplyUpdateV1(server, update, nil))
			})
			deliver := func() {
				for len(toA)+len(toB) > 0 {
					forA, forB := toA, toB
					toA, toB = nil, nil
					for _, u := range forB {
						require.NoError(t, ApplyUpdateV1(b, u, nil))
					}
					for _, u := range forA {
						require.NoError(t, ApplyUpdateV1(a, u, nil))
					}
				}
			}
			at, bt := a.GetText("t"), b.GetText("t")
			a.Transact(func(txn *Transaction) { at.Insert(txn, 0, "ab", italic) })
			deliver()
			a.Transact(func(txn *Transaction) { at.Format(txn, 0, 1, bold) })
			a.Transact(func(txn *Transaction) { at.Insert(txn, 1, "ab", boldOff) })
			b.Transact(func(txn *Transaction) { bt.Format(txn, 0, 1, bold) })
			deliver()
			a.Transact(func(txn *Transaction) { at.Format(txn, 0, 2, bold) })
			b.Transact(func(txn *Transaction) { bt.Delete(txn, 1, 3) })
			a.Transact(func(txn *Transaction) { at.Insert(txn, 2, "ab", italic) })
			deliver()

			require.Equal(t, EncodeStateAsUpdateV1(a, nil), EncodeStateAsUpdateV1(b, nil))
			want := []Delta{
				{Op: DeltaOpInsert, Insert: "a", Attributes: Attributes{"bold": true, "italic": true}},
				{Op: DeltaOpInsert, Insert: "ab", Attributes: italic},
			}
			require.Equal(t, want, at.ToDelta())
			if cleanup {
				assert.NotEqual(t, want, serverText.ToDelta(), "the copy's cleanup deleted a marker the editors keep")
				return
			}
			assert.Equal(t, want, serverText.ToDelta())
			assert.Equal(t, EncodeStateAsUpdateV1(a, nil), EncodeStateAsUpdateV1(server, nil))
		})
	}
}

// SetFormatCleanup switches the cleanup after construction: a document loads
// without it, keeping a redundant marker, and the next remote deletion after
// SetFormatCleanup(true) cleans up in a follow-up transaction.
func TestUnit_YText_SetFormatCleanup(t *testing.T) {
	for _, turnOn := range []bool{false, true} {
		t.Run(fmt.Sprintf("turnOn=%t", turnOn), func(t *testing.T) {
			a := newTestDoc(1)
			b := New(WithClientID(2), WithFormatCleanup(false))
			at, bt := a.GetText("t"), b.GetText("t")
			a.Transact(func(txn *Transaction) { at.Insert(txn, 0, "abcd", nil) })
			syncText(t, a, b, nil)
			a.Transact(func(txn *Transaction) { at.Delete(txn, 0, 3) })
			b.Transact(func(txn *Transaction) { bt.Format(txn, 2, 1, Attributes{"bold": true}) })
			syncText(t, a, b, "load")
			require.Equal(t, 2, countLiveContentFormat(b), "loaded without the cleanup")

			var updates int
			b.OnUpdate(func([]byte, any) { updates++ })
			if turnOn {
				b.SetFormatCleanup(true)
			}
			a.Transact(func(txn *Transaction) { at.Delete(txn, 0, 1) })
			syncText(t, a, b, "remote")
			if turnOn {
				assert.Equal(t, 2, updates, "the remote update and its cleanup")
				assert.Equal(t, 1, countLiveContentFormat(b))
			} else {
				assert.Equal(t, 1, updates)
				assert.Equal(t, 2, countLiveContentFormat(b))
			}
		})
	}
}
