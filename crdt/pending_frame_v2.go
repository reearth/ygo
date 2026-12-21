package crdt

import (
	"github.com/reearth/ygo/encoding"
	"github.com/reearth/ygo/internal/anycodec"
)

// v2Frame reads a V2 update's structs on its columns as a lenient
// pendingScanner does.
type v2Frame struct {
	d    *v2Decoder
	keys int
	err  error
	// gc is whether the struct item last read is a GC struct, which only
	// parked GC structs hold.
	gc bool
}

func (f *v2Frame) uint() uint64 {
	if f.err != nil {
		return 0
	}
	v, err := f.d.restDec.ReadVarUint()
	f.err = err
	return v
}

func (f *v2Frame) client() ClientID { return ClientID(uintInRun(&f.d.clientDec, f)) }

func clockInRun(d *anycodec.IntDiffOptRleDecoder, f *v2Frame) uint64 {
	if v, ok := d.ReadInRun(); ok {
		return uint64(v)
	}
	if f.err != nil {
		return 0
	}
	v, err := d.Read()
	f.err = err
	return uint64(v)
}

func uintInRun(d *anycodec.UintOptRleDecoder, f *v2Frame) uint64 {
	if v, ok := d.ReadInRun(); ok {
		return v
	}
	if f.err != nil {
		return 0
	}
	v, err := d.Read()
	f.err = err
	return v
}

func byteInRun(d *anycodec.RleByteDecoder, f *v2Frame) byte {
	if v, ok := d.ReadInRun(); ok {
		return v
	}
	if f.err != nil {
		return 0
	}
	v, err := d.Read()
	f.err = err
	return v
}

// text steps over a string of the string column and returns its length.
func (f *v2Frame) text() uint64 {
	if f.err != nil {
		return 0
	}
	v, err := f.d.stringDec.ReadUnits()
	f.err = err
	return v
}

func (f *v2Frame) any() {
	if f.err != nil {
		return
	}
	rest := f.d.restDec.RemainingBytes()
	n, err := anycodec.Skip(rest)
	*f.d.restDec = *encoding.NewDecoder(rest[n:])
	f.err = err
}

func (f *v2Frame) key() {
	if f.err != nil {
		return
	}
	index, err := f.d.keyClockDec.Read()
	if err == nil && index < 0 {
		err = ErrInvalidUpdate
	}
	f.err = err
	if f.err == nil && index >= int64(f.keys) {
		f.text()
		f.keys++
	}
}

// item reads one struct as pendingScanner.item reads it.
func (f *v2Frame) item() (length uint64, skip bool, deps [3]ID, numDeps int) {
	info := byteInRun(&f.d.infoDec, f)
	tag := info & 0x1f
	f.gc = tag == 0
	if tag == 0 {
		return uintInRun(&f.d.lenDec, f), false, deps, 0
	}
	if tag == 10 {
		return f.uint(), true, deps, 0
	}
	if info&flagHasOrigin != 0 {
		deps[numDeps] = ID{Client: f.client(), Clock: clockInRun(&f.d.leftClockDec, f)}
		numDeps++
	}
	if info&flagHasRightOrigin != 0 {
		deps[numDeps] = ID{Client: f.client(), Clock: clockInRun(&f.d.rightClockDec, f)}
		numDeps++
	}
	if numDeps == 0 {
		if byteInRun(&f.d.parentInfoDec, f) == 1 {
			f.text()
		} else {
			deps[0] = ID{Client: f.client(), Clock: clockInRun(&f.d.leftClockDec, f)}
			numDeps++
		}
		if info&flagHasParentSub != 0 {
			f.text()
		}
	}
	return f.content(tag), false, deps, numDeps
}

// content reads a struct's content as the lenient pendingScanner does, and is
// its length.
func (f *v2Frame) content(tag byte) uint64 {
	switch tag {
	case wireDeleted:
		return uintInRun(&f.d.lenDec, f)
	case wireString:
		return f.text()
	case wireJSON, wireAny:
		n := uintInRun(&f.d.lenDec, f)
		if n > maxV2Items {
			f.fail(ErrInvalidUpdate)
			return 0
		}
		for i := uint64(0); i < n && f.err == nil; i++ {
			if tag == wireJSON {
				// No JSON value is empty, and an exhausted pool reads as one
				// for free, so a run of them must not cost a walk per value.
				if f.text() == 0 && f.err == nil {
					f.fail(ErrInvalidUpdate)
				}
			} else {
				f.any()
			}
		}
		return n
	case wireBinary:
		if f.err == nil {
			_, f.err = f.d.restDec.ReadVarBytes()
		}
	case wireEmbed:
		f.any()
	case wireFormat:
		f.key()
		f.any()
	case wireType:
		// The raw ref, as readTypeRef clamps refs past a byte to none with a name.
		if ref := uintInRun(&f.d.typeRefDec, f); ref == 3 || ref == 5 {
			f.key()
		}
	case wireDoc:
		f.text()
		f.any()
	case wireMove:
		f.uint()
		f.uint()
		f.uint()
	default:
		// No update reaches this: the group walk or v2StructCount reads every tag first.
		f.fail(ErrInvalidUpdate)
	}
	return 1
}

// fail stops the frame for err, unless it has stopped already.
func (f *v2Frame) fail(err error) {
	if f.err == nil {
		f.err = err
	}
}

// scanPendingGroupsV2 is scanPendingGroupsV1 for a V2 update.
func scanPendingGroupsV2(d *v2Decoder, known StateVector, remaining int, clientRange *pendingClientRange, superseded groupSet, structs int, parked *pendingUpdate) (pendingPass, error) {
	var result pendingPass
	read := 0
	f := v2Frame{d: d}
	clients := f.uint()
	if f.err != nil {
		return result, scanReason(f.err)
	}
	if clients > maxV2Items {
		return result, ErrInvalidUpdate
	}
	var total uint64
	first := true
	for i := uint64(0); i < clients && f.err == nil; i++ {
		n := f.uint()
		total += n
		if total > maxV2Items {
			return result, ErrInvalidUpdate
		}
		client, clock := f.client(), f.uint()
		drop := superseded.has(i)
		if clientRange != nil && !drop {
			clientRange.add(client, first)
			first = false
		}
		knownClock := known.Clock(client)
		startClock := knownClock
		var depClient ClientID
		var depClock uint64
		depCached := false
		for j := uint64(0); j < n && f.err == nil; j++ {
			length, skip, deps, numDeps := f.item()
			if f.err != nil {
				// A struct the frame cannot read refuses the update for that
				// reason, before any count of it.
				break
			}
			end := clock + length
			if end < clock {
				return result, ErrInvalidUpdate
			}
			if !drop && !skip && end > knownClock {
				ready := clock <= knownClock
				if ready {
					for _, dep := range deps[:numDeps] {
						at := knownClock
						if dep.Client != client {
							if !depCached || dep.Client != depClient {
								depClient, depClock, depCached = dep.Client, known.Clock(dep.Client), true
							}
							at = depClock
						}
						if dep.Clock >= at {
							ready = false
							break
						}
					}
				}
				if ready {
					knownClock = end
					result.progressed = true
				} else if !parked.holds(client, clock, knownClock, end, f.gc) {
					result.pending++
					if clients == 1 && result.pending > remaining {
						return result, ErrInvalidUpdate
					}
				}
			}
			clock = end
			read++
			if unread := pendingUnread(structs, read, i+1 == clients, n-j-1); unread >= 0 && result.pending+unread <= remaining {
				return result, nil
			}
		}
		if knownClock != startClock {
			known[client] = knownClock
		}
	}
	if f.err != nil {
		return result, scanReason(f.err)
	}
	return result, nil
}
