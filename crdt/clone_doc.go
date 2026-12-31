package crdt

import "math"

// CloneDoc returns a new, independent document in src's state, with what src
// has received but cannot integrate yet still parked, as Yjs cloneDoc does.
//
// The clone is configured by opts alone, as New is: it takes neither src's
// options and settings nor its observers, and has its own client ID and GUID
// unless opts sets them. Deleted content src keeps, under WithGC(false) or for
// an UndoManager, is collected unless opts has WithGC(false). The clone parks
// all that src does, even past its own WithMaxPendingItems, which then refuses
// only later updates. A subdocument is a new, empty document with the GUID of
// src's: clone its content on its own.
//
// It costs about as much as encoding src's state and applying it, and values
// have the types an applied update gives them, such as int64 for an int. It
// fails with ErrInvalidUpdate for a state no update can carry, one of more than
// 1,048,576 structs.
//
// Must not be called from inside a Transact callback, nor from a callback that
// runs under the read lock, such as YArray.ForEach's.
func CloneDoc(src *Doc, opts ...DocOption) (*Doc, error) {
	state, parked, parkedDeletes, scanHeld := encodeForClone(src)

	clone := New(opts...)
	maxPending, noCleanup := clone.maxPendingItems, clone.noFormatCleanup
	// The cleanup would delete markers src holds.
	clone.maxPendingItems, clone.noFormatCleanup = math.MaxInt, true
	var err error
	clone.Transact(func(txn *Transaction) {
		txn.Local = false
		if err = applyV2Txn(txn, state); err != nil {
			return
		}
		clone.store.parkDeletes(parkedDeletes)
		items := make([]*Item, 0, len(parked))
		for _, update := range parked {
			perClient, _, decodeErr := decodeStructsV2(clone, update)
			if decodeErr != nil {
				err = decodeErr
				return
			}
			for _, structs := range perClient {
				items = append(items, structs...)
			}
		}
		err = parkWithinUpdatePending(txn, items)
		clone.store.scanUntried = scanHeld
	})
	if err != nil {
		return nil, err
	}
	clone.maxPendingItems, clone.noFormatCleanup = maxPending, noCleanup
	return clone, nil
}

// encodeForClone returns src's integrated state and, apart from it, one update
// per parked item, since a merge would cut those that overlap, a copy of the
// parked deletes, and whether a scan bound alone may hold a parked item back.
func encodeForClone(src *Doc) (state []byte, parked [][]byte, deletes DeleteSet, scanHeld bool) {
	src.mu.Lock()
	defer src.mu.Unlock()
	s := src.store
	state = encodeV2Locked(src, nil)
	if s.pending != nil {
		parked = make([][]byte, len(s.pending.items))
		for i, it := range s.pending.items {
			parked[i] = encodeStructStoreV2(map[ClientID][]*Item{it.ID.Client: {it}}, newDeleteSet(), nil)
		}
	}
	deletes = newDeleteSet()
	deletes.Merge(s.pendingDs)
	return state, parked, deletes, s.scanUntried || len(s.scanBlocked) > 0
}
