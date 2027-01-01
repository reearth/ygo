package crdt

// SetParkedOutOfState (off by default) leaves what d holds parked, its pending
// queue and pending deletes waiting for structs d lacks, out of every encode of
// d's state: EncodeStateAsUpdateV1, EncodeStateAsUpdateV2 and
// EncodeStateAsUpdateWithSeq. A reader of that state, such as a peer answered
// with it, then holds nothing d has not integrated, so it parks none of it in
// turn, and a peer whose WithMaxPendingItems is lower than what d has parked
// can still apply it.
//
// What is parked is kept: a later apply that fills its gap still drains it,
// and the commit that integrates it carries it in its update. Whoever answers a
// reader with the state must send it that commit too, not only the update that
// filled the gap; provider/websocket does, for its peers' and its relay's
// updates. PendingStats
// still counts it. A state saved under this setting does not carry it, so a
// copy loaded from that state does not hold it.
//
// Set it before the document is handed to any reader, such as from
// provider/websocket's OnLoadDocument.
func (d *Doc) SetParkedOutOfState(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.store.parkedOutOfState = on
}

// ParkedOutOfState reports SetParkedOutOfState's setting.
func (d *Doc) ParkedOutOfState() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.store.parkedOutOfState
}
