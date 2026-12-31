package crdt

import "math"

// CloneDoc returns a new, independent document in src's state, with what src
// has received but cannot integrate yet still parked, as Yjs cloneDoc does.
//
// The clone is configured by opts alone, as New is: it takes neither src's
// options and settings nor its observers, and has its own client ID and GUID
// unless opts sets them. Content src keeps under WithGC(false) is collected
// unless opts has WithGC(false) too. The clone parks all that src does, even
// past its own WithMaxPendingItems, which then refuses only later updates. An
// item src parks only because of ApplyOptions.MaxIntegrateScan integrates.
//
// It costs about as much as encoding src's state and applying it, and values
// have the types an applied update gives them, such as int64 for an int. Must
// not be called from inside a Transact callback.
func CloneDoc(src *Doc, opts ...DocOption) (*Doc, error) {
	state, parked := encodeForClone(src)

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
		for _, update := range parked {
			if err = applyV2Txn(txn, update); err != nil {
				return
			}
		}
	})
	if err != nil {
		return nil, err
	}
	clone.maxPendingItems, clone.noFormatCleanup = maxPending, noCleanup
	return clone, nil
}

// encodeForClone returns src's integrated state and, apart from it, one update
// per parked item and one for the parked deletes: merged into the state, parked
// structs that overlap would be cut.
func encodeForClone(src *Doc) (state []byte, parked [][]byte) {
	src.mu.Lock()
	defer src.mu.Unlock()
	s := src.store
	state = encodeV2Locked(src, nil)
	if s.pending != nil {
		for _, it := range s.pending.items {
			parked = append(parked, encodeStructStoreV2(map[ClientID][]*Item{it.ID.Client: {it}}, newDeleteSet(), nil))
		}
	}
	if len(s.pendingDs.clients) > 0 {
		parked = append(parked, encodeStructStoreV2(nil, s.pendingDs, nil))
	}
	return state, parked
}
