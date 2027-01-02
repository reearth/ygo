package crdt

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"

	"github.com/reearth/ygo/encoding"
)

// Wire content type tags matching the Yjs V1 protocol.
const (
	wireDeleted byte = 1
	wireJSON    byte = 2
	wireBinary  byte = 3
	wireString  byte = 4
	wireEmbed   byte = 5
	wireFormat  byte = 6
	wireType    byte = 7
	wireAny     byte = 8
	wireDoc     byte = 9
	// Tag 10 is reserved for skip structs (decode-only, handled before the switch).
	wireMove byte = 11 // ContentMove: CRDT-safe array move marker (ygo extension)
)

// Info byte flags for struct encoding.
const (
	flagHasOrigin      byte = 0x80
	flagHasRightOrigin byte = 0x40
	flagHasParentSub   byte = 0x20
)

// ErrInvalidUpdate is returned when a binary update cannot be decoded.
var ErrInvalidUpdate = errors.New("crdt: invalid update")

// ErrPendingCap, wrapping ErrInvalidUpdate, reports an update refused, before
// any change, because it would park more structs or delete ranges than
// WithMaxPendingItems allows. It can apply once the document holds what it
// waits for, but the check stops at the cap without reading the rest, which may
// not decode, so do not retry it without end.
var ErrPendingCap = fmt.Errorf("%w: it would park more than the document allows", ErrInvalidUpdate)

// ErrIntegrateScanBudget, wrapping ErrInvalidUpdate, reports an apply that
// stopped partway at ApplyOptions.MaxIntegrateScan, keeping what it integrated.
var ErrIntegrateScanBudget = fmt.Errorf("%w: its conflict scans pass the apply's bound", ErrInvalidUpdate)

// integrateScanBudgetExceeded is Item.integrate's panic at the bound; item
// needs more than left, what the bound left its scan.
type integrateScanBudgetExceeded struct {
	left uint32
	item *Item
}

// ── Public API ────────────────────────────────────────────────────────────────

// EncodeStateAsUpdateV1 encodes the part of doc newer than sv as a V1 binary
// update. Pass nil to encode the entire document state.
func EncodeStateAsUpdateV1(doc *Doc, sv StateVector) []byte {
	doc.mu.Lock()
	defer doc.mu.Unlock()
	return encodeStateAsUpdateV1Locked(doc, sv)
}

func encodeStateAsUpdateV1Locked(doc *Doc, sv StateVector) []byte {
	return withParked(doc, sv, encodeV1Locked(doc, sv, buildDeleteSet(doc.store)), encodeStructStoreV1, MergeUpdatesV1)
}

// ApplyOptions tunes one remote apply. The zero value applies as ApplyUpdateV1
// and ApplyUpdateV2 do.
type ApplyOptions struct {
	// MaxIntegrateScan, when positive, bounds the items all of the apply's
	// conflict scans may pass, since an item with an early left origin and no
	// right origin scans to the list's end. Past it the apply stops with
	// ErrIntegrateScanBudget, keeping what it integrated; a parked-queue drain
	// past it parks the rest and the apply succeeds. Set it well above what an
	// honest update scans: an item whose own scan passes it is refused on
	// every send until an apply with no bound delivers it. An apply with no
	// bound drains parked items with no bound either.
	MaxIntegrateScan int
}

// ApplyUpdateV1 decodes and integrates a V1 binary update into doc.
// When it changes formatted text, a local transaction with a nil origin may
// follow it, once its observers have fired, to clean up the format markers it
// left redundant, as in Yjs, with its own update and observer callbacks,
// unless doc has WithFormatCleanup(false).
func ApplyUpdateV1(doc *Doc, update []byte, origin any) error {
	var applyErr error
	doc.Transact(func(txn *Transaction) {
		txn.Local = false // Yjs readUpdate: transact(..., local=false)
		applyErr = applyV1Txn(txn, update)
	}, origin)
	return applyErr
}

// ApplyUpdateV1Landed is ApplyUpdateV1 that, when the apply fails partway, also
// returns landed, a V1 update of exactly what this call left in doc (nil if
// nothing): what it integrated and the structs and deletions it parked, for a
// caller that must forward it, so a peer parks what doc parks.
func ApplyUpdateV1Landed(doc *Doc, update []byte, origin any) (landed []byte, err error) {
	landed, _, err = ApplyUpdateV1Held(doc, update, origin)
	return landed, err
}

// ApplyUpdateV1Held is ApplyUpdateV1Landed that also reports whether doc
// already held all of update, so the apply changed and parked nothing and a
// peer that holds the same document needs none of it. It decides under the
// lock the apply holds, so a concurrent apply cannot change the answer.
func ApplyUpdateV1Held(doc *Doc, update []byte, origin any) (landed []byte, held bool, err error) {
	return ApplyUpdateV1With(doc, update, origin, ApplyOptions{})
}

// ApplyUpdateV1With is ApplyUpdateV1Held with opts.
func ApplyUpdateV1With(doc *Doc, update []byte, origin any, opts ApplyOptions) (landed []byte, held bool, err error) {
	var failed *[]byte
	doc.Transact(func(txn *Transaction) {
		txn.Local = false // Yjs readUpdate: transact(..., local=false)
		txn.boundScans(opts.MaxIntegrateScan)
		if err = applyV1Txn(txn, update); err != nil {
			// Encoded at commit, after the GC, as OnUpdate's update is. Only a
			// failed apply allocates the slot, so a successful one stays free.
			failed = new([]byte)
			txn.landed = failed
		} else if !txn.changesDoc() {
			// An apply that changed nothing either held all of update or parked part of it.
			if ends, ds, decodeErr := scanStructEndsV1(update); decodeErr == nil {
				held = storeContains(txn.doc.store, ends, ds)
			}
		}
	}, origin)
	if failed != nil {
		landed = *failed
	}
	return landed, held, err
}

// AppliedUpdate is what ApplyUpdateV1Seq reports about one apply.
type AppliedUpdate struct {
	// Landed is what a failed apply left in the document, as
	// ApplyUpdateV1Landed reports it; nil when the apply succeeded.
	Landed []byte
	// Held is true when the document already held all of the update, so the
	// apply changed and parked nothing.
	Held bool
	// Parked is true when, after the apply, the document does not hold all of
	// the update: some of its structs or deletions wait for a missing
	// predecessor (see PendingStats).
	Parked bool
	// Seq is the sequence number (see OnCommit) of the apply's commit when it
	// changed the document, and otherwise of the document's last commit. Once
	// every commit numbered up to Seq has been stored, the stored updates hold
	// everything of the update the document integrated, including content an
	// earlier commit brought whose observers have not run yet.
	Seq uint64
}

// ApplyUpdateV1Seq is ApplyUpdateV1With that also reports whether anything of
// update is left parked and which commit number covers what it integrated, all
// decided under the lock the apply holds, so a concurrent apply cannot change
// the answer. A persistence layer that stores a document's updates in commit
// order can tell from Seq when an update is stored. Parked costs nothing when
// the document holds nothing parked; otherwise update is decoded once more.
func ApplyUpdateV1Seq(doc *Doc, update []byte, origin any, opts ApplyOptions) (res AppliedUpdate, err error) {
	var failed *[]byte
	doc.Transact(func(txn *Transaction) {
		txn.Local = false
		txn.boundScans(opts.MaxIntegrateScan)
		txn.seqOut = &res.Seq
		if err = applyV1Txn(txn, update); err != nil {
			failed = new([]byte)
			txn.landed = failed
			return
		}
		store := txn.doc.store
		changed := txn.changesDoc()
		if changed && store.pending == nil && len(store.pendingDs.clients) == 0 {
			return // nothing is parked in the document, so nothing of update is
		}
		ends, ds, decodeErr := scanStructEndsV1(update)
		if decodeErr != nil {
			// update applied, so it decodes; should it not, it is not shown held.
			res.Parked = true
			return
		}
		contains := storeContains(store, ends, ds)
		res.Held = !changed && contains
		res.Parked = !contains
	}, origin)
	if failed != nil {
		res.Landed = *failed
	}
	return res, err
}

// DocContainsUpdateV1Seq is DocContainsUpdateV1 that also returns the sequence
// number of the document's last commit (see OnCommit), read under the same
// lock: when held is true, the commits numbered up to seq hold the update.
func DocContainsUpdateV1Seq(doc *Doc, update []byte) (held bool, seq uint64, err error) {
	ends, ds, err := scanStructEndsV1(update)
	if err != nil {
		return false, 0, err
	}
	doc.mu.RLock()
	defer doc.mu.RUnlock()
	return storeContains(doc.store, ends, ds), doc.commitSeq, nil
}

// encodeTxnV1Locked encodes the structs txn has added to the store so far, the
// deletions it has made and the structs and deletions it parked, or returns nil
// when there are none. Each client's new structs are found by binary search
// from txn.beforeState, so the cost is proportional to the clients in the
// store plus what txn added and parked. A client's parked structs sit among its
// added ones by clock, whole, past a skip where the store has a gap, so a
// reader parks each as the store did. Called with the document lock held.
func encodeTxnV1Locked(txn *Transaction) []byte {
	store := txn.doc.store
	perClient := make(map[ClientID][]*Item)
	for client, items := range store.clients {
		from := txn.beforeState.Clock(client)
		i := sort.Search(len(items), func(i int) bool {
			return items[i].ID.Clock+uint64(items[i].Content.Len()) > from
		})
		if i < len(items) {
			perClient[client] = items[i:]
		}
	}
	parked := make(map[ClientID][]*Item)
	if len(txn.parkedItems) > 0 && store.pending != nil {
		// Only the structs still parked: one that a drain integrated before a
		// later failure is already among the added structs.
		pending := make(map[*Item]struct{}, len(store.pending.items))
		for _, it := range store.pending.items {
			pending[it] = struct{}{}
		}
		for _, it := range txn.parkedItems {
			if _, ok := pending[it]; ok {
				parked[it.ID.Client] = append(parked[it.ID.Client], it)
			}
		}
	}
	sv, svCopied := txn.beforeState, false
	ds := cloneDeleteSet(txn.deleteSet)
	for client, items := range parked {
		slices.SortFunc(items, func(a, b *Item) int { return cmp.Compare(a.ID.Clock, b.ID.Clock) })
		perClient[client] = mergeByClock(perClient[client], items)
		if first := items[0].ID.Clock; first < sv.Clock(client) {
			// A parked struct that starts below what the reader holds is sent
			// whole, as the store parked it, not cut at the reader's clock.
			if !svCopied {
				sv, svCopied = maps.Clone(txn.beforeState), true
			}
			sv[client] = first
		}
	}
	// The delete ranges this apply parked travel too: a drain that fails
	// after the delete set parked them leaves them parked in doc.
	for _, parked := range txn.parkedDeletes {
		ds.Merge(parked)
	}
	if len(perClient) == 0 && len(ds.clients) == 0 {
		return nil
	}
	return encodeStructStoreV1(perClient, ds, sv)
}

// mergeByClock merges two clock-ordered struct slices into a new one, a's
// struct first where both start at the same clock.
func mergeByClock(a, b []*Item) []*Item {
	out := make([]*Item, 0, len(a)+len(b))
	for len(a) > 0 && len(b) > 0 {
		if b[0].ID.Clock < a[0].ID.Clock {
			out, b = append(out, b[0]), b[1:]
		} else {
			out, a = append(out, a[0]), a[1:]
		}
	}
	return append(append(out, a...), b...)
}

// EncodeStateAsUpdateV2 encodes the document state using the Yjs V2
// column-oriented binary format.  The output is interoperable with
// Y.applyUpdateV2 / Y.encodeStateAsUpdateV2 from the yjs npm package.
func EncodeStateAsUpdateV2(doc *Doc, sv StateVector) []byte {
	doc.mu.Lock()
	defer doc.mu.Unlock()
	return withParked(doc, sv, encodeV2Locked(doc, sv), encodeStructStoreV2, MergeUpdatesV2)
}

// withParked merges structs and deletions still parked on a missing
// dependency into an encoded state, as Yjs encodeStateAsUpdate does with
// pendingStructs and pendingDs; a snapshot that dropped them would lose them
// once the filler arrives. Kept out of encodeV1Locked so OnUpdate payloads
// stay transaction-only, as in Yjs. The state goes first, so where a parked
// struct names clocks doc holds, the merge keeps doc's own structs. A document
// whose parked content is out of its state (SetParkedOutOfState) merges none.
func withParked(doc *Doc, sv StateVector, state []byte,
	encode func(map[ClientID][]*Item, DeleteSet, StateVector) []byte,
	merge func(...[]byte) ([]byte, error)) []byte {
	s := doc.store
	if s.parkedOutOfState || s.pending == nil && len(s.pendingDs.clients) == 0 {
		return state
	}
	updates := [][]byte{state}
	if s.pending != nil {
		// One update per item: parked items may overlap, and merge dedups.
		for _, it := range s.pending.items {
			updates = append(updates, encode(map[ClientID][]*Item{it.ID.Client: {it}}, newDeleteSet(), sv))
		}
	}
	if len(s.pendingDs.clients) > 0 {
		updates = append(updates, encode(nil, s.pendingDs, sv))
	}
	merged, err := merge(updates...)
	if err != nil {
		return state
	}
	return merged
}

// ApplyUpdateV2 decodes and integrates a Yjs V2 binary update into doc.
// When it changes formatted text, a local transaction with a nil origin may
// follow it, once its observers have fired, to clean up the format markers it
// left redundant, as in Yjs, with its own update and observer callbacks,
// unless doc has WithFormatCleanup(false).
func ApplyUpdateV2(doc *Doc, update []byte, origin any) error {
	return ApplyUpdateV2With(doc, update, origin, ApplyOptions{})
}

// ApplyUpdateV2With is ApplyUpdateV2 with opts.
func ApplyUpdateV2With(doc *Doc, update []byte, origin any, opts ApplyOptions) error {
	var applyErr error
	doc.Transact(func(txn *Transaction) {
		txn.Local = false // Yjs readUpdate: transact(..., local=false)
		txn.boundScans(opts.MaxIntegrateScan)
		applyErr = applyV2Txn(txn, update)
	}, origin)
	return applyErr
}

// UpdateV1ToV2 converts a V1 update payload to real Yjs V2 format. It works at
// the struct level, like MergeUpdatesV1, so an incremental or delete-only
// update converts intact (integrating into a scratch doc parked such updates
// and emitted an empty one; yjs convertUpdateFormatV1ToV2 parity).
func UpdateV1ToV2(v1 []byte) ([]byte, error) {
	perClient, ds, err := buildMergeStore([][]byte{v1}, decodeStructsV1)
	if err != nil {
		return nil, err
	}
	return encodeStructStoreV2(perClient, ds, StateVector{}), nil
}

// UpdateV2ToV1 converts a real Yjs V2 update to V1 format, at the struct level
// (see UpdateV1ToV2).
func UpdateV2ToV1(v2 []byte) ([]byte, error) {
	perClient, ds, err := buildMergeStore([][]byte{v2}, decodeStructsV2)
	if err != nil {
		return nil, err
	}
	return encodeStructStoreV1(perClient, ds, StateVector{}), nil
}

// MergeUpdatesV1 and DiffUpdateV1 live in merge.go — they operate at the struct
// level (preserving non-integrable structs) rather than integrate-then-reencode.

// EncodeStateVectorV1 serialises the document's state vector as a compact
// binary blob (VarUint count, then client/clock pairs).
func EncodeStateVectorV1(doc *Doc) []byte {
	doc.mu.Lock()
	defer doc.mu.Unlock()
	sv := doc.store.StateVector()
	clients := clientsSorted(sv)
	return encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(uint64(len(clients)))
		for _, c := range clients {
			enc.WriteVarUint(uint64(c))
			enc.WriteVarUint(sv[c])
		}
	})
}

// DecodeStateVectorV1 parses a blob produced by EncodeStateVectorV1.
func DecodeStateVectorV1(data []byte) (StateVector, error) {
	dec := encoding.NewDecoder(data)
	n, err := dec.ReadVarUint()
	if err != nil {
		return nil, wrapUpdateErr(err)
	}
	// Each entry requires at least 2 bytes (client varuint + clock varuint).
	// Guard against a crafted count that would cause a multi-GB map allocation.
	if n > uint64(len(data)/2) {
		return nil, ErrInvalidUpdate
	}
	sv := make(StateVector, min(n, minItemLimit))
	for i := uint64(0); i < n; i++ {
		c, err := dec.ReadVarUint()
		if err != nil {
			return nil, wrapUpdateErr(err)
		}
		clock, err := dec.ReadVarUint()
		if err != nil {
			return nil, wrapUpdateErr(err)
		}
		sv[ClientID(c)] = clock
	}
	return sv, nil
}

// ── V1 encoding ───────────────────────────────────────────────────────────────

// encodeV1Locked encodes the structs of doc newer than sv, and ds, as a V1
// update. Called with the document lock held.
func encodeV1Locked(doc *Doc, sv StateVector, ds DeleteSet) []byte {
	type clientGroup struct {
		client     ClientID
		items      []*Item
		startClock uint64
	}

	var groups []clientGroup
	for client, items := range doc.store.clients {
		svClock := sv.Clock(client)
		// A client's items are clock-sorted and disjoint, so the ones the peer
		// lacks are a suffix, found by binary search as Yjs writeStructs does.
		relevant := items[sort.Search(len(items), func(i int) bool {
			return items[i].ID.Clock+uint64(items[i].Content.Len()) > svClock
		}):]
		if len(relevant) > 0 {
			groups = append(groups, clientGroup{client, relevant, svClock})
		}
	}
	// Yjs writes clients in descending order.
	sort.Slice(groups, func(i, j int) bool { return groups[i].client > groups[j].client })

	return encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(uint64(len(groups)))
		for _, g := range groups {
			enc.WriteVarUint(uint64(len(g.items)))
			enc.WriteVarUint(uint64(g.client))
			enc.WriteVarUint(g.startClock)
			for i, item := range g.items {
				offset := 0
				if i == 0 && g.startClock > item.ID.Clock {
					offset = int(g.startClock - item.ID.Clock)
				}
				encodeItem(enc, item, offset)
			}
		}
		encodeDeleteSet(enc, ds)
	})
}

// isGCOrphan reports whether item is a GC struct: no parent, origins or parent
// ID. An item whose parent is only unresolved keeps an origin or parent ID.
func (item *Item) isGCOrphan() bool {
	return item.Parent == nil && item.Origin == nil && item.OriginRight == nil && item.parentID == nil
}

// markGCOrphan turns item into the GC struct Yjs makes when its parent cannot
// be resolved, a neighbour is a GC struct, or its nested type is collected:
// deleted, length-only content, and no parent, origins, neighbours or redo
// link. It then encodes as a GC struct, and nothing can resolve a parent
// through it, so children that arrive later are orphaned too instead of
// integrating into a detached type. Without neighbour links, a GC struct that
// RunGC merges away is not kept in memory by the struct that absorbs it.
func (item *Item) markGCOrphan() {
	if _, ok := item.Content.(*ContentDeleted); !ok {
		item.Content = NewContentDeleted(item.Content.Len())
	}
	item.dropGCLinks()
}

// dropGCLinks makes item deleted and clears what a GC struct does not have:
// its parent, parent ID, origins, neighbours and redo link.
func (item *Item) dropGCLinks() {
	item.Deleted = true
	item.Parent = nil
	item.ParentSub = nil
	item.parentID = nil
	item.Origin = nil
	item.OriginRight = nil
	item.Left = nil
	item.Right = nil
	item.redone = nil
}

func encodeItem(enc *encoding.Encoder, item *Item, offset int) {
	// Orphaned items (no parent) came from GC wire format where the parent
	// type name is lost. Encode them as GC structs so receivers get valid
	// clock accounting instead of corrupt data.
	//
	// Require no origins too: a struct-level-decoded item (MergeUpdatesV1 /
	// DiffUpdateV1) that infers its parent from an origin legitimately has a nil
	// Parent but a valid Origin/OriginRight — it must be encoded as a normal item
	// (origin + content, no parent info), NOT as a GC placeholder, or its content
	// would be lost. Parent info is only written in the no-origin branch below,
	// so an origin-bearing item never dereferences item.Parent. (#125)
	//
	// Also exclude items carrying a deferred parent-by-ID: they have a nil Parent
	// (not yet integrated) but a known container ID in parentID, and must be
	// encoded as a normal item so the no-origin branch below can re-emit the
	// explicit parent-by-ID. Treating them as GC orphans here dropped their
	// content and parent link (silent data loss on merge). (#140)
	if item.Parent == nil && item.Origin == nil && item.OriginRight == nil && item.parentID == nil {
		length := item.Content.Len()
		if offset > 0 {
			length -= offset
		}
		enc.WriteUint8(0) // GC struct info byte
		enc.WriteVarUint(uint64(length))
		return
	}

	var tag byte
	switch item.Content.(type) {
	case *ContentDeleted:
		tag = wireDeleted
	case *ContentJSON:
		tag = wireJSON
	case *ContentBinary:
		tag = wireBinary
	case *ContentString:
		tag = wireString
	case *ContentEmbed:
		tag = wireEmbed
	case *ContentFormat:
		tag = wireFormat
	case *ContentType:
		tag = wireType
	case *ContentAny:
		tag = wireAny
	case *ContentDoc:
		tag = wireDoc
	case *ContentMove:
		tag = wireMove
	default:
		tag = wireAny
	}

	// Effective origins for this encoded slice.
	var origin, originRight *ID
	if offset > 0 {
		oc := item.ID.Clock + uint64(offset) - 1
		origin = &ID{Client: item.ID.Client, Clock: oc}
		originRight = item.OriginRight
	} else {
		origin = item.Origin
		originRight = item.OriginRight
	}

	info := tag
	if origin != nil {
		info |= flagHasOrigin
	}
	if originRight != nil {
		info |= flagHasRightOrigin
	}
	if item.ParentSub != nil {
		info |= flagHasParentSub
	}
	enc.WriteUint8(info)

	if origin != nil {
		enc.WriteVarUint(uint64(origin.Client))
		enc.WriteVarUint(origin.Clock)
	}
	if originRight != nil {
		enc.WriteVarUint(uint64(originRight.Client))
		enc.WriteVarUint(originRight.Clock)
	}

	// Parent info + parentSub — only when neither origin is present. This
	// mirrors Yjs's Item.write exactly: the BIT6 "hasParentSub" flag is set
	// in the info byte whenever ParentSub is present (see above), but the
	// parentSub STRING is written only inside the no-origin block. When an
	// origin IS present the receiver inherits parentSub from the left/origin
	// item at integration time, so writing it here would put bytes on the
	// wire that a conformant (Yjs) decoder does not expect. (#YMap-wire)
	if origin == nil && originRight == nil {
		if item.Parent != nil && item.Parent.item != nil {
			// Nested type: identify by container item's ID.
			enc.WriteUint8(0)
			enc.WriteVarUint(uint64(item.Parent.item.ID.Client))
			enc.WriteVarUint(item.Parent.item.ID.Clock)
		} else if item.parentID != nil {
			// Deferred parent-by-ID: this item was decoded but not yet
			// integrated (its container is in a later client group), so Parent
			// is still nil while parentID holds the container's ID. Re-emit the
			// explicit parent-by-ID so the receiver can defer and resolve it too.
			enc.WriteUint8(0)
			enc.WriteVarUint(uint64(item.parentID.Client))
			enc.WriteVarUint(item.parentID.Clock)
		} else {
			// Root named type; an item with no parent is a GC struct, written above.
			enc.WriteUint8(1)
			enc.WriteVarString(item.Parent.name)
		}

		if item.ParentSub != nil {
			enc.WriteVarString(*item.ParentSub)
		}
	}

	encodeContent(enc, item.Content, offset)
}

func encodeContent(enc *encoding.Encoder, c Content, offset int) {
	switch ct := c.(type) {
	case *ContentDeleted:
		enc.WriteVarUint(uint64(ct.length - offset))
	case *ContentJSON:
		vals := ct.Vals[offset:]
		enc.WriteVarUint(uint64(len(vals)))
		for _, v := range vals {
			// Yjs writes JSON text per value in V1 too, not lib0 Any.
			enc.WriteVarString(fmtValToJSON(v))
		}
	case *ContentBinary:
		enc.WriteVarBytes(ct.Data)
	case *ContentString:
		// Emit only the tail from `offset`. splitUTF16 emits a leading U+FFFD
		// when offset bisects a surrogate pair, matching Yjs's mid-surrogate slice.
		_, tail := splitUTF16(ct.Str, offset)
		enc.WriteVarString(tail)
	case *ContentEmbed:
		// Yjs V1 encodes the embed via writeJSON = writeVarString(JSON.stringify).
		// (V2 uses writeAny — see encodeContentV2.) Using WriteAny here put a
		// lib0-tagged value on the wire that genuine Yjs decodes as a JSON
		// string → failure. (#wire-conformance)
		enc.WriteVarString(fmtValToJSON(ct.Val))
	case *ContentFormat:
		enc.WriteVarString(ct.Key)
		enc.WriteVarString(fmtValToJSON(ct.Val))
	case *ContentType:
		tc, name := typeClassOf(ct)
		enc.WriteUint8(tc)
		if typeRefHasName(tc) {
			enc.WriteVarString(name)
		}
	case *ContentAny:
		vals := ct.Vals[offset:]
		enc.WriteVarUint(uint64(len(vals)))
		for _, v := range vals {
			enc.WriteAny(v)
		}
	case *ContentDoc:
		guid := ""
		if ct.Doc != nil {
			guid = ct.Doc.GUID()
		}
		enc.WriteVarString(guid)
		writeSubdocOpts(enc, ct.Doc)
	case *ContentMove:
		enc.WriteVarUint(uint64(ct.Target.Client))
		enc.WriteVarUint(ct.Target.Clock)
		enc.WriteVarUint(uint64(ct.TargetLen))
	}
}

func typeClassOf(ct *ContentType) (byte, string) {
	if ct.Type == nil || ct.Type.owner == nil {
		return 0, ""
	}
	switch v := ct.Type.owner.(type) {
	case *YArray:
		return 0, ""
	case *YMap:
		return 1, ""
	case *YText:
		return 2, ""
	case *YXmlElement:
		return 3, v.NodeName
	case *YXmlFragment:
		return 4, ""
	case *yxmlHook:
		return 5, v.hookName
	case *YXmlText:
		return 6, ""
	default:
		return 0, ""
	}
}

// typeRefHasName reports whether a type ref is followed by a name: the node
// name of a YXmlElement or the hook name of a YXmlHook.
func typeRefHasName(ref byte) bool { return ref == 3 || ref == 5 }

// A client's items are sorted by clock and do not overlap, so extending the
// last range with each adjacent deleted item gives sorted, compacted ranges
// in one pass, as Yjs's createDeleteSetFromStructStore does.
func buildDeleteSet(store *StructStore) DeleteSet {
	ds := newDeleteSet()
	for client, items := range store.clients {
		var ranges []DeleteRange
		for _, item := range items {
			if !item.Deleted {
				continue
			}
			if last := len(ranges) - 1; last >= 0 && ranges[last].Clock+ranges[last].Len == item.ID.Clock {
				ranges[last].Len += uint64(item.Content.Len())
			} else {
				ranges = append(ranges, DeleteRange{Clock: item.ID.Clock, Len: uint64(item.Content.Len())})
			}
		}
		if len(ranges) > 0 {
			ds.clients[client] = ranges
		}
	}
	return ds
}

func encodeDeleteSet(enc *encoding.Encoder, ds DeleteSet) {
	clients := make([]ClientID, 0, len(ds.clients))
	for c := range ds.clients {
		clients = append(clients, c)
	}
	// Yjs writes delete set clients in descending order, and applies a delete
	// set in its encoded order.
	slices.SortFunc(clients, func(a, b ClientID) int { return cmp.Compare(b, a) })
	enc.WriteVarUint(uint64(len(clients)))
	for _, c := range clients {
		ranges := ds.clients[c]
		enc.WriteVarUint(uint64(c))
		enc.WriteVarUint(uint64(len(ranges)))
		for _, r := range ranges {
			enc.WriteVarUint(r.Clock)
			enc.WriteVarUint(r.Len)
		}
	}
}

// ── V1 decoding ───────────────────────────────────────────────────────────────

func applyV1Txn(txn *Transaction, update []byte) (retErr error) {
	// Recover from panics emitted by Content.Splice on non-splittable types
	// (ContentBinary, ContentEmbed, ContentFormat, ContentType, ContentDoc).
	// A malicious update can encode such a type with a clock offset that forces
	// a split; without recovery the server would crash instead of returning an error.
	applying := false
	defer func() {
		if r := recover(); r != nil {
			retErr = recoveredApplyErr(r)
		}
		if applying {
			retErr = drainAfterApply(txn, retErr)
		}
		// A failed apply that left the store as it was must tell no observer.
		txn.refused = retErr != nil && !txn.changedStore()
	}()

	dec := encoding.NewDecoder(update)

	// Snapshot state vector before applying anything (used for skip/offset logic).
	sv := txn.doc.store.StateVector()

	numClients, err := dec.ReadVarUint()
	if err != nil {
		return wrapUpdateErr(err)
	}
	if numClients > uint64(len(update)/2) {
		return ErrInvalidUpdate
	}
	// The pending cap refuses an update before the apply changes anything, for
	// its items (checkBeforeApply) or its delete ranges (checkParkedDeletes),
	// both reading the update through the apply's one budget.
	budget := newPendingBudget(txn.doc, sv, update, false)
	if numClients > 1 {
		// A later malformed group must not leave earlier, superseded groups
		// applied; the walk also counts the structs, bounding the cap check.
		if err := budget.knowSuperseded(); err != nil {
			return wrapUpdateErr(err)
		}
	} else {
		budget.setSuperseded(nil)
	}
	if err := budget.checkBeforeApply(len(update)); err != nil {
		return err
	}
	if err := checkParkedDeletes(txn.doc, &budget); err != nil {
		return err
	}

	// 1. Decode every struct, then integrate. Items whose dependency may come
	//    later in this update are returned for the retry pass.
	var buf [8]*Item // a keystroke's structs need no allocation
	items, err := decodeItems(txn.doc, dec, sv, numClients, budget.superseded, itemLimit(len(update)), buf[:0])
	if err != nil {
		return wrapUpdateErr(err)
	}
	applying = true
	withinUpdatePending := integrateDecoded(txn, items, sv)

	// 2. Within-update retry pass: items whose parents arrived later in this update.
	if err := resolveWithinUpdatePending(txn, withinUpdatePending); err != nil {
		return err
	}

	ds, err := decodeDeleteSet(dec)
	return applyDecodedDeleteSet(txn, ds, err)
}

// drainAfterApply drains the pending queue last in every apply that began to
// integrate, so one that fails partway drains on what it kept, as a peer
// applying its update does; a drain panic is its error only when err is nil.
func drainAfterApply(txn *Transaction, err error) (retErr error) {
	retErr = err
	defer func() {
		if r := recover(); r != nil && retErr == nil {
			retErr = fmt.Errorf("%w: panic during item integration: %v", ErrInvalidUpdate, r)
		}
	}()
	drainParked(txn, drainPending)
	return retErr
}

// decodeItems appends to items the structs of a V1 update that reach past sv,
// in wire order, without changing the document: as in Yjs, a struct that does
// not decode refuses the update before any of it integrates. Groups that a
// later group for the same client supersedes are decoded and dropped.
// numClients is the count parsed from the header, and limit the update's
// itemLimit.
func decodeItems(doc *Doc, dec *encoding.Decoder, sv StateVector, numClients uint64, superseded groupSet, limit uint64, items []*Item) ([]*Item, error) {
	totalStructs := uint64(0)
	for i := uint64(0); i < numClients; i++ {
		numStructs, err := dec.ReadVarUint()
		if err != nil {
			return nil, err
		}
		totalStructs += numStructs
		if totalStructs > limit {
			return nil, ErrInvalidUpdate
		}
		start, err := readID(dec)
		if err != nil {
			return nil, err
		}
		client, clock := start.Client, start.Clock
		held, drop := sv.Clock(client), superseded.has(i)
		for j := uint64(0); j < numStructs; j++ {
			item, err := decodeItem(dec, doc, client, clock)
			if err != nil {
				return nil, err
			}
			if err := checkTypeRef(item.Content); err != nil {
				return nil, err
			}
			// Every struct is bounded, a replaced group's too, so apply refuses
			// what the merge decoders refuse.
			if clock, err = structEnd(clock, structLen(item.Content)); err != nil {
				return nil, err
			}
			// A Skip marks clocks the sender withheld. It is not stored, so the
			// items after it are gapped and park until the range arrives.
			if _, isSkip := item.Content.(*contentSkip); !drop && !isSkip && clock > held {
				items = append(items, item)
			}
		}
	}
	return items, nil
}

// checkTypeRef refuses a shared type Yjs has no type ref for, which a Yjs peer
// cannot read. Only an apply checks it: merging a stored update that holds one
// still works, and writes the type as an array.
func checkTypeRef(c Content) error {
	if ct, ok := c.(*ContentType); ok {
		if _, unknown := ct.Type.owner.(*rawType); unknown {
			return errUnknownTypeRef
		}
	}
	return nil
}

var errUnknownTypeRef = errors.New("unknown type ref")

// integrateDecoded integrates an update's decoded structs, each client's in one
// run, in wire order on a store at sv. It returns those that must wait: past a
// gap, or for a parent or right origin that is not in the store yet.
func integrateDecoded(txn *Transaction, items []*Item, sv StateVector) (pending []*Item) {
	store := txn.doc.store
	var client ClientID
	var existingEnd uint64
	for i, item := range items {
		if i == 0 || item.ID.Client != client {
			client = item.ID.Client
			existingEnd = sv.Clock(client)
		}
		clock, itemEnd := item.ID.Clock, item.ID.Clock+uint64(item.Content.Len())

		// A predecessor may be deferred until a later client group in this
		// same message. Resolve the bounded update before charging items to
		// the cross-update pending limit.
		if clock > existingEnd {
			pending = append(pending, item)
			continue
		}
		if itemEnd <= existingEnd { // a struct of no length
			continue
		}
		offset := int(existingEnd - clock) // the part the store already holds

		if item.Parent == nil {
			resolveDecodedParent(store, item)
		}

		// GC structs have no parent: they go straight to the store.
		if item.Parent == nil && item.Deleted {
			appendTrimmed(store, item, existingEnd)
			// A deferred move whose target is in this GC struct stops waiting.
			store.resolvePendingMoves(txn, client)
			existingEnd = itemEnd
			continue
		}

		if item.Parent == nil {
			pending = append(pending, item)
			continue
		}

		// A right origin that is not in the store yet blocks the item, as in
		// Yjs getMissing. A root parent resolves by name, so the check above
		// does not catch it. At an offset the item overlaps one the store
		// holds, whose origins are there.
		if offset == 0 && item.OriginRight != nil &&
			item.OriginRight.Clock >= store.NextClock(item.OriginRight.Client) {
			pending = append(pending, item)
			continue
		}

		// integrate starts its scan from Left, which a remote item only names.
		if offset == 0 && item.Origin != nil {
			item.Left = store.getItemCleanEnd(txn, item.Origin.Client, item.Origin.Clock)
		}
		item.integrate(txn, offset)
		existingEnd = itemEnd
	}
	return pending
}

// resolveDecodedParent sets the parent the decoder could not find because the
// struct that gives it comes earlier in the same update.
func resolveDecodedParent(store *StructStore, item *Item) {
	if item.parentID != nil {
		if container := store.Find(*item.parentID); container != nil {
			if ct, ok := container.Content.(*ContentType); ok {
				item.Parent, item.parentID = ct.Type, nil
			}
		}
		return
	}
	inheritParent(store, item)
}

// inheritParent gives item the parent and key of its origin, or without one of
// its right origin. A keyed item written over the same key carries no key of
// its own on the wire, and without it would be lost from the map.
func inheritParent(store *StructStore, item *Item) {
	from := item.Origin
	if from == nil {
		from = item.OriginRight
	}
	if from == nil {
		return
	}
	if it := store.Find(*from); it != nil {
		item.Parent = it.Parent
		if item.ParentSub == nil {
			item.ParentSub = it.ParentSub
		}
	}
}

// resolveWithinUpdatePending retries items deferred during decoding until
// no more dependencies resolve. tryIntegrate also stores genuine GC orphans
// without attaching them to a root, and respects same-client clock gaps.
// Survivors are parked in store.pending within the cross-update limit.
// Preflight bounds unresolved items before decoding an oversized blocked tail;
// integration retries deferred items until no further progress is possible.
// Returns ErrInvalidUpdate (wrapped) if the pending queue cap is exceeded.
func resolveWithinUpdatePending(txn *Transaction, pending []*Item) error {
	if len(pending) >= pendingScheduleThreshold {
		before := len(pending)
		pending = retryWithinUpdatePending(txn, pending)
		if len(pending) == before {
			return parkWithinUpdatePending(txn, pending)
		}
	}
	if len(pending) >= pendingScheduleThreshold {
		pending = resolvePendingDependencies(txn, pending)
	}
	if len(pending) >= pendingScheduleThreshold {
		pending = resolvePendingWaiters(txn, pending)
	}
	for len(pending) > 0 {
		remaining := retryWithinUpdatePending(txn, pending)
		if len(remaining) == len(pending) {
			return parkWithinUpdatePending(txn, remaining)
		}
		pending = remaining
	}
	return nil
}

// drainPending runs the doc-level pending drain. It first retries any
// previously-parked delete-set entries (pendingDs), then loops over
// store.pending as long as progress is being made, integrating items and
// re-parking those still blocked. A panic-safety closure re-parks any
// unprocessed items back into store.pending before re-raising, so
// drainAfterApply can convert the panic to an error.
// Also retries pendingDs after each successful integration pass.
func drainPending(txn *Transaction) {
	// pendingDs may be drainable even if pending items aren't — integrated
	// items from this update might be targets of previously-parked deletes.
	if len(txn.doc.store.pendingDs.clients) > 0 {
		retryPendingDs(txn)
	}

	// Drain pending items whose dependencies have been satisfied by
	// this update. Inline rather than recursive (Go's sync.Mutex is not
	// reentrant; the apply is already under d.mu via doc.Transact).
	//
	// Loop until no progress to handle chained dependencies:
	//   A arriving satisfies B; B (now integrated) satisfies C; etc.
	//
	// Matches yrs' apply_update retry gate and Yjs JS's readUpdateV2
	// recursion, but executed inline so everything integrated during
	// this call surfaces in a single OnUpdate notification.
	for txn.drainable() {
		items := txn.doc.store.pending.items
		txn.doc.store.pending = nil

		// Process items with panic-safety: if tryIntegrate panics, re-park
		// every item not yet integrated so a subsequent ApplyUpdate can retry
		// them. drainAfterApply then converts the panic to an error for the
		// caller.
		done := make([]bool, len(items))
		func() {
			defer func() {
				if r := recover(); r != nil {
					if restore, missing := unresolvedPending(txn.doc.store, items, done); len(restore) > 0 {
						txn.doc.store.pending = &pendingUpdate{items: restore, missing: missing}
					}
					panic(r) // re-raise for outer recover
				}
			}()
			integratePending(txn, items, done)
		}()
		stillPending, stillMissing := unresolvedPending(txn.doc.store, items, done)
		progressed := len(stillPending) < len(items)

		if len(stillPending) > 0 {
			txn.doc.store.pending = &pendingUpdate{items: stillPending, missing: stillMissing}
		}
		// Retry pendingDs — freshly-integrated items may now be targets
		// of previously-parked delete entries.
		if progressed && len(txn.doc.store.pendingDs.clients) > 0 {
			retryPendingDs(txn)
		}
		if !progressed {
			// No progress this pass — infinite-loop guard. Items remain parked.
			break
		}
	}
}

// unresolvedPending returns the items not marked done, in queue order, with
// the clocks that must advance before retrying them.
func unresolvedPending(store *StructStore, items []*Item, done []bool) ([]*Item, StateVector) {
	var remaining []*Item
	missing := make(StateVector)
	for i, item := range items {
		if done[i] {
			continue
		}
		remaining = append(remaining, item)
		if client, parkedAt, isFuture := itemFutureDep(item, store); isFuture {
			mergePendingMissing(missing, client, parkedAt)
		} else if item.ID.Clock > store.NextClock(item.ID.Client) {
			// Same-client gap still blocks it.
			mergePendingMissing(missing, item.ID.Client, store.NextClock(item.ID.Client))
		}
	}
	return remaining, missing
}

// drainable reports whether txn's drain could integrate a parked item.
func (txn *Transaction) drainable() bool {
	s := txn.doc.store
	if s.pending == nil {
		return false
	}
	if s.scanUntried || len(s.scanBlocked) > 0 && (!txn.scanBounded || txn.scanLeft > s.scanBlockedMin || s.typesCollected != s.scanBlockedSeen) {
		return true
	}
	return s.retryable(s.pending.missing)
}

// drainParked runs drain and turns a trip of the bound into parked items,
// since the apply's sender did not send them; other panics propagate.
func drainParked(txn *Transaction, drain func(*Transaction)) {
	s := txn.doc.store
	defer func() {
		r := recover()
		if r != nil {
			trip, ok := r.(integrateScanBudgetExceeded)
			if !ok {
				panic(r)
			}
			if s.pending != nil {
				// Ready items the drain did not reach wait on scanUntried, not missing.
				missing := make(StateVector)
				for _, item := range s.pending.items {
					if client, parkedAt, future := itemFutureDep(item, s); future {
						mergePendingMissing(missing, client, parkedAt)
					} else if item.ID.Clock > s.NextClock(item.ID.Client) {
						mergePendingMissing(missing, item.ID.Client, s.NextClock(item.ID.Client))
					}
				}
				s.pending.missing = missing
				if s.scanBlocked == nil {
					s.scanBlocked = make(map[*Item]uint32)
				}
				s.scanBlocked[trip.item] = trip.left
			}
			if len(s.pendingDs.clients) > 0 {
				retryPendingDs(txn)
			}
		}
		s.scanUntried = r != nil && s.pending != nil
		s.refreshScanBlocked()
	}()
	drain(txn)
}

// recoveredApplyErr is the error an apply returns for a panic it recovered.
func recoveredApplyErr(r any) error {
	if _, ok := r.(integrateScanBudgetExceeded); ok {
		return ErrIntegrateScanBudget
	}
	return fmt.Errorf("%w: panic during item integration: %v", ErrInvalidUpdate, r)
}

func decodeItem(dec *encoding.Decoder, doc *Doc, client ClientID, clock uint64) (*Item, error) {
	info, err := dec.ReadUint8()
	if err != nil {
		return nil, err
	}
	tag := info & 0x1F

	// GC struct (tag 0): placeholder for garbage-collected content.
	// Yjs encodes these as {info=0, VarUint(length)} — no origins, parent,
	// or content fields. They fill clock gaps in the store.
	if tag == 0 {
		length, err := readDeletedLen(dec)
		if err != nil {
			return nil, err
		}
		return &Item{
			ID:      ID{Client: client, Clock: clock},
			Content: NewContentDeleted(length),
			Deleted: true,
		}, nil
	}

	// Skip struct (tag 10): clock-range placeholder the sender intentionally
	// omits. Wire format: {info, VarUint(length)}. Not stored in the document.
	if tag == 10 {
		length, err := dec.ReadVarUint()
		if err != nil {
			return nil, err
		}
		return &Item{
			ID:      ID{Client: client, Clock: clock},
			Content: &contentSkip{length: length},
		}, nil
	}

	hasOrigin := info&flagHasOrigin != 0
	hasRightOrigin := info&flagHasRightOrigin != 0
	hasParentSub := info&flagHasParentSub != 0

	var origin, originRight *ID

	if hasOrigin {
		id, err := readID(dec)
		if err != nil {
			return nil, err
		}
		origin = &id
	}

	if hasRightOrigin {
		id, err := readID(dec)
		if err != nil {
			return nil, err
		}
		originRight = &id
	}

	var parent *abstractType
	var parentSub *string
	var parentByID *ID // set when the parent is referenced by ID but not yet integrated

	if !hasOrigin && !hasRightOrigin {
		// Explicit parent info.
		parentInfo, err := dec.ReadUint8()
		if err != nil {
			return nil, err
		}
		if parentInfo == 1 {
			// Named root type.
			name, err := dec.ReadVarString()
			if err != nil {
				return nil, err
			}
			parent = doc.getOrCreateType(name)
		} else {
			// Nested type: referenced by container item's ID.
			pid, err := readID(dec)
			if err != nil {
				return nil, err
			}
			parentItem := doc.store.Find(pid)
			if parentItem == nil {
				// Container not integrated yet. EncodeStateAsUpdate writes groups
				// descending by client, so a higher-clientID item written into a
				// lower-clientID peer's nested type decodes before its parent.
				// Defer instead of hard-failing (Yjs pendingStructs parity,
				// review finding C-3): record the parent ID and let integration
				// resolve it once the container arrives.
				parentByID = &pid
			} else if ct, ok := parentItem.Content.(*ContentType); ok {
				parent = ct.Type
			} else {
				// Parent resolves to a tombstoned/GC'd container (its ContentType
				// was replaced by a ContentDeleted placeholder). Treat it as a
				// deferred/orphan reference rather than hard-failing: the item
				// ends up with no parent and drops from the visible tree, matching
				// Yjs's parent=nil handling. Aborting the whole update here would
				// discard unrelated structs in the same batch.
				parentByID = &pid
			}
		}
	}

	// parentSub is on the wire ONLY when neither origin is present (Yjs writes
	// it inside the `origin==null && rightOrigin==null` block). When an origin
	// IS present the BIT6 flag may still be set, but no string follows —
	// parentSub is inherited from the left/origin item below. Reading a string
	// here unconditionally (on BIT6 alone) consumes content bytes and
	// misaligns the decoder → "unknown Any tag" / EOF on V1, silent data loss
	// on the keyed item. (#YMap-wire)
	if hasParentSub && !hasOrigin && !hasRightOrigin {
		sub, serr := dec.ReadVarString()
		if serr != nil {
			return nil, serr
		}
		parentSub = &sub
	}

	content, err := decodeContent(dec, doc, tag)
	if err != nil {
		return nil, err
	}

	item := &Item{
		ID:          ID{Client: client, Clock: clock},
		Origin:      origin,
		OriginRight: originRight,
		Parent:      parent,
		ParentSub:   parentSub,
		parentID:    parentByID,
		Content:     content,
	}

	if item.Parent == nil {
		inheritParent(doc.store, item)
	}

	// item.Parent may still be nil when it comes from a struct of this update.
	return item, nil
}

func decodeContent(dec *encoding.Decoder, doc *Doc, tag byte) (Content, error) {
	switch tag {
	case wireDeleted:
		n, err := readDeletedLen(dec)
		if err != nil {
			return nil, err
		}
		return NewContentDeleted(n), nil

	case wireJSON:
		n, err := dec.ReadVarUint()
		if err != nil {
			return nil, err
		}
		if n > uint64(dec.Remaining()) {
			return nil, ErrInvalidUpdate
		}
		if n == 0 || !isAnyTag(dec.RemainingBytes()[0]) {
			vals, err := readJSONVals(dec, n)
			if err != nil {
				return nil, err
			}
			return NewContentJSON(vals...), nil
		}
		// ygo ≤1.51.0 wrote lib0 Any per value, always starting with a tag
		// 116–127, as does a 116–127-byte JSON text. One encoder writes the
		// whole item, so try JSON text for all values, else Any for all.
		// JSON text (Yjs) wins input valid both ways.
		rem := dec.RemainingBytes()
		sub := encoding.NewDecoder(rem)
		vals, jsonErr := readJSONVals(sub, n)
		if jsonErr == nil {
			for range len(rem) - sub.Remaining() {
				_, _ = dec.ReadUint8()
			}
			return NewContentJSON(vals...), nil
		}
		if vals, err = readLegacyAnyVals(dec, n); err != nil {
			return nil, jsonErr
		}
		return NewContentJSON(vals...), nil

	case wireBinary:
		b, err := dec.ReadVarBytes()
		if err != nil {
			return nil, err
		}
		cp := make([]byte, len(b))
		copy(cp, b)
		return NewContentBinary(cp), nil

	case wireString:
		s, err := dec.ReadVarString()
		if err != nil {
			return nil, err
		}
		return NewContentString(s), nil

	case wireEmbed:
		// V1: embed is a JSON-text varstring (Yjs writeJSON), not a lib0 Any.
		js, err := dec.ReadVarString()
		if err != nil {
			return nil, err
		}
		v, err := fmtValFromJSON(js)
		if err != nil {
			return nil, err
		}
		return NewContentEmbed(v), nil

	case wireFormat:
		key, err := dec.ReadVarString()
		if err != nil {
			return nil, err
		}
		js, err := dec.ReadVarString()
		if err != nil {
			return nil, err
		}
		val, err := fmtValFromJSON(js)
		if err != nil {
			return nil, err
		}
		return NewContentFormat(key, val), nil

	case wireType:
		typeClass, err := dec.ReadUint8()
		if err != nil {
			return nil, err
		}
		at, err := decodeTypeContent(dec, doc, typeClass)
		if err != nil {
			return nil, err
		}
		return NewContentType(at), nil

	case wireAny:
		n, err := dec.ReadVarUint()
		if err != nil {
			return nil, err
		}
		if n > uint64(dec.Remaining()) {
			return nil, ErrInvalidUpdate
		}
		vals := make([]any, n)
		for i := range vals {
			if vals[i], err = dec.ReadAny(); err != nil {
				return nil, err
			}
		}
		return NewContentAny(vals...), nil

	case wireDoc:
		// A guid that is not UTF-8 is refused here, where WithGUID would panic.
		guid, err := dec.ReadVarString()
		if err != nil {
			return nil, err
		}
		optsAny, meta, err := readSubdocOpts(dec)
		if err != nil {
			return nil, err
		}
		return NewContentDoc(newSubdocFromOpts(guid, optsAny, meta)), nil

	case wireMove:
		clientU, err := dec.ReadVarUint()
		if err != nil {
			return nil, err
		}
		clock, err := readClock(dec)
		if err != nil {
			return nil, err
		}
		targetLen, err := dec.ReadVarUint()
		if err != nil {
			return nil, err
		}
		target := &ID{Client: ClientID(clientU), Clock: clock}
		return NewContentMove(target, moveTargetLen(targetLen)), nil

	default:
		return nil, unknownTagErr(false, tag)
	}
}

func decodeTypeContent(dec *encoding.Decoder, doc *Doc, typeClass byte) (*abstractType, error) {
	switch typeClass {
	case 0: // YArray
		arr := &YArray{}
		arr.doc = doc
		arr.itemMap = make(map[string]*Item)
		arr.owner = arr
		return &arr.abstractType, nil

	case 1: // YMap
		m := &YMap{}
		m.doc = doc
		m.itemMap = make(map[string]*Item)
		m.owner = m
		return &m.abstractType, nil

	case 2: // YText
		txt := &YText{}
		txt.doc = doc
		txt.itemMap = make(map[string]*Item)
		txt.owner = txt
		return &txt.abstractType, nil

	case 3: // YXmlElement
		nodeName, err := dec.ReadVarString()
		if err != nil {
			return nil, err
		}
		elem := NewYXmlElement(nodeName)
		elem.doc = doc
		return &elem.abstractType, nil

	case 4: // YXmlFragment
		frag := &YXmlFragment{}
		frag.doc = doc
		frag.itemMap = make(map[string]*Item)
		frag.owner = frag
		return &frag.abstractType, nil

	case 5: // YXmlHook
		hookName, err := dec.ReadVarString()
		if err != nil {
			return nil, err
		}
		h := newYXmlHook(hookName)
		h.doc = doc
		return &h.abstractType, nil

	case 6: // YXmlText
		xt := NewYXmlText()
		xt.doc = doc
		return &xt.abstractType, nil

	default:
		// Unknown type class: placeholder rawType.
		r := &rawType{}
		r.doc = doc
		r.itemMap = make(map[string]*Item)
		r.owner = r
		return &r.abstractType, nil
	}
}

// decodeDeleteSet returns the ranges it read in full, sorted and merged per
// client, also on an error, since Yjs has applied those by then.
func decodeDeleteSet(dec *encoding.Decoder) (ds DeleteSet, err error) {
	defer func() {
		for c := range ds.clients {
			ds.sortAndCompact(c)
		}
	}()
	n, err := dec.ReadVarUint()
	if err != nil {
		return newOrderedDeleteSet(), err
	}
	// A first pass on a copy of the cursor counts each client's ranges, so the
	// decode sizes every list once; an entry with a range takes at least four
	// bytes, which bounds the tally, and the counts are of ranges read in full.
	scan, tally := *dec, rangeTally{room: int(min(n, uint64(dec.Remaining()/4)))}
	scanErr := readDeleteSet(&scan, n, tally.count)
	if len(tally.clients) == 0 {
		*dec = scan // the pass read what the decode would, and added nothing
		return newOrderedDeleteSet(), scanErr
	}
	tally.merge()
	ds = tally.deleteSet()
	err = readDeleteSet(dec, n, func(client ClientID, r DeleteRange, _ bool) {
		ds.appendDecoded(client, r, &tally)
	})
	return ds, err
}

// readDeleteSet reads the n client entries of a V1 delete set, calling add for
// each range read in full, with first set for an entry's first range.
func readDeleteSet(dec *encoding.Decoder, n uint64, add func(client ClientID, r DeleteRange, first bool)) error {
	for range n {
		clientU, err := dec.ReadVarUint()
		if err != nil {
			return err
		}
		numRanges, err := dec.ReadVarUint()
		if err != nil {
			return err
		}
		for j := range numRanges {
			clock, err := dec.ReadVarUint()
			if err != nil {
				return err
			}
			length, err := dec.ReadVarUint()
			if err != nil {
				return err
			}
			if _, err := structEnd(clock, length); err != nil {
				return err
			}
			add(ClientID(clientU), DeleteRange{Clock: clock, Len: length}, j == 0)
		}
	}
	return nil
}

// ── Helpers ───────────────────────────────────────────────────────────────────

// clientsSorted returns m's clients in descending order, the order Yjs writes
// a state vector in.
func clientsSorted[T any](m map[ClientID]T) []ClientID {
	out := make([]ClientID, 0, len(m))
	for c := range m {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] > out[j] })
	return out
}

// maxSafeInteger is the largest clock the decoders accept: no Yjs peer holds
// one past Number.MAX_SAFE_INTEGER exactly.
const maxSafeInteger = 1<<53 - 1

// readClock reads a struct clock, refused past maxSafeInteger.
func readClock(dec *encoding.Decoder) (uint64, error) {
	clock, err := dec.ReadVarUint()
	if err == nil && clock > maxSafeInteger {
		err = ErrInvalidUpdate
	}
	return clock, err
}

// maxClient is the largest client ID the decoders accept, so that any update
// they take can be re-encoded as V2, whose VarInts hold 55 bits.
const maxClient = 1<<55 - 1

// readID reads a V1 client and clock, refused past maxClient or maxSafeInteger.
func readID(dec *encoding.Decoder) (ID, error) {
	client, err := dec.ReadVarUint()
	if err != nil {
		return ID{}, err
	}
	if client > maxClient {
		return ID{}, ErrInvalidUpdate
	}
	clock, err := readClock(dec)
	return ID{Client: ClientID(client), Clock: clock}, err
}

// readDeletedLen reads the length of a V1 deleted or GC struct, refused past the
// platform's int as readLen refuses it in V2.
func readDeletedLen(dec *encoding.Decoder) (int, error) {
	n, err := dec.ReadVarUint()
	if err == nil && n > math.MaxInt {
		err = ErrInvalidUpdate
	}
	return int(n), err
}

// moveTargetLen is a move's target length as an int. No item is longer than an
// int holds, so a length past it covers the whole target either way.
func moveTargetLen(n uint64) int {
	return int(min(n, math.MaxInt))
}

// structEnd is the clock after a struct or range of length n at clock,
// refused when the struct would reach a clock past maxSafeInteger.
func structEnd(clock, n uint64) (uint64, error) {
	if clock > maxSafeInteger || n > maxSafeInteger+1-clock {
		return 0, ErrInvalidUpdate
	}
	return clock + n, nil
}

// wrapUpdateErr names err as an invalid update once: an error that already is
// one is returned as it is.
func wrapUpdateErr(err error) error {
	if err == nil || errors.Is(err, ErrInvalidUpdate) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrInvalidUpdate, err)
}

// fmtValToJSON serialises a ContentFormat/ContentEmbed/ContentJSON value as
// JSON text, matching Yjs's JSON.stringify. HTML escaping is off because
// JSON.stringify never escapes <, > or &.
//
// A non-finite number is written as null, as JSON.stringify does; any other
// unencodable value (one that bypassed checkTextValue) panics, as WriteAny does.
func fmtValToJSON(v any) string {
	if v == nil {
		return "null"
	}
	v = asJSONStringify(v)
	s, err := encodeJSONText(v)
	if err != nil {
		if s, err = encodeJSONText(nullNonFinite(v)); err != nil {
			panic("crdt: value is not JSON-encodable: " + err.Error())
		}
	}
	return s
}

// asJSONStringify rewrites a float32, whose shortest text is another number,
// and a []byte, written as base64 and with map keys as "10" before "2", so that
// encoding/json writes v as JSON.stringify does.
func asJSONStringify(v any) any {
	switch t := v.(type) {
	case float32:
		return float64(t)
	case []byte:
		var b []byte
		b = append(b, '{')
		for i, c := range t {
			if i > 0 {
				b = append(b, ',')
			}
			b = append(b, '"')
			b = strconv.AppendInt(b, int64(i), 10)
			b = append(b, '"', ':')
			b = strconv.AppendUint(b, uint64(c), 10)
		}
		return json.RawMessage(append(b, '}'))
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = asJSONStringify(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = asJSONStringify(e)
		}
		return out
	}
	return v
}

func encodeJSONText(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return string(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

// nullNonFinite returns v with every NaN/±Inf replaced by nil.
func nullNonFinite(v any) any {
	switch t := v.(type) {
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return nil
		}
	case float32:
		if f := float64(t); math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = nullNonFinite(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = nullNonFinite(e)
		}
		return out
	}
	return v
}

// fmtValFromJSON parses JSON text written by fmtValToJSON or Yjs's
// JSON.stringify, with Yjs's 'undefined' marker as nil. Numbers decode as
// float64, booleans as bool, null as nil.
func fmtValFromJSON(s string) (any, error) {
	if s == "undefined" {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return nil, err
	}
	return v, nil
}

// isAnyTag reports whether b is a lib0 Any type tag.
func isAnyTag(b byte) bool { return b >= 116 && b <= 127 }

// readJSONVals reads n ContentJSON values in Yjs's JSON-text form.
func readJSONVals(dec *encoding.Decoder, n uint64) ([]any, error) {
	vals := make([]any, n)
	for i := range vals {
		js, err := dec.ReadVarString()
		if err != nil {
			return nil, err
		}
		if vals[i], err = fmtValFromJSON(js); err != nil {
			return nil, err
		}
	}
	return vals, nil
}

// readLegacyAnyVals reads n ContentJSON values in ygo ≤1.51.0's lib0 Any
// form, with numbers widened to float64 as the JSON form decodes them.
func readLegacyAnyVals(dec *encoding.Decoder, n uint64) ([]any, error) {
	vals := make([]any, n)
	for i := range vals {
		v, err := dec.ReadAny()
		if err != nil {
			return nil, err
		}
		vals[i] = jsonNumbers(v)
	}
	return vals, nil
}

// jsonNumbers widens lib0 Any's int64 to float64, recursively. ReadAny returns
// no float32.
func jsonNumbers(v any) any {
	switch x := v.(type) {
	case int64:
		return float64(x)
	case []any:
		for i := range x {
			x[i] = jsonNumbers(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = jsonNumbers(x[k])
		}
	}
	return v
}

// appendTrimmed stores an item without integrating it, dropping the prefix the
// store already has for its client. existingEnd must be at least the item's
// clock.
func appendTrimmed(store *StructStore, item *Item, existingEnd uint64) {
	if offset := int(existingEnd - item.ID.Clock); offset > 0 {
		item.ID.Clock += uint64(offset)
		item.Content = item.Content.Splice(offset)
	}
	store.Append(item)
}

// tryIntegrate attempts to integrate item into the doc store. Returns
// true on success (item is now integrated into the linked list, or
// stored as an orphan when its parent is truly unresolvable). Returns
// false if blocked on a future-clock dependency — the caller should
// leave it in the pending queue.
//
// Used by the inline retry loop to drain pending items that may now
// be integrable. Parallels the normal decode-loop path but with items
// that have already been decoded.
func tryIntegrate(txn *Transaction, item *Item) bool {
	store := txn.doc.store

	// Read bounds directly in the retry hot path; missing clients need no
	// call to the content-length clock helper.
	existingEnd := uint64(0)
	if items := store.clients[item.ID.Client]; len(items) > 0 {
		last := items[len(items)-1]
		existingEnd = last.ID.Clock + uint64(last.Content.Len())
	}

	// A same-client clock gap is blocked regardless of content length.
	if item.ID.Clock > existingEnd {
		return false
	}

	// Fully covered ranges need no further integration.
	if item.ID.Clock+uint64(item.Content.Len()) <= existingEnd {
		return true
	}

	// GC-orphan path (no parent, deleted): store without integration, trimmed
	// to the not-yet-integrated suffix exactly as the decode loops do.
	//
	// The trim matters here and not only there: this item was parked for a
	// same-client clock gap, and by the time the retry runs the store's clock
	// for that client can have advanced INTO (but not through) the item's
	// range. Appending it untrimmed would leave overlapping, out-of-order
	// structs behind, in a store whose Append and state-vector logic assume a
	// contiguous per-client list. The guards above leave clock <= existingEnd
	// here, so the offset is never negative.
	if item.Parent == nil && item.Deleted {
		appendTrimmed(store, item, existingEnd)
		store.resolvePendingMoves(txn, item.ID.Client)
		return true
	}

	// Try to resolve parent via Origin / OriginRight / ParentSub fallback.
	// As in the first-pass decode, a keyed item that arrived with an origin
	// has no on-wire parentSub and must inherit the key from its origin
	// neighbour here too, or it integrates keyless and is dropped from the
	// parent's itemMap. (#YMap-wire)
	if item.Parent == nil {
		if item.Origin != nil {
			if len(store.clients[item.Origin.Client]) == 0 {
				return false
			}
			if oi := store.Find(*item.Origin); oi != nil {
				item.Parent = oi.Parent
				if item.ParentSub == nil {
					item.ParentSub = oi.ParentSub
				}
			} else if item.Origin.Clock >= store.NextClock(item.Origin.Client) {
				return false // future clock — still blocked
			}
		}
		if item.Parent == nil && item.OriginRight != nil {
			if len(store.clients[item.OriginRight.Client]) == 0 {
				return false
			}
			if ori := store.Find(*item.OriginRight); ori != nil {
				// An item whose origin is a GC struct keeps no parent, so it
				// becomes a GC struct below, as in Yjs.
				if item.Origin == nil {
					item.Parent = ori.Parent
					if item.ParentSub == nil {
						item.ParentSub = ori.ParentSub
					}
				}
			} else if item.OriginRight.Clock >= store.NextClock(item.OriginRight.Client) {
				return false
			}
		}
		// Parent referenced by container item-ID (review finding C-3): resolve
		// precisely if the container has arrived; if it references a future
		// clock, park (return false) rather than grafting onto an arbitrary map
		// via the ParentSub fallback below.
		if item.Parent == nil && item.parentID != nil {
			if len(store.clients[item.parentID.Client]) == 0 {
				return false
			}
			if pi := store.Find(*item.parentID); pi != nil {
				if ct, ok := pi.Content.(*ContentType); ok {
					item.Parent = ct.Type
				}
			} else if item.parentID.Clock >= store.NextClock(item.parentID.Client) {
				return false
			}
		}
		if item.Parent == nil {
			// A keyed item still unresolved here is a genuine orphan (its
			// container/origin was deleted and GC'd). Yjs drops it on every
			// peer; do NOT graft it onto an arbitrary map by scanning the store,
			// which diverges by integration order (#156). Store it as the GC
			// struct Yjs integrates it as.
			item.markGCOrphan()
			appendTrimmed(store, item, existingEnd)
			store.resolvePendingMoves(txn, item.ID.Client)
			return true
		}
	}

	// Origin present but referring to a future clock -> still blocked.
	if item.Origin != nil {
		items := store.clients[item.Origin.Client]
		if len(items) == 0 {
			return false
		}
		last := items[len(items)-1]
		if item.Origin.Clock >= last.ID.Clock+uint64(last.Content.Len()) {
			return false
		}
	}

	// OriginRight referring to a future clock -> still blocked. Yjs's getMissing
	// blocks integration on origin, rightOrigin, OR parent; ygo only checked
	// OriginRight inside the Parent==nil branch above. A root type's parent is
	// resolved by name, so that branch is skipped and an item whose right origin
	// is a not-yet-integrated client would otherwise integrate at the wrong
	// position (permanent divergence, review finding C-2). itemFutureDep already
	// reports OriginRight as the missing dependency, so the item parks here and
	// retries once that client's clock advances.
	if item.OriginRight != nil {
		items := store.clients[item.OriginRight.Client]
		if len(items) == 0 {
			return false
		}
		last := items[len(items)-1]
		if item.OriginRight.Clock >= last.ID.Clock+uint64(last.Content.Len()) {
			return false
		}
	}

	// Resolve left neighbor for integrate().
	if item.Origin != nil {
		item.Left = store.getItemCleanEnd(txn, item.Origin.Client, item.Origin.Clock)
	}
	// Yjs resolves an item's left neighbour and parent when it integrates the
	// item. A neighbour or parent type that the GC collected while the item
	// was parked makes it a GC struct, as an unresolvable parent does above.
	if (item.Left != nil && item.Left.isGCOrphan()) || typeCollected(item.Parent) {
		item.markGCOrphan()
		appendTrimmed(store, item, existingEnd)
		store.resolvePendingMoves(txn, item.ID.Client)
		return true
	}

	// Only the scan waits for a bound big enough; the paths above resolve
	// without one.
	if need, blocked := store.scanBlocked[item]; blocked && txn.scanBounded && txn.scanLeft <= need {
		return false
	}
	// A parked range may now overlap the store; integrate only its new suffix.
	item.integrate(txn, int(existingEnd-item.ID.Clock))
	return true
}

// typeCollected reports whether the GC collected t: its holder item no longer
// holds it.
func typeCollected(t *abstractType) bool {
	if t == nil || t.item == nil {
		return false
	}
	ct, ok := t.item.Content.(*ContentType)
	return !ok || ct.Type != t
}

// itemFutureDep reports whether item is blocked on a future-clock dependency
// (one whose referenced clock has not yet been integrated into the store).
// Returns (missingClient, storeClockAtParkTime, true) if yes; otherwise
// (0, 0, false) indicating the item's parent is truly unresolvable (e.g.
// origin references a GC placeholder whose parent info was lost).
func itemFutureDep(item *Item, store *StructStore) (ClientID, uint64, bool) {
	if item.Origin != nil {
		storeClock := store.NextClock(item.Origin.Client)
		if item.Origin.Clock >= storeClock {
			return item.Origin.Client, storeClock, true
		}
	}
	if item.OriginRight != nil {
		storeClock := store.NextClock(item.OriginRight.Client)
		if item.OriginRight.Clock >= storeClock {
			return item.OriginRight.Client, storeClock, true
		}
	}
	// Parent referenced by an as-yet-unintegrated container item (review
	// finding C-3): park on the container's client until it arrives.
	if item.Parent == nil && item.parentID != nil {
		storeClock := store.NextClock(item.parentID.Client)
		if item.parentID.Clock >= storeClock {
			return item.parentID.Client, storeClock, true
		}
	}
	return 0, 0, false
}
