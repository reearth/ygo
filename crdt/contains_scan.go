package crdt

// scanStructEndsV1 reads a V1 update as decodeStructsV1 does, refusing what it
// refuses, but builds no struct or value: ends holds, for each client, the
// clock after its last struct that is not a skip.
func scanStructEndsV1(update []byte) (ends StateVector, ds DeleteSet, err error) {
	s := newPendingScanner(update, false)
	limit := s.limit()
	clients := s.uint()
	if s.err != nil {
		return nil, DeleteSet{}, wrapUpdateErr(s.err)
	}
	if clients > limit {
		return nil, DeleteSet{}, ErrInvalidUpdate
	}
	ends = make(StateVector)
	var total uint64
	for range clients {
		n := s.uint()
		if s.err != nil {
			return nil, DeleteSet{}, wrapUpdateErr(s.err)
		}
		if total += n; total > limit {
			return nil, DeleteSet{}, ErrInvalidUpdate
		}
		start, err := readID(s.rest)
		if err != nil {
			return nil, DeleteSet{}, wrapUpdateErr(err)
		}
		clock, end := start.Clock, uint64(0)
		for range n {
			length, skip, deps, numDeps := s.item()
			if s.err != nil {
				return nil, DeleteSet{}, wrapUpdateErr(s.err)
			}
			for _, dep := range deps[:numDeps] {
				if dep.Client > maxClient || dep.Clock > maxSafeInteger {
					return nil, DeleteSet{}, ErrInvalidUpdate
				}
			}
			if clock, err = structEnd(clock, length); err != nil {
				return nil, DeleteSet{}, err
			}
			if !skip {
				end = clock
			}
		}
		// A later group for the client replaces earlier ones, as in apply.
		ends[start.Client] = end
	}
	if ds, err = decodeDeleteSet(s.rest); err != nil {
		return nil, DeleteSet{}, wrapUpdateErr(err)
	}
	return ends, ds, nil
}
