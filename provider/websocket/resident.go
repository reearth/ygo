package websocket

import (
	"context"

	"github.com/reearth/ygo/crdt"
)

// ResidentAdapter is an optional extension to PersistenceAdapter for adapters
// that must know which room INSTANCE a call belongs to, not only which room
// name. When the adapter implements it, the server calls LoadResident instead
// of LoadDoc and LoadDocContext, StoreResident instead of StoreUpdate and
// StoreUpdateContext, and CompactResident instead of CompactableAdapter's
// Compact, on every path: the load, the coalesced and strict flushes, a
// retained batch's retry, the final flush on eviction, CloseRoom and Shutdown,
// a commit made after the room's worker retired, and compaction. The methods
// it replaces are then never called by the server. VersionableAdapter is
// unaffected.
//
// doc identifies the instance: it is the pointer OnLoadDocument and
// OnRetainedBatch receive for the same instance, it never changes while the
// instance lives, and a room loaded again under the same name has another. Two
// instances of one name can overlap, because the older one can still store or
// compact after the newer one has loaded (see CompactableAdapter); each call
// names the document its own data came from.
//
// Calls that name one doc are serialised. Calls that name different docs are
// not, even for one room name.
//
// No hook marks the end of an instance. OnUnloadDocument carries only the room
// name and can run after the next instance's LoadResident, a load can fail
// after LoadResident returned with no further call at all, and a commit to a
// doc the caller retained is stored under that doc whenever it is made. So key
// per-instance state weakly by doc (weak.Pointer), hold no strong reference to
// doc in it, and free it once doc is collected (runtime.AddCleanup).
//
// Use doc as an identity, and do not change it. The server stores a change made
// during StoreResident or CompactResident as it does any commit. Nothing stores
// one made during LoadResident: under Server.StoredAck it fails the load, and
// without StoredAck the room keeps it in memory only.
//
// The extension is found by a type assertion, so a method with the wrong
// signature silently leaves the adapter on the methods above. Have the compiler
// check it:
//
//	var _ websocket.ResidentAdapter = (*T)(nil)
type ResidentAdapter interface {
	// LoadResident is PersistenceAdapter.LoadDoc for the instance doc, which is
	// still empty: the server applies the returned update to it. ctx is the one
	// OnLoadDocument receives: that of the caller that created the room, for a
	// peer its upgrade request's. Other callers of the room wait for the same
	// load and get its error, so one that ends with ctx fails them too. A load
	// can fail after LoadResident returned, when the update does not apply or
	// OnLoadDocument returns an error; the instance is then discarded.
	LoadResident(ctx context.Context, room string, doc *crdt.Doc) ([]byte, error)
	// StoreResident is PersistenceAdapterContext.StoreUpdateContext for the
	// instance doc: ctx is cancelled when Shutdown begins or the room is torn
	// down, except for a final flush and for a commit made after the room's
	// worker retired, whose ctx is never cancelled. An error is handled as
	// StoreUpdate's is; after one wrapping ErrStorePermanent, nothing more of
	// the instance is stored.
	StoreResident(ctx context.Context, room string, doc *crdt.Doc, update []byte) error
	// CompactResident is CompactableAdapter.Compact for the instance doc,
	// called at the same times and with a ctx that is never cancelled. An
	// adapter with nothing to compact returns nil.
	CompactResident(ctx context.Context, room string, doc *crdt.Doc) error
}

// loadStored reads the stored state of the room instance doc.
func (s *Server) loadStored(ctx context.Context, room string, doc *crdt.Doc) ([]byte, error) {
	switch a := s.persistence.(type) {
	case ResidentAdapter:
		return a.LoadResident(ctx, room, doc)
	case PersistenceAdapterLoadContext:
		return a.LoadDocContext(ctx, room)
	default:
		return s.persistence.LoadDoc(room)
	}
}

// storeUpdate stores one update of the room instance doc.
func (s *Server) storeUpdate(ctx context.Context, room string, doc *crdt.Doc, update []byte) error {
	switch a := s.persistence.(type) {
	case ResidentAdapter:
		return a.StoreResident(ctx, room, doc, update)
	case PersistenceAdapterContext:
		return a.StoreUpdateContext(ctx, room, update)
	default:
		return s.persistence.StoreUpdate(room, update)
	}
}

// compactor returns the adapter's compaction of a room instance, or nil when
// the adapter has none.
func (s *Server) compactor() func(ctx context.Context, room string, doc *crdt.Doc) error {
	switch a := s.persistence.(type) {
	case ResidentAdapter:
		return a.CompactResident
	case CompactableAdapter:
		return func(ctx context.Context, room string, _ *crdt.Doc) error {
			return a.Compact(ctx, room)
		}
	default:
		return nil
	}
}
