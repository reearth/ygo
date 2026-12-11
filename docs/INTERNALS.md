# Internals

Deep-dive reference for contributors working on the CRDT core, encoding layer, or wire protocol.

> **Note**: Since v1.0, several mechanisms shipped that aren't covered here — pending-structs for out-of-order delivery, structured logging, per-peer broadcast queues, context-aware sibling methods, the panic-safe transaction contract. See [CHANGELOG.md](../CHANGELOG.md) for the per-release picture.

## VarUint encoding

Each byte contributes 7 bits of data. The MSB is a continuation flag: `1` means another byte follows, `0` means this is the last byte. Bits are packed least-significant-first.

```
Value 300 (binary: 100101100)

Byte 0: 1_0101100  (bits 0-6, continuation=1)  → 0xAC
Byte 1: 0_0000010  (bits 7-13, continuation=0) → 0x02
```

Go implementation note: a simple loop shifting right by 7 each iteration, ORing `0x80` on all but the last byte, matches the lib0 JS behaviour exactly.

**Overflow guard:** reject inputs requiring more than 8 bytes (> 53 significant bits) with `ErrOverflow`. JavaScript's `Number` type cannot represent integers beyond 2^53 safely, so the protocol never sends larger values.

## VarInt encoding

Signed integers are ZigZag-encoded before being written as VarUint:

```
encode: (n << 1) ^ (n >> 63)
decode: (n >> 1) ^ -(n & 1)
```

This maps small negative numbers to small positive numbers, keeping the wire representation compact.

## UpdateV1 binary layout

```
Update = numStructs:VarUint
         [struct...]
         deleteSet

struct =
  client:VarUint  clock:VarUint
  info:uint8                      // content type tag + flags
  [content fields...]             // varies by content type
  hasParentSub:bool (from info)
  parentSub?:VarString
  origin?:  client:VarUint clock:VarUint
  originRight?: client:VarUint clock:VarUint

deleteSet =
  numClients:VarUint
  [client:VarUint numRanges:VarUint [clock:VarUint len:VarUint]...]
```

The `info` byte encodes:
- bits 0–4: content type (0=deleted, 1=JSON, 2=binary, 3=string, 4=embed, 5=format, 6=type, 7=any, 8=doc)
- bit 5: has left origin
- bit 6: has right origin
- bit 7: has parent sub (map key)

## UpdateV2 binary layout

V2 groups structs by client and uses differential clock encoding:

```
Update = dsClock:VarUint          // used internally; 0 for standard updates
         numClients:VarUint
         [clientBlock...]
         deleteSet (same as V1)

clientBlock =
  client:VarUint
  numStructs:VarUint
  firstClock:VarUint              // absolute clock of first struct
  [struct...]                     // clocks are implicit (sequential)
```

Because structs within a `clientBlock` are consecutive, there is no need to repeat the client or clock fields. This is the primary source of compression.

## StateVector binary layout

```
numClients:VarUint
[client:VarUint clock:VarUint]...
```

`clock` is the highest integrated clock for that client (i.e., all items up to and including `clock` have been applied).

## Sync message binary layout

All sync messages share a two-byte header before the payload:

```
messageType:VarUint (0=SyncStep1, 1=SyncStep2, 2=Update)
payload:VarBytes
```

- **SyncStep1 payload:** encoded StateVector
- **SyncStep2 payload:** encoded UpdateV1 (missing items + full DeleteSet)
- **Update payload:** encoded UpdateV1 or V2

## Awareness message binary layout

```
numClients:VarUint
[client:VarUint clock:VarUint state:VarBytes(json)]...
```

`state` is a JSON-encoded object (`null` signals that the client has disconnected and its entry should be removed).

## YATA integration — formal description

Given a set of items with a total order on IDs `(client, clock)`, the integration rule for a new item `i` with `origin = L` and `originRight = R` is:

1. Start scanning from the item immediately right of `L` (or the list head if `L` is nil).
2. For each candidate item `c` encountered before `R`:
   - If `c.origin` is to the **left** of `L` in the list, stop — insert `i` before `c`.
   - If `c.origin == L` and `c.client < i.client`, skip `c` (it has priority).
   - Otherwise stop.
3. Insert `i` at the current position.

**Why `originRight`?** If `L` is deleted before `i` arrives, a single-origin approach would have no anchor. `originRight` provides a fallback: scan forward until `R` is found, then apply the rule above relative to the reconstructed position. This is the key correctness property that distinguishes YATA from simpler list CRDTs.

## Struct merging at transaction end

When a transaction closes, ygo merges neighbouring structs of one client as Yjs's `cleanupTransactions` does: each struct the transaction deleted with its neighbours, and each struct it added (or split) with the struct on its left, which can come from an earlier transaction. Two structs merge when they encode as one: two GC structs, or two items that are neighbours in the list with consecutive clocks, where the right one's origin is the left one's last ID, with the same right origin, deleted state and move, neither redone, and both string, `Any`, JSON or deleted content of one kind. This keeps the linked list and the encoded state as short as Yjs's for typing and deleting one character per transaction. ygo does this in one forward pass per client: whether two neighbours merge does not depend on the merges around them, and every change that makes two neighbours mergeable (adding, deleting or splitting a struct) puts the pair among the pairs that transaction tries. A change of `MovedBy`, which Yjs does not have, is the exception: a pair it makes mergeable stays apart until a later transaction tries it.

## LRU position cache

Linear search through the linked list to find index `n` is O(n). `abstractType` embeds a fixed-size array of 80 `(cumulativeIndex → *Item)` entries. `leftNeighbourAt` finds the cached entry with the largest index ≤ the requested position and resumes scanning from there, giving O(1) amortised cost for sequential and nearby insertions.

The cache is invalidated (cleared) only when an item is inserted in the **middle** of the list (`item.Right != nil`). End-appends (`item.Right == nil`) leave all existing entries valid and skip the invalidation, which is the critical optimisation for the sequential-typing workload in the B4 benchmark.

## Garbage collection walk

When GC is on (the default; `crdt.WithGC(false)` turns it off), `RunGC` uses a two-pass algorithm:

**Pass 1 — tombstone replacement:** Walk every client's items in the `StructStore`. For each deleted item whose content is not already `ContentDeleted`, replace it with `ContentDeleted{Len: item.Content.Len()}`. This frees memory for the original content (strings, binaries, etc.) while preserving the item's position in the list so other items' `Origin` pointers remain valid. If the item holds a nested type, every item under that type, at any depth, becomes a GC struct (no parent and no origins) and the type is left empty, as Yjs `ContentType.gc` does. Pass 1 runs on every client before pass 2.

**Pass 2 — tombstone merging:** Scan the per-client slice in `StructStore`. Adjacent `ContentDeleted` items that are contiguous in both the linked list (`prev.Right == item`) and clock space are collapsed into a single item, reducing list length. So are neighbouring GC structs with consecutive clocks, as Yjs `GC.mergeWith` merges them.

GC does not look at snapshots. A snapshot can restore a state only while the content it needs is not yet collected, so a document whose history must stay restorable runs with `crdt.WithGC(false)`.

## Known divergences from JS reference

- **ClientID range:** ygo generates client IDs using `rand.Uint32()` (32-bit), while the JS reference uses `Math.random() * 2^32` (also 32-bit effective range). IDs are encoded as VarUint on the wire; the 53-bit limit imposed by `ReadVarUint` is never exceeded.
- **`OnUpdate` callback:** ygo passes `(update []byte, origin any)` — the incremental binary update is included. The JS `doc.on('update', handler)` also receives the update bytes; this matches that behaviour.
- **`OnCommit` and `EncodeStateAsUpdateWithSeq`:** ygo additions with no Yjs counterpart. JS runs one transaction at a time, so its update events arrive in commit order. ygo fires observers after the document lock is released, so concurrent commits can reach them out of order; the sequence number restores that order.

Any other divergence is a bug. The `TestCompat_*` suite is the authoritative check.
