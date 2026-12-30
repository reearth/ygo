package crdt

// shrunk is s, copied to its length once it holds under a quarter of its
// array, since a slice compacted in place keeps the array of the most it held.
// Each copied entry is paid for by more than three that went.
func shrunk[E any](s []E) []E {
	switch {
	case len(s) == 0:
		return nil
	case len(s) < cap(s)/4:
		fresh := make([]E, len(s))
		copy(fresh, s)
		return fresh
	}
	return s
}
