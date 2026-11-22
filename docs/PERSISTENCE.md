# Persistence Adapter Pattern

The WebSocket server exposes a `PersistenceAdapter` interface that lets you
store and restore room state across server restarts without modifying any
server code.  This document explains the contract, shows concrete
implementations for common backends, and covers multi-node deployment.

> **Two layers.** `PersistenceAdapter` (`LoadDoc` / `StoreUpdate`) is the
> **low-level primitive**: a head blob plus an append hook, with no notion of
> history. The `persistence` package builds a **`VersionedPersistence`** layer
> on top of it — append-only versioned history, point-in-time materialisation,
> named snapshots, and crash-safe pruning — and ships a `LegacyAdapter` so a
> versioned store still plugs into `NewServerWithPersistence`. See
> [Versioned persistence](#versioned-persistence-the-persistence-package) below.
> For live cross-node fan-out (documents **and** awareness) see
> [CLUSTERING.md](CLUSTERING.md).

---

## The Interface

```go
// provider/websocket/server.go
type PersistenceAdapter interface {
    // LoadDoc returns the full binary V1 update for the room, or (nil, nil)
    // if no state exists yet.
    LoadDoc(room string) ([]byte, error)

    // StoreUpdate is called with each incremental V1 update produced by a
    // committed transaction.  Implementations must be safe for concurrent
    // calls from different goroutines.
    StoreUpdate(room string, update []byte) error
}
```

`LoadDoc` is called once when the first peer connects to a room.  The returned
bytes are passed to `crdt.ApplyUpdateV1` to seed the in-memory document.

`StoreUpdate` is driven by `doc.OnUpdate`, which fires for every committed
transaction that changes the doc.  A transaction that changes nothing fires no
`OnUpdate` and is never stored.

By default the server does **not** call `StoreUpdate` once per such
transaction: it coalesces buffered updates into one merged write.
`PersistCoalesceWindow` is a debounce of 2s, which each new update resets, so
under sustained editing the flush is driven by `PersistCoalesceMaxWait`
(default 10s) instead.  Set a negative `PersistCoalesceWindow` for one
`StoreUpdate` per update.

For durability the implementation should write to stable storage before
returning. A coalesced batch whose write fails is kept and written again with
the room's next flush; with a negative `PersistCoalesceWindow`, a failed write
is logged and not repeated unless its context was cancelled. Set
`Server.RetainedRetryFirst` (or `Server.StoredAck`) to retry on a backoff timer
in both modes. An error wrapping `ErrStorePermanent` is never retried: it drops
the unstored updates and closes the room.

### Registering an adapter

```go
adapter := mybackend.NewAdapter(db)
srv := websocket.NewServerWithPersistence(adapter)
http.Handle("/yjs/{room}", srv)
```

---

## Built-in: MemoryPersistence

`MemoryPersistence` stores room state in process memory. It **appends** each
incremental update — an O(update) write — rather than re-merging the whole
document on every call, which used to cost O(document) per write and
O(document²) over a session (#186).

It bounds that append log itself: once a room accumulates `CompactEvery`
writes (default 500, matching `provider/client`'s own compaction default) it
folds the room's backlog into a single blob. `LoadDoc` also folds first —
materialising the room's records is what makes a load coherent regardless of
where the room sits in its append cycle; the fold only makes the *next* load
cheap again, since a load always merges whatever records are present whether
or not it folds first.

One behaviour change worth knowing if you handle `LoadDoc`'s error: it could
previously never return an error, and now can — an unmergeable append log
surfaces at load time rather than at write time. `StoreUpdate`/`AppendUpdate`
validate each update as it is written, so there is no practical way to reach
this in normal operation, but the failure mode has moved.

Measured per-write cost, old merge-on-write vs. append-then-compact, at three
room sizes:

| Updates already in room | Before | After | Improvement |
|---|---|---|---|
| 100 | 13,975 ns/op | 1,457 ns/op | 9.6× |
| 1,000 | 132,871 ns/op | 1,710 ns/op | 77.7× |
| 10,000 | 1,676,329 ns/op | 4,653 ns/op | 360× |

The growth constant is divided by `CompactEvery`, **not eliminated**: per-write
cost is still `append + O(document)/CompactEvery`, so it keeps growing with
document size, just ~500× more slowly. Flat, constant-time writes are not
achievable for this storage model — see the trade below.

The trade this makes explicit: `LoadDoc` is no longer O(1). It folds whatever
records the room still holds — bounded by `CompactEvery`, or by 64×
`CompactEvery` while folds are failing (see below) — and persists that fold, so
subsequent loads are cheap again until the log builds back up.
Writes are continuous and loads happen once per room residency, so the
direction is right, but folding is inherently O(document) — there is no way
to keep returning one V1 blob from `LoadDoc` without periodically paying for
it. This is still primarily for tests and single-process deployments; a
multi-process deployment wants `persistence/sqlite` or another
`VersionedPersistence`.

```go
srv := websocket.NewServerWithPersistence(websocket.NewMemoryPersistence())
```

To change the compaction threshold, set `CompactEvery` on the adapter before
serving:

```go
adapter := websocket.NewMemoryPersistence()
adapter.CompactEvery = 2000 // fold less often; more memory, fewer folds
srv := websocket.NewServerWithPersistence(adapter)
```

### When a fold fails

A fold can fail — most realistically on a stored record the merge cannot fold,
which fails identically every time. The records it could not fold stay
outstanding, so nothing is lost: an un-folded record is still a stored record
and still loads.

The automatic trigger backs off rather than retrying on every write: each
consecutive failure doubles the number of writes before the next attempt, up to
64× `CompactEvery`, and the first success resets it. Without that, the
outstanding count stays above the threshold and every write re-attempts a fold
that has to re-merge the whole log — quadratic work for a fold that cannot
succeed (#239).

The cap matters as much as the backoff. A fold that never runs is a log that
never shrinks, so retries have to continue and the un-folded backlog has to stay
bounded — which is why this is not unbounded geometric backoff. Counting the
wait in writes rather than wall-clock also means an idle room does not retry at
all, and a recovered store is retried as soon as the room is written to again.

Backoff applies only to the automatic trigger. An explicit `Compact` call and
`LoadDoc` always attempt the fold, and `Server.CompactEvery` does its own
spacing on the adapter path.

---

## Redis (append-log strategy)

Store each incremental update as a separate Redis list entry.  On load, read
all entries and merge them into one snapshot.  This avoids a read-modify-write
on every write, making `StoreUpdate` a simple `RPUSH`.

```go
package redisadapter

import (
    "context"
    "github.com/redis/go-redis/v9"
    "github.com/reearth/ygo/crdt"
)

type Adapter struct{ rdb *redis.Client }

func New(rdb *redis.Client) *Adapter { return &Adapter{rdb: rdb} }

func key(room string) string { return "ygo:room:" + room }

func (a *Adapter) LoadDoc(room string) ([]byte, error) {
    ctx := context.Background()
    entries, err := a.rdb.LRange(ctx, key(room), 0, -1).Result()
    if err != nil || len(entries) == 0 {
        return nil, err
    }
    updates := make([][]byte, len(entries))
    for i, e := range entries {
        updates[i] = []byte(e)
    }
    return crdt.MergeUpdatesV1(updates...)
}

func (a *Adapter) StoreUpdate(room string, update []byte) error {
    return a.rdb.RPush(context.Background(), key(room), update).Err()
}
```

**Compaction:** The list grows without bound.  Run a periodic job that calls
`LoadDoc` (which merges), then replaces the list with a single merged entry:

```go
func Compact(rdb *redis.Client, room string) error {
    a := New(rdb)
    merged, err := a.LoadDoc(room)
    if err != nil || len(merged) == 0 {
        return err
    }
    pipe := rdb.Pipeline()
    pipe.Del(context.Background(), key(room))
    pipe.RPush(context.Background(), key(room), merged)
    _, err = pipe.Exec(context.Background())
    return err
}
```

---

## PostgreSQL (single-row upsert strategy)

Store the merged V1 snapshot as a single `BYTEA` column per room.  Each
`StoreUpdate` call does a read-merge-write inside a transaction.  Suitable
when the document update rate is low (<100 updates/s per room).

```sql
CREATE TABLE ygo_docs (
    room    TEXT PRIMARY KEY,
    doc     BYTEA NOT NULL,
    updated TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

```go
package pgadapter

import (
    "context"
    "database/sql"
    "github.com/reearth/ygo/crdt"
)

type Adapter struct{ db *sql.DB }

func New(db *sql.DB) *Adapter { return &Adapter{db: db} }

func (a *Adapter) LoadDoc(room string) ([]byte, error) {
    var doc []byte
    err := a.db.QueryRowContext(context.Background(),
        `SELECT doc FROM ygo_docs WHERE room = $1`, room,
    ).Scan(&doc)
    if err == sql.ErrNoRows {
        return nil, nil
    }
    return doc, err
}

func (a *Adapter) StoreUpdate(room string, update []byte) error {
    ctx := context.Background()
    tx, err := a.db.BeginTx(ctx, nil)
    if err != nil {
        return err
    }
    defer tx.Rollback()

    var existing []byte
    err = tx.QueryRowContext(ctx,
        `SELECT doc FROM ygo_docs WHERE room = $1 FOR UPDATE`, room,
    ).Scan(&existing)
    if err != nil && err != sql.ErrNoRows {
        return err
    }

    var merged []byte
    if len(existing) == 0 {
        merged = update
    } else {
        merged, err = crdt.MergeUpdatesV1(existing, update)
        if err != nil {
            return err
        }
    }

    _, err = tx.ExecContext(ctx, `
        INSERT INTO ygo_docs (room, doc, updated)
        VALUES ($1, $2, now())
        ON CONFLICT (room) DO UPDATE SET doc = $2, updated = now()
    `, room, merged)
    if err != nil {
        return err
    }
    return tx.Commit()
}
```

For high update rates consider batching: buffer updates for ~100 ms and merge
them in a single DB round-trip.

---

## Multi-node deployment

A single `websocket.Server` holds documents in process memory.  When you run
multiple server instances behind a load balancer, peers connected to different
nodes will not see each other's edits unless you add a cross-node relay.

> **Prefer the `cluster` package for new deployments.** The adapter-based
> pattern below piggy-backs cross-node fan-out on `StoreUpdate` and carries
> **document updates only** — awareness/presence is *not* relayed, so each node
> only sees its own peers' cursors (see the table at the end of this section).
> The first-class [`cluster.Relay`](CLUSTERING.md) carries **both document
> updates and awareness**, with a built-in echo guard. The pattern below remains
> valid for document-only setups and as a reference for wiring fan-out onto a
> persistence backend.

### Architecture

```
Browser A ──→ Node 1 ──→ PersistenceAdapter (Postgres / Redis)
                  ↕ pub/sub (Redis PUBLISH / NATS / etc.)
Browser B ──→ Node 2 ──→ PersistenceAdapter (same DB)
```

Each node:
1. Writes every incremental update to the shared DB via `StoreUpdate`.
2. Publishes the raw update bytes to a pub/sub channel.
3. Subscribes to the same channel and applies incoming updates to its
   in-memory document, then broadcasts to its local peers.

### Redis pub/sub adapter

```go
package clusteredadapter

import (
    "context"
    "github.com/redis/go-redis/v9"
    "github.com/reearth/ygo/crdt"
    wsadapter "github.com/reearth/ygo/provider/websocket"
)

type ClusteredAdapter struct {
    rdb    *redis.Client
    server *wsadapter.Server // pointer to the local server for doc access
}

func New(rdb *redis.Client, srv *wsadapter.Server) *ClusteredAdapter {
    a := &ClusteredAdapter{rdb: rdb, server: srv}
    go a.subscribe()
    return a
}

func channel(room string) string { return "ygo:updates:" + room }
func snapshotKey(room string) string { return "ygo:snap:" + room }

// LoadDoc fetches the persisted snapshot.
func (a *ClusteredAdapter) LoadDoc(room string) ([]byte, error) {
    val, err := a.rdb.Get(context.Background(), snapshotKey(room)).Bytes()
    if err == redis.Nil {
        return nil, nil
    }
    return val, err
}

// StoreUpdate merges the incremental update into the snapshot and publishes
// it so that peer nodes apply it to their in-memory documents.
func (a *ClusteredAdapter) StoreUpdate(room string, update []byte) error {
    ctx := context.Background()

    // Merge into the persistent snapshot (Redis atomic compare-and-set omitted
    // for brevity — use a Lua script or WATCH/MULTI/EXEC in production).
    existing, err := a.rdb.Get(ctx, snapshotKey(room)).Bytes()
    if err != nil && err != redis.Nil {
        return err
    }
    var merged []byte
    if len(existing) == 0 {
        merged = update
    } else {
        merged, err = crdt.MergeUpdatesV1(existing, update)
        if err != nil {
            return err
        }
    }
    if err := a.rdb.Set(ctx, snapshotKey(room), merged, 0).Err(); err != nil {
        return err
    }

    // Publish the raw incremental update to sibling nodes.
    msg := append([]byte(room+"\n"), update...)
    return a.rdb.Publish(ctx, "ygo:updates", msg).Err()
}

// subscribe listens for updates published by sibling nodes and applies them
// to the local in-memory document.
func (a *ClusteredAdapter) subscribe() {
    pubsub := a.rdb.Subscribe(context.Background(), "ygo:updates")
    defer pubsub.Close()
    ch := pubsub.Channel()
    for msg := range ch {
        payload := []byte(msg.Payload)
        nl := -1
        for i, b := range payload {
            if b == '\n' { nl = i; break }
        }
        if nl < 0 { continue }
        room := string(payload[:nl])
        update := payload[nl+1:]

        doc := a.server.GetDoc(room)
        if doc == nil { continue }
        _ = crdt.ApplyUpdateV1(doc, update, "remote-node")
        // NOTE: broadcasting to local peers is handled by the doc's OnUpdate
        // observer registered in getOrCreateRoom.
    }
}
```

### Key points for multi-node

| Concern | Recommendation |
|---------|----------------|
| Update ordering | CRDTs converge regardless of order — no coordination needed |
| Snapshot races | Use optimistic locking (Redis `WATCH` or Postgres `FOR UPDATE`) |
| Room fan-out | Partition rooms by consistent hash if pub/sub throughput is a concern |
| Awareness state | This adapter pattern relays document updates only. For cluster-wide presence use [`cluster.Relay`](CLUSTERING.md) (`KindAwareness`) |
| Reconnect | On connect, server sends full V1 snapshot → client converges immediately |

---

## Testing your adapter

The simplest test applies a series of updates, reloads from storage, and
verifies the document state round-trips correctly:

```go
func TestAdapter(t *testing.T, adapter PersistenceAdapter) {
    const room = "test-room"

    // Write some updates.
    doc := crdt.New()
    txt := doc.GetText("content")
    doc.Transact(func(txn *crdt.Transaction) {
        txt.Insert(txn, 0, "hello", nil)
    })
    update := crdt.EncodeStateAsUpdateV1(doc, nil)
    if err := adapter.StoreUpdate(room, update); err != nil {
        t.Fatal(err)
    }

    // Reload from storage.
    stored, err := adapter.LoadDoc(room)
    if err != nil {
        t.Fatal(err)
    }

    fresh := crdt.New()
    if err := crdt.ApplyUpdateV1(fresh, stored, nil); err != nil {
        t.Fatal(err)
    }

    got := fresh.GetText("content").ToString()
    if got != "hello" {
        t.Fatalf("got %q, want %q", got, "hello")
    }
}
```

---

## Versioned persistence (the `persistence` package)

The `github.com/reearth/ygo/persistence` package layers an **append-only,
versioned** store on top of the `PersistenceAdapter` primitive. Where
`PersistenceAdapter` only knows the current head, `VersionedPersistence` keeps
the full sequence of updates as numbered versions, can rebuild the document at
any past version, holds named snapshots, and prunes/compacts the log
crash-safely.

Everything is stored in lib0 **V1** internally — V1 is the only format ygo can
merge (`crdt.MergeUpdatesV1`). Convert at the edges with `crdt.UpdateV1ToV2` /
`UpdateV2ToV1` if you need V2.

### The interface

```go
// github.com/reearth/ygo/persistence

type Version uint64
type VersionMeta struct {
    Version   Version
    UpdatedAt time.Time
}
type LoadResult struct {
    Update  []byte  // merged V1 head state (nil for an empty room)
    Version Version // highest version folded into Update, or 0
}

type VersionedPersistence interface {
    Load(ctx context.Context, room string) (LoadResult, error)
    AppendUpdate(ctx context.Context, room string, update []byte) (Version, error)
    ListVersions(ctx context.Context, room string) ([]VersionMeta, error)        // newest-first; single (non-cumulative) updates
    GetUpdate(ctx context.Context, room string, v Version) (update []byte, meta VersionMeta, ok bool, err error)
    MaterializeAt(ctx context.Context, room string, v Version) ([]byte, error)   // rebuild V1 head at v (MergeUpdatesV1)
    CaptureSnapshot(ctx context.Context, room, name string, state []byte) (Version, error)
    RestoreSnapshot(ctx context.Context, room, name string) (update []byte, v Version, ok bool, err error)
    PruneAfter(ctx context.Context, room string, target Version, rolledBack []byte) error
    Compact(ctx context.Context, room string, keep int) (deleted int, err error)
    Delete(ctx context.Context, room string) error
}
```

Semantics:

- **Versions** are dense, per-room, monotonically increasing sequence numbers
  assigned by `AppendUpdate`, starting at 1. `0` is the "empty room" sentinel.
- **`AppendUpdate`** rejects an update that does not decode, without
  advancing the version. If your store checks an update by applying it to a
  scratch document, build that document with
  `crdt.New(crdt.WithMaxPendingItems(math.MaxInt))`, as the bundled stores do:
  decoded without the room's stored state, an incremental update parks every
  item that depends on that state, so a bare `crdt.New()` (pending cap
  100,000) refuses a large update the room has already applied, and the edit
  is lost.
- **`ListVersions`** returns metadata **newest-first**; each entry is a single,
  *non-cumulative* update. An unknown room yields an empty slice (not an error).
- **`MaterializeAt(v)`** folds every update with version ≤ `v` into a full V1
  head via `MergeUpdatesV1`. `v == 0` materialises to empty.
- **Snapshots** are named V1 blobs you supply — typically
  `EncodeStateAsUpdateV1` of the materialised doc (a *portable head blob*, **not**
  a `crdt.Snapshot` state-vector marker). `CaptureSnapshot` returns the head
  version it is pinned to; `RestoreSnapshot` returns `(blob, version, ok)`.
- **`PruneAfter(target, rolledBack)`** is **snapshot-before-delete**: it first
  persists a checkpoint (the `target` ceiling + the `rolledBack` head you pass,
  usually from `MaterializeAt(target)`), and only then deletes the updates newer
  than `target`. The checkpoint is a *hard ceiling* on the visible version
  range, so a crash between the checkpoint write and the deletes can never
  resurrect a "future" version on reopen — this is the spurious-future-version
  guard.
- **`Compact(keep)`** folds the oldest updates into the oldest retained record
  (preserving materialised state) and returns the count removed. `keep <= 0`
  keeps everything.

### Reference implementations

| Type | Backing | Notes |
|------|---------|-------|
| `persistence.NewMemoryPersistence()` | in-process maps | reference impl; simplest conformance target |
| `persistence.NewFilePersistence(dir)` | one directory per store | atomic temp+rename writes; `checkpoint` file is the crash-safety pivot; `Reopen()` models a restart |

### Conformance suite

The package exports a reusable, table-driven behavioural suite so external
adapters (e.g. a GCS-backed store in another repo) verify themselves with one
call:

```go
import "github.com/reearth/ygo/persistence"

func TestMyStore(t *testing.T) {
    persistence.RunConformance(t, func() persistence.VersionedPersistence {
        return mystore.New(/* fresh, empty */)
    })
}
```

`RunConformance` covers: append → `ListVersions` newest-first; `GetUpdate`;
`MaterializeAt` rebuilding correct state; `PruneAfter` removing future versions;
**crash-safe prune** (no spurious future versions after a mid-prune crash);
`Compact` trimming the oldest; and `CaptureSnapshot`/`RestoreSnapshot`
round-trip.

Two **optional** interfaces unlock extra coverage; implement them if your store
can model them, otherwise the relevant subtest is skipped (with a notice):

```go
// Lets the suite simulate a crash between PruneAfter's checkpoint write and
// its deletes. Without it, the crash-safety subtest is skipped.
type CrashInjector interface {
    SetCrashAfterCheckpoint(fn func() bool)
}

// Models a process restart by returning a fresh handle over the same backing
// store (file stores reopen the dir; in-memory stores return themselves).
type Reopener interface {
    Reopen() (VersionedPersistence, error)
}
```

Both `MemoryPersistence` and `FilePersistence` implement both, so the
crash-safety regression runs against each.

### Plugging into the WebSocket server (`LegacyAdapter`)

`VersionedPersistence` does not match the provider's `PersistenceAdapter`
signature directly (`Load`/`AppendUpdate` vs `LoadDoc`/`StoreUpdate`). The
`LegacyAdapter` shim bridges them:

```go
store := persistence.NewFilePersistence("/var/lib/ygo")
srv := websocket.NewServerWithPersistence(persistence.NewLegacyAdapter(store))
```

The mapping: `LoadDoc` → `Load().Update` (materialised head), `StoreUpdate` →
`AppendUpdate` (the assigned `Version` is dropped), so **every `StoreUpdate`
becomes one version**. With the default coalescing that is one version per
merged batch, not per transaction; a version then holds every change of its
window. Set a negative `PersistCoalesceWindow` for one version per changing
transaction, and the full history.
`LegacyAdapter` also implements the optional `StoreUpdateContext` (see
below), and `NewLegacyAdapterContext`
threads a shutdown context through every store call. Reach the versioned API
(history, snapshots, prune) via `adapter.Store()` or by keeping a reference to
the underlying store.

---

## Context-aware adapters (v1.7.0+)

The `PersistenceAdapter` interface is unchanged. v1.7.0 added an optional extension that adapters can implement to receive a `context.Context` cancelled when `Server.Shutdown` begins:

```go
type PersistenceAdapterContext interface {
    StoreUpdateContext(ctx context.Context, room string, update []byte) error
}
```

The persistence worker checks for this interface at runtime via a type assertion. Adapters that implement both `PersistenceAdapter` and `PersistenceAdapterContext` get the context-aware path; others fall back to `StoreUpdate` with no behavior change.

### When to implement it

Implement `PersistenceAdapterContext` when your `StoreUpdate` body can take longer than a few hundred milliseconds — typical for adapters that hit a network or slow disk. Otherwise the legacy interface is fine.

### Example: Postgres adapter that respects ctx

```go
type PostgresAdapter struct {
    db *sql.DB
}

func (p *PostgresAdapter) LoadDoc(room string) ([]byte, error) {
    var data []byte
    err := p.db.QueryRow(
        "SELECT state FROM rooms WHERE name = $1", room,
    ).Scan(&data)
    if errors.Is(err, sql.ErrNoRows) {
        return nil, nil
    }
    return data, err
}

func (p *PostgresAdapter) StoreUpdate(room string, update []byte) error {
    return p.storeUpdate(context.Background(), room, update)
}

func (p *PostgresAdapter) StoreUpdateContext(ctx context.Context, room string, update []byte) error {
    return p.storeUpdate(ctx, room, update)
}

func (p *PostgresAdapter) storeUpdate(ctx context.Context, room string, update []byte) error {
    _, err := p.db.ExecContext(ctx,
        "INSERT INTO updates(room, payload) VALUES ($1, $2)",
        room, update,
    )
    return err
}
```

During `Server.Shutdown`, the in-flight `ExecContext` call sees the context cancellation and returns early instead of waiting for the database driver's default timeout.

This pattern mirrors `io.WriterTo`, `http.CloseNotifier`, and `database/sql/driver.QueryerContext` in the standard library — extension interfaces that callers can opt into without breaking older implementations.

### The room load's context

An adapter can also implement `PersistenceAdapterLoadContext`:

```go
type PersistenceAdapterLoadContext interface {
    LoadDocContext(ctx context.Context, room string) ([]byte, error)
}
```

The server then loads a room with `LoadDocContext` instead of `LoadDoc`, and passes the context of the call that created the room: the request context of a peer's connection (`ServeHTTP`), or the `ctx` given to `Server.Apply` or `Server.Inject`. The load sees that caller's values, deadline and cancellation. The Postgres adapter above could pass it to `QueryRowContext`. One load serves every caller that waits for the room, so an error it returns, a cancellation included, fails the load for all of them, and the next call for the room loads it again.

---

## Adapters that name the room instance: `ResidentAdapter`

`LoadDoc`, `StoreUpdate` and `Compact` name a room. A room name can have two
in-memory instances at once, though: one that was evicted may still be storing
or compacting when a reconnect has loaded the next. An adapter that keeps state
per instance, or must refuse a write of an instance it no longer accepts,
implements this optional extension:

```go
type ResidentAdapter interface {
    LoadResident(ctx context.Context, room string, doc *crdt.Doc) ([]byte, error)
    StoreResident(ctx context.Context, room string, doc *crdt.Doc, update []byte) error
    CompactResident(ctx context.Context, room string, doc *crdt.Doc) error
}
```

The server then calls these on every path in place of `LoadDoc`/`LoadDocContext`,
`StoreUpdate`/`StoreUpdateContext` and `Compact`, which it no longer calls.
`PersistenceAdapter` must still be implemented, since
`NewServerWithPersistence` takes one.

- `doc` is the instance's document: the pointer `OnLoadDocument` and
  `OnRetainedBatch` receive. A room loaded again under the same name has
  another.
- Use `doc` as an identity and do not change it. A change made in
  `LoadResident` fails the load under `StoredAck`; without `StoredAck` it is
  accepted but never stored.
- `LoadResident` receives the document still empty, and the server applies the
  update it returns. Its context is the one `OnLoadDocument` gets, that of the
  caller that created the room.
- **No hook marks the end of an instance.** `OnUnloadDocument` carries only the
  room name and can run after the next instance's `LoadResident`; a load can
  fail after `LoadResident` returned, with no further call; and a retained
  document can still be committed to later. Key per-instance state weakly by
  document and free it when the document is collected, as below.
- `StoreResident` gets the context `StoreUpdateContext` would, and its errors
  are handled the same way, `ErrStorePermanent` included.
- Calls that name one document are serialised; calls for two instances of one
  room name are not.
- Everything below about late writes and `Compact` applies to these methods too.

The server finds the extension by a type assertion, so a method with the wrong
signature silently leaves the adapter on `LoadDoc` and `StoreUpdate`. Have the
compiler check it, and keep per-instance state like this (`weak` and
`runtime.AddCleanup` need Go 1.24):

```go
var _ websocket.ResidentAdapter = (*Adapter)(nil)

type Adapter struct {
    residents sync.Map // weak.Pointer[crdt.Doc] -> *resident
    // ...
}

// track is called from LoadResident. st must hold no strong reference to doc,
// or doc is never collected.
func (a *Adapter) track(doc *crdt.Doc, st *resident) {
    key := weak.Make(doc)
    a.residents.Store(key, st)
    runtime.AddCleanup(doc, func(k weak.Pointer[crdt.Doc]) { a.residents.Delete(k) }, key)
}
```

---

## Shutdown durability, and what it does not promise (v1.49.0+)

Cancellation exists to unwedge a slow adapter, not to decide which writes
count. Since v1.49.0 (#229) that separation is enforced:

- **Every final flush uses `context.Background()`**, on both the coalescing and
  the per-update path, so the last write is never aborted by the very signal
  that triggered it. Before v1.49.0 the per-update path passed the cancellable
  context to its shutdown drain, and a ctx-aware adapter discarded the whole
  tail.
- **A store aborted by cancellation is retained, not dropped.** The update is
  re-stored on the exit path under a background context — the same
  retain-and-re-flush rule that already applied to a coalesced batch.
- **A transaction committed while `Shutdown` is running still reaches the
  adapter.** A peer's read loop can still commit the message it was handling
  when its connection closed, and a slow hook or apply can stretch that across
  the whole close-connections-and-join window, so the room's persistence worker
  publishes its retirement before its final drain; a commit that arrives too
  late for that drain is written by the committing goroutine itself. Messages
  the read loop had not started to handle when the connection closed are
  dropped, not applied.
- **`Shutdown` joins those writes** (bounded by the caller's context) before
  returning, so `srv.Shutdown(ctx)` followed by exiting the process does not
  kill a write in flight.

### The guarantee, stated exactly

> **Precondition:** you have stopped accepting new WebSocket connections before
> calling `Shutdown` (shut down your `http.Server`, or otherwise stop routing to
> the handler).
>
> **Then, provided `Shutdown` returns `nil`:** for every room that was present
> in the server and had finished loading when `Shutdown` began, any commit
> whose `Transact` returned before `Shutdown` returned has been handed to the
> adapter — the write attempt completed and was not abandoned mid-flight.
> Whether the adapter *accepted* that write is a separate question this
> guarantee does not answer: adapter errors and panics are logged, not
> propagated, so a `nil` return does not mean every one of those writes
> succeeded at the adapter, only that none of them were left in flight when
> `Shutdown` returned. A non-nil return (for example
> `context.DeadlineExceeded`) means even that weaker claim does not hold — a
> final flush may still have been in flight when `Shutdown` gave up on
> waiting for it.

Every clause here is load-bearing.

**Why the precondition.** `Shutdown` snapshots the room set once, and skips any
room still mid-load at that instant. `ServeHTTP` has no shutdown gate, so a
connection accepted while `Shutdown` is running can create a room, or finish
loading one, *after* that snapshot. `Shutdown` never waits on such a room's
persistence worker, so a commit into it can return from `Transact` with the
update merely buffered — and the usual `Shutdown(ctx); return` shape then kills
the drain. This is not new in v1.49.0; what is new is that the rest of this
section would otherwise read as promising against it. Stop accepting
connections first and the room set cannot grow underneath `Shutdown`.

**Why "provided `Shutdown` returns `nil`."** Every wait inside `Shutdown` —
the connection join, the persistence join, the stranded-writer join, the
relay-lane join — is bounded by the caller's `ctx`, not by the work actually
finishing. A deadline that fires mid-drain makes `Shutdown` return `ctx.Err()`
while a final flush or a stranded write is still in flight; that write may
still land, but `Shutdown` returning gives you no way to know whether it did.
Only a `nil` return means every wait actually resolved by the work completing
rather than by the clock running out. See "What adapters must now tolerate"
below for the independent things that can produce that deadline error.

**Why "handed to the adapter," not "the adapter accepted it."** The observer
that performs a commit's write — whether the room's normal persistence worker
or, for a straggler, the committing goroutine itself via `persistStranded` —
has no caller to report a failure to: an adapter error or a recovered panic is
logged and the write is abandoned right there, never surfaced through
`Shutdown`'s return value (see `persistStranded`'s own doc: "Errors are
logged, not returned"). That is exactly why the guarantee cannot say
"succeeded" — a `nil` `Shutdown` return tells you every in-scope commit's
write attempt completed without being abandoned mid-flight, and nothing about
whether the adapter itself accepted it. A caller who needs that stronger
property has to get it from the adapter directly: its own error/logging
surface, or a read-back via `LoadDoc`/`Compact`.

**Why the guarantee is still not losslessness.** **`Shutdown` is not lossless
and cannot be made so.** A transaction that *begins* committing after `Shutdown`
has observed its last in-flight write is not covered: the producer is code
holding a `*crdt.Doc`, which the server cannot join. Peer read loops are joined
since v1.62.0: `Shutdown` waits, bounded by its `ctx`, for every `ServeHTTP`
call in progress. Under the precondition above, and when that wait ends
before `ctx` expires, no peer commits after it.

### What adapters must now tolerate

- **A `StoreUpdate` arriving late in, or just after, `Shutdown`.**
- **A blocking `StoreUpdate` costing the caller its deadline.** Because the
  final flush runs under `context.Background()`, an adapter that never returns
  wedges that room's worker at exit and `Shutdown` returns
  `context.DeadlineExceeded` where it previously returned `nil` — by discarding
  your data. The honest error replaces a silent lie, but it is a behaviour
  change if you have a `Shutdown` deadline.
- **A second, unrelated cause of that same `DeadlineExceeded`:** a *sustained*
  producer. `Shutdown` waits for the in-flight commit count to reach zero, and
  that count covers every committing goroutine, not only the ones performing a
  write themselves. Code that holds a retained `*crdt.Doc` and commits in a
  tight loop can keep it above zero for as long as it runs, so `Shutdown` burns
  its whole deadline with no wedged adapter anywhere. Stop your writers, not
  just your connections, if you want `Shutdown` to return early.
- **A third cause of that `DeadlineExceeded`:** a connection that does not
  finish. `Shutdown` waits for every `ServeHTTP` call in progress, and so for
  every hook it calls (`Authorize` or `AuthFunc`, `OnLoadDocument`,
  `OnFirstPeer`, `OnTokenAuth`, `OnPeerUpdate`, `OnStateless`, `OnLastPeer`,
  `OnUnloadDocument`), for an adapter `LoadDoc` of a room the connection
  loads, and for a relay `RoomActivated` or `RoomDeactivated` call that the
  connection started before `Shutdown` began. One that blocks holds `Shutdown`
  until it returns or `ctx` expires. Before v1.62.0 `Shutdown` returned `nil`
  while they still ran.
- **Writes for a room the server already considers gone.** Nothing calls
  `doc.Destroy` on teardown, so a caller that retains the `*crdt.Doc` (from
  `GetDoc`, or from an `OnLoadDocument` hook) keeps its persistence observer
  alive and its later commits are written directly — indefinitely. Before
  v1.49.0 those commits were silently dropped.
- **`Compact` overlapping a `StoreUpdate` for the same room NAME.** The
  provider serialises `Compact` with `StoreUpdate` per room *instance*, not per
  name, and the point above widens that window. If your `Compact` mutates state
  keyed by name, serialise inside the adapter. Every store this repo ships
  behind `LegacyAdapter` already does, each serialising its writers under a
  single mutex: `persistence.MemoryPersistence` and `persistence.FilePersistence`
  do so for every operation, reads included; `persistence/sqlite`'s reads are
  deliberately lock-free instead and consistent by other means, but its
  `Compact` and `AppendUpdate` are both writers serialised under its own
  mutex — the property this section actually relies on.

Straggler writes also bypass coalescing, auto-versioning and compaction, and
they delay that update's relay fan-out, except under `StoredAck`, whose
persistence observer runs after the relay's. All of this is scoped to room retirement — except the retained-`*crdt.Doc` case,
which is not.
