# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [1.73.0] — 2027-01-03

Carried from #340, #387 and #388, by @sjawhar.

### Added

- **`crdt`: `ErrPendingCap` marks an update refused because too much of it must wait
  for missing edits** (`WithMaxPendingItems`, `Server.MaxPendingItems`). Such an
  update leaves the document unchanged, and a retry can succeed once the missing
  edits arrive. The rest of it is not read, so it can still turn out to be damaged.
  The error also matches `ErrInvalidUpdate`, as before. (#388)
- **`crdt`: `ParseUpdateMeta` and `ParseUpdateMetaV2` return the clocks an update
  starts and ends at for each client**, without applying it, as Yjs
  `parseUpdateMeta` does. (#387)

### Changed

- **`crdt`: `EncodeStateVectorFromUpdate` and `EncodeStateVectorFromUpdateV2` count
  only what an update holds from a client's first edit on, without a gap, as Yjs
  does.** They returned the end of the client's last struct even when earlier ones
  were missing, so a peer asked for the rest with that state vector was never sent
  them. A full state gives the same result as before. For the clocks an incremental update ends at, use
  `ParseUpdateMeta`. (#340)
- **`crdt`: an update whose structs do not all decode changes nothing, as in Yjs.**
  The structs before the error could stay in the document and be sent to other
  peers. (#340)
- **`crdt`: an update holding a shared type of a kind Yjs does not have is refused
  with `ErrInvalidUpdate`.** ygo stored it as an array and relayed it to browsers,
  where Yjs throws on it. The bundled stores still load a room that holds one.
  (#340)
- **`crdt`: the errors of an update the pending cap refuses are no longer
  `ErrInvalidUpdate` itself.** Compare with `errors.Is`, not `==`. (#388)

### Fixed

- **`crdt`: an update cut short inside its delete set keeps the deletions before the
  cut, as Yjs does.** It kept the insertions and none of the deletions. The apply
  still returns an error. (#340)
- **`crdt`: decoding a delete set takes memory in proportion to its size.** A
  delete set of 1 MiB could allocate up to 100 times that. (#340)
- **`crdt`: attribution data with clocks or client IDs that add up past 2^64 is
  refused.** `DecodeIDSet`, `DecodeIDMap`, `DecodeContentIDs` and
  `DecodeContentMap` wrapped around and named edits the data did not. An `IDMap`
  client ID past 2^55-1, the largest a document accepts, is refused too. (#340)

## [1.72.1] — 2027-01-02

### Fixed

- **`crdt`: 32-bit builds no longer misread a struct longer than 2^31-1.** The V1
  decoder cut the length to 32 bits, so a deleted run of 2^32+5 was read as 5, and
  one of 2^31 as negative. It now returns `ErrInvalidUpdate`, as the V2 decoder
  does. A skip that long keeps its full length. Deleted runs and GC structs are
  no longer joined into one longer than 2^31-1, which gave the document a wrong
  state vector and made `CloneDoc` fail. 64-bit builds are not affected.
- **`crdt`: 32-bit builds no longer cut three other numbers in an update to 32
  bits.** A move with a target length of 2^31 left a document whose own state could
  not be loaded, and one of 2^32+1 gave a different order than on 64-bit builds.
  In V2 updates, a key clock of 2^32 was taken for the first key, and a string
  length of 2^32+1 was read as 1. All three now give the same document as on
  64-bit builds.

## [1.72.0] — 2027-01-02

### Added

- **`provider/websocket`: `Server.PeerWriteTimeout` sets how long one message to a
  peer may take to send.** It was fixed at 10 seconds. That covers the whole
  message, so a peer on a slow link was dropped while it was still reading the
  room's state, and again on every reconnect. Zero, the default, or a negative
  value keeps 10 seconds. Clients have a limit of their own, which the README lists.
  By @sjawhar (#389).

### Fixed

- **`provider/websocket`: a peer that closes its connection while a write to it is
  stuck leaves its room within about a second.** It stayed, with its presence and
  its connection slot, until the write timed out.
- **`crdt`: a document holding a deleted run longer than 2^31-1 can be cloned and
  written as V2.** V1 accepts such a run up to 2^53, as Yjs does, but the V2
  decoder refused it. So `CloneDoc` failed, and `EncodeStateAsUpdateV2` and
  `UpdateV1ToV2` wrote bytes that ygo could not read back. One forged update of a
  few bytes is enough to put a document in that state.

### Documentation

- **`provider/websocket`: how to refuse content by kind**, such as embeds, before the
  room applies, stores or relays it: `ExampleServer_refuseByContent` and a README
  section. The need was raised by @sjawhar (#393).

## [1.71.0] — 2027-01-02

### Changed

- **`encoding`, `crdt`: a number read from an update is never a `float32`.** lib0
  sends a number that fits a 32-bit float in four bytes (Any tag 124), and ygo
  returned it as a Go `float32`. `ReadAny`, and everything that reads a decoded
  value, such as `YMap.Get`, `YArray.ToSlice` and text attributes, now return the
  `float64` that it holds. Code that asserts `v.(float32)` on such a value must
  use `v.(float64)`. A `float32` you store yourself stays one in the document that
  stored it, and reads as a `float64` on a replica and after a reload. The bytes
  ygo writes for a Go value have not changed.

### Fixed

- **`crdt`: a number Yjs wrote no longer prints as another number.** `ToJSON`, XML
  attributes and the mobile JSON getters printed the millisecond timestamp
  1718999973888 as 1719000000000, 26 s off, and 2^40 as 1099511600000. The stored
  value was right, so documents need no repair. By @sjawhar (#396, closes #289).
- **`crdt`: a document of more than 1,048,576 structs can be loaded.** Every
  decoder refused an update past that count as `ErrInvalidUpdate`, so a large
  document's own state could not be applied, merged, converted or diffed: a
  room could not reload it and `provider/client` and the mobile client could not
  join. An update may now hold as many structs as it has bytes, and 1,048,576
  whatever its size. The same bound replaces the fixed one on delete ranges and
  on the values of one array insert, which V2 refused past 1,048,576 (#471).
- **`crdt`: a state vector or snapshot of more than 1,048,576 clients decodes.**
- **`crdt`: `CloneDoc` has no struct limit**, since it reads only what it wrote.
- **`crdt`, `encoding`: a value holding an array or object of more than 100,000
  elements loads again.** `YMap.Set` and the array inserts took such a value, but
  every decoder refused it, so the document's own state could not be applied,
  merged or cloned, and a state Yjs wrote with one could not be read. The error
  named nesting depth, not the count. The count is now bounded by the bytes left
  in the update, and no more than 100,000 elements are allocated before any is
  read.

### Documentation

- **`provider/websocket`: how to refuse an update by its result**, such as the
  size of what the document would render to, before the room applies, stores or
  relays it: `ExampleServer_refuseByResult` and a README section. It uses
  `OnPeerUpdate` and `CloneDoc`. The need was raised by @sjawhar (#405).
- **`crdt`: how to watch a document's size as it grows**, parked structs included,
  without encoding it after each update: `ExampleDoc_StructCount` and a README
  section. The need was raised by @sjawhar (#394, #395).

### Known limits

- V2 run-length encoding can fit more than 1,048,576 structs in fewer bytes than
  that, for example two map keys set in turn, or an array built by prepending and
  then cleared. Such a V2 update is still refused, as its size cannot tell it
  from a hostile one. The V1 encoding of the same document applies.

### Security

- **A hostile update can use much more memory and time than before.** The fixed
  cap also bounded what one update could cost. A V1 update can now allocate
  about 180 times its size, and most of that can stay in the document: 11 GiB
  for a 64 MiB message. A V2 update past 1 MiB can take about 700 times its size;
  a smaller one could already claim 1,048,576 structs in a few bytes and take
  hundreds of MiB, and still can. The bundled providers decode V1 only. If untrusted peers can connect, lower
  `Server.MaxMessageBytes` and `Server.MaxUpdateBytes` (64 MiB by default) to
  what your documents need, and set `Server.MaxIntegrateScan`, which has no
  bound by default, to stop an update that is slow to integrate.

## [1.70.1] — 2027-01-01

### Fixed

- **`provider/websocket`: servers joined by a relay no longer diverge when one
  relays what another was waiting for.** A server can hold back (park) its own
  peer's edit until an earlier one arrives. When that earlier edit came through
  the relay, the server took the whole commit for an echo and never published the
  edit it had held, so the other servers went without it, and without everything
  that depends on it. It now publishes any commit that holds more than the relay
  delivered. Concurrent edits that overwrite each other, such as `YMap.Set` on one
  key from several servers, also cause extra publishes, which the others already
  hold and ignore: up to one per other server for each such edit.
- **`provider/websocket`: a relayed update larger than `MaxUpdateBytes` now
  reaches the server's own peers.** The room had already applied it, so the peers
  stayed behind the room until they synced again.
- **`provider/websocket`: with `Doc.SetParkedOutOfState(true)`, a peer that joins
  while the room has parked content now gets that content when it lands.** The
  state the joiner was sent leaves it out, and only the update that filled the gap
  was sent on. Every peer, the sender included, now gets the commit itself.

Thanks to @sjawhar, whose #417 led to the first two.

## [1.70.0] — 2027-01-01

### Added

- **`crdt`: `HeldStructsDifferV1(doc, update, client, from)` tells a second
  writer from a resend.** When two documents write under one client ID, an apply
  skips the second one's edits at clocks the first already used, without an
  error. This reports whether an update differs from what the document holds at
  the same clocks. Call it after the apply. It does not repair the clash, and it
  cannot see one in content already deleted or collected, so false is not proof that
  nothing was lost. By @sjawhar (#416), for the client ID
  part of #482.

### Changed

- **`provider/websocket`: a close with a code can take longer to finish.** A peer
  that does not answer the close frame stays in its room for up to 5 s, and its
  socket, its `MaxConnections` slot and its `ServeHTTP` call can last about 10 s
  more. `Shutdown` and a forced `CloseRoom` do not wait for it, unless a hook is
  blocking its read loop, which they wait for as before. A peer in such a hook
  stays in its room until the hook returns.
- **`crdt`: `UndoManager.OnStackItemAdded` callbacks can run at the same time**
  when transactions run concurrently, since they no longer run under the
  manager's lock. They also see the stacks settled, as in Yjs: an edit that
  clears the redo stack has cleared it by then.

### Fixed

- **`provider/websocket`: a peer that is still sending receives the close
  code.** The server closed the socket right after the close frame, and input
  that arrived then reset the connection and discarded the frame. The peer saw
  1006, which clients answer by reconnecting, even where the code tells them to
  stop. The server now waits for the peer's own close frame, as RFC 6455 asks.
  This covers refusals from `OnPeerUpdate`, failed authentication, malformed sync
  messages, cancel causes, `AckLimitClose` and permanent store failures. A frame
  over `MaxMessageBytes` no longer resets the connection either. By @sjawhar
  (#406).
- **`crdt`: an `OnStackItemAdded` callback may use its `UndoManager` and edit the
  document.** Any call to the manager, or an edit to a type in its scope,
  deadlocked, and every later call on that manager then blocked too (#409, item 2
  of #408).
- **`crdt`: checking whether a document holds an update no longer builds the
  update's values.** `DocContainsUpdateV1`, `DocContainsUpdateV1Seq`, and the held
  check of `ApplyUpdateV1Held`, `ApplyUpdateV1With` and `ApplyUpdateV1Seq`, decoded
  it whole. A 63 MiB frame of small maps allocated about 5.8 GiB, and a read-only
  peer could send one. The check now reads only clocks and deletions, and is 3 to
  8 times faster on the documents we measured. Thanks to @sjawhar, whose #416
  pointed at the cost.

## [1.69.1] — 2026-12-31

### Fixed

- **`provider/websocket`: peers that join a room together no longer block its
  writers until all of them are answered.** Each SyncStep1 was answered with an
  encode of its own under the document lock, and a writer waited behind them
  all. Peers that ask for the same state at the same time now share one encode,
  and a room encodes one answer at a time, so writers get the lock in between.
  With 200 peers joining a document of 300,000 structs at once, the longest
  write went from about 1.1 s to about 10 ms. An answer still holds everything
  its peer sent before asking. Thanks to @sjawhar, whose #386 pointed at the cost
  of these answers.

## [1.69.0] — 2026-12-31

### Added

- **`crdt`: `CloneDoc(src, opts...)` copies a live document, as Yjs 14's
  `cloneDoc` does.** The copy shares nothing with `src` and also parks what `src`
  has received but cannot integrate yet, even past the copy's own
  `WithMaxPendingItems`. It runs no format cleanup, so it keeps the markers `src`
  holds. Options, settings and observers are not copied, and a subdocument
  arrives empty. Thanks to @sjawhar, who
  proposed copying a document in #420.

### Fixed

- **`crdt`: `YXmlFragment.ToXML` and `YXmlElement.ToXML` are safe beside edits.**
  They walked the children and read the attributes without the document lock, so
  a transaction in another goroutine could race with them, mix two states in the
  output, or end the process with Go's "concurrent map iteration and map write".
  They now hold the read lock for the whole call, as `YText.ToString` does, and
  must not be called from inside `Transact`, nor from a `YArray.ForEach`,
  `YMap.ForEach` or `YText.WalkFormatting` callback. Those already deadlocked for
  a tree with text in it (in a callback, once another goroutine waited to write),
  and now do for one without.
- **`crdt`: a number that arrived in a V2 update as a 32-bit float keeps its
  value in V1.** In an embed or a format value it was written as the shortest
  text of the 32-bit float, so 4294967296 became 4294967300.
- **`crdt`: the comments on `EncodeStateAsUpdateWithSeq` and
  `SetParkedOutOfState` now say that the option applies to that encode too.**
- **`provider/websocket`: the comment on `PersistenceAdapter.StoreUpdate` now
  says that a nil error means the update is stored,** which `Server.StoredAck`
  relies on.

## [1.68.1] — 2026-12-30

### Changed

- **`provider/websocket`: a SyncReply (tag 4) that carries a SyncStep1 is now
  answered.** The server sends the sender a SyncStep2, as Hocuspocus does. Unlike
  Hocuspocus, it sends no SyncStep1 back, as for Sync (tag 0). Read-only peers
  are answered too, as they are for Sync.

### Fixed

- **`provider/websocket`: a SyncReply that carries a SyncStep1 is no longer
  relayed.** It went to every other peer in the room, and each answered by
  sending the server its content. Reported by @sjawhar (#423).
- **`awareness`: unsubscribing from `OnChange` or `OnUpdate` now removes the
  callback.** It was only marked inactive, so an `Awareness` that outlives its
  subscribers kept every callback, with all it captured, and walked them all on
  every event.
- **Removing from a long-lived list now frees what it removed.** The list's
  backing array still held the last element until something overwrote it. This
  covers unsubscribed document, type and client status callbacks, search
  markers (which could keep a deleted run of an array in memory), deleted
  snapshots and rolled-back updates in `MemoryPersistence`, and updates a relay
  lane has sent. By @sjawhar (#422).

## [1.68.0] — 2026-12-30

### Added

- **`provider/websocket`: `PersistenceAdapterLoadContext`.** An optional
  extension to `PersistenceAdapter`. An adapter that implements it loads a room
  with `LoadDocContext(ctx, room)` instead of `LoadDoc`, where `ctx` is that of
  the call that created the room: a peer's request, or the `ctx` given to
  `Server.Apply` or `Server.Inject`. One load serves every caller that waits for
  the room, so an error it returns, a cancellation included, fails the load for
  all of them, and the next call loads the room again. `ResidentAdapter`'s
  `LoadResident` takes precedence. Adapters without it load with `LoadDoc`, as
  before. By @sjawhar (#425).

### Changed

- **`crdt`: child edits of an attached `YXmlFragment` or `YXmlElement` no
  longer walk the whole child list.** `Len` reads the maintained length, and
  `Insert` and `Delete` use the search markers `YArray` uses. Appending 8,000
  children one at a time in one transaction took 233 ms and takes 2.4 ms; random
  inserts and deletes gain too. The encoded output is unchanged. By @renbudeOVO
  (#485), for the performance part of #482.
- **`crdt`: `Doc.IndexOf` gives an XML child the index `Children` lists it at**
  when a peer moved it through a `YArray` of the same root name. It gave the
  array's index, or reported the child as moved away.

### Fixed

- **`provider/websocket`: a panic in a room's persistence worker no longer
  ends the process.** A merge that panics counts as a failed merge: the batch is
  stored update by update and the room stays open. Panics in adapter calls were
  already treated as failed calls. Any other panic in the worker ends that room
  instance as `ErrStorePermanent` does: its unstored batch is dropped unanswered,
  its peers are closed with 4205, and an on-demand flush it was serving is
  answered. By @jpease (#488), like the next two entries and the last.
- **`provider/websocket`: a panic while a peer's answers are sent under
  `StoredAck` no longer ends the process.** At the peer's `MaxAckDelay` deadline,
  or as its writer resumes a blocked queue, only that peer is closed, with 4205,
  and its answers are dropped. An answer already sent is not counted out of
  `Server.PendingAcks` twice when `OnAckEvent` and the logger both panic.
- **`awareness`: a panic while applying an update releases the lock.** A panic
  in an `ApplyOptions.Admit` callback left it held, and every later call on that
  `Awareness`, a room's teardown included, blocked for good. Entries applied
  before the panic stay applied and are not announced.
- **`crdt`: parked delete ranges keep no memory for their peak.** Ranges that a
  later update joined into one left the count `WithMaxPendingItems` limits, but
  their array stayed. A peer could repeat that for one made-up client after
  another and hold memory past the limit: 15.7 MB of updates held 64 MB in a
  room that reported 40 ranges, and now hold 22 KB. The maps beside them are
  released too. Adapted from @sjawhar's #427.
- **`provider/websocket`: closing a room, releasing a peer's answers and a
  peer's direct write unlock by `defer`,** so a panic there cannot leave the
  server's or a peer's lock held.

## [1.67.0] — 2026-12-27

### Added

- **`provider/websocket`: `Server.StoredAck`, a SyncStatus that means
  "stored".** With it, the SyncStatus 1 answering a peer's SyncStep2 or Update
  is sent only once the persistence adapter has stored what it answers, so a
  client that keeps an edit until it is answered 1 holds every edit no store
  holds yet. Answers keep the order of the peer's frames. An Update that parks
  on a missing predecessor waits until the room holds all of it; a SyncStep2 is
  answered for what the room integrated; a read-only peer's SyncStep2 waits for
  the stored state that holds it. `MaxPendingAcks` and `MaxAckDelay` bound
  what a peer may have waiting and `MaxParkedAckBytes` what a room may, closing
  the peer with `AckLimitClose`; `OnAckEvent` and `Server.PendingAcks` report the queues.
  Under `StoredAck` a load whose `OnLoadDocument` changes the document fails, and
  `PersistLocalOnly` is ignored, since an answer may rest only on what this
  server stored itself. By @jpease (#479), like the next four entries.
- **`provider/websocket`: `ResidentAdapter`, persistence calls that name the
  room instance.** An optional `PersistenceAdapter` extension. The server calls
  its `LoadResident`, `StoreResident` and `CompactResident` instead of
  `LoadDoc`, `StoreUpdate`/`StoreUpdateContext` and `Compact` on every path,
  each with the document of the instance the data belongs to: the pointer
  `OnLoadDocument` and `OnRetainedBatch` receive. An adapter can then tell a
  room's older instance, still storing or compacting, from the one loaded after
  it under the same name. Under `StoredAck` a load whose `LoadResident` changes
  the document fails. Adapters without the interface are called as before.
- **`provider/websocket`: a failed store is retried on its own timer.** With
  `StoredAck` or `RetainedRetryFirst` set, a retained batch (and on the strict
  path, the failed update and those behind it) is stored again after
  `RetainedRetryFirst`, doubling up to `RetainedRetryMax`, instead of only on
  the room's next update; meanwhile new updates join the batch without arming
  the coalescing timers. `Shutdown`'s final store retries until its context
  ends. A room whose last-peer flush failed becomes idle, or is evicted in
  eager mode, once the retry stores it. `OnRetainedBatch` reports when a room
  instance starts and stops holding an unstored batch, including when it is
  evicted with one.
- **`provider/websocket`: `ErrStorePermanent`.** A `StoreUpdate` or `Compact`
  error wrapping it drops the room's batch and closes that room instance and
  its peers, with the `*PeerClose` the error wraps. Nothing more of the instance
  is stored, commits made after its worker retired included.
- **`crdt`: `ApplyUpdateV1Seq`, `DocContainsUpdateV1Seq` and
  `Doc.CommitSeq`.** They report, under the apply's or the read's lock, the
  commit number (see `OnCommit`) that covers an update, and whether anything of
  it is left parked. `ApplyUpdateV1Seq` takes `ApplyOptions`, as
  `ApplyUpdateV1With` does, so `Server.MaxIntegrateScan` bounds a peer's
  update under `StoredAck` too.
- **`provider/websocket`: `Server.OnPeerSend`** is asked about each message
  about to be queued for one peer and may hold it until a channel closes, for
  example until an update is in the embedder's database. Held messages keep their
  order and count against `PeerWriteQueueSize` and `PeerWriteQueueBytes`;
  awareness, Pong and Auth answers may pass them. It cannot be combined with
  `SlowPeerResync`. By @sjawhar (#461).
- **`provider/websocket`: `Server.OnPeerJoin` and `Server.OnPeerLeave`** run
  once for each peer that joins and leaves a room, with a `PeerInfo` naming the
  room, the peer and its `Identity`. `OnFirstPeer` and `OnLastPeer` report only
  a room's first join and last leave. By @sjawhar (#437).
- **`provider/websocket`: `ConnectionConfig.AwarenessWhileReadOnly`** applies and
  relays the awareness of a read-only peer, as Hocuspocus does, so a viewer's
  cursor shows. Off by default; the peer still cannot change the document. By
  @sjawhar (#464).
- **`crdt`: `Doc.ItemsFromUpdateV1`, `Doc.Item` and `Doc.IndexOf`** inspect items
  without changing the document: what an update would insert and into which
  type, one stored item with its neighbours, and an item's position in its
  parent. A server can use them to check an update against a user's permissions
  before applying it. By @4nd3r5on (#431).

### Fixed

- **`provider/websocket`: the presence of a node's last peer no longer stays on
  the other nodes.** The room was evicted, and its relay subscription dropped,
  before the removal was published, so with `RoomIdleTimeout` 0 the other nodes
  kept showing that peer. The presence is now removed first when a peer leaves,
  so `OnLastPeer` no longer sees it.
- **`provider/websocket`: a token that makes a connection read-only removes the
  presence it had published.** The peer could no longer update or remove it, so it
  stayed frozen until the peer disconnected.

### Security

- **`crdt`: a small update can no longer make a document keep a large amount of
  memory by cutting many emoji in half.** Each cut inside a surrogate pair copies
  the rest of the run, and the next small piece kept that whole copy alive. A
  27 KB update to a run of 8,192 emoji retained 180 MB, growing with the square
  of the run's length. It now retains under 3 MB. The document and its encoded
  updates are unchanged.

## [1.66.0] — 2026-12-27

### Added

- **`provider/websocket`: `Server.CancelRoomCloseWaits`** lets
  `CloseRoomContext` and `CloseRoomWithinContext` stop waiting for peers,
  persistence and cleanup when their context ends. Off by default. `Shutdown`
  waits for the cleanup of rooms such a call removed. By @sjawhar (#477).

### Fixed

- **`crdt`: work on one map key no longer walks past the items of other keys
  (#473).** Applying an update that overwrites many keys of a large `YMap` was
  quadratic when the map had an `Observe` callback, or when another client had
  overwritten the same keys concurrently. The items of each key are now in a list
  of their own, as in Yjs, so `YMapEvent.Keys`, the conflict scan and undo only
  visit that key. By @state303 (#474), as are the next three.
- **`crdt`: concurrent map writes no longer spend `ApplyOptions.MaxIntegrateScan`
  on unrelated keys (#473).** A valid update that overwrote many contested keys
  of a large map could be refused with `ErrIntegrateScanBudget`.
- **`crdt`: undo no longer restores an XML child as an attribute value.** Undo
  could place a restored child right after an attribute of its element, and other
  peers then lost the child, and sometimes the attribute.
- **`crdt`: attributes that Yjs sets on a `Y.Text` no longer count as text.**
  They added to `YText.Len` and shifted positions, and text inserted next to one
  was lost on other peers.
- **`crdt`: less text is lost when two sessions use the same client ID.** If
  the start of an insert used clocks that the other session had used for a map
  key, the rest of the insert could be stored under the map, so it did not show.
  Other edits can still be lost, so client IDs must be unique per session.
- **`crdt`: appending items one at a time inside one `Transact` is no longer
  quadratic (#476).** A `YText.Insert`, `YArray.Insert` or `YArray.Push` at the
  end walked back over every item the transaction had already added, because none
  of them merge until it commits. 20,000 one-character inserts took 1.8 s and now
  take about 5 ms. The document and its encoded updates are unchanged.
- **`provider/websocket`: `BroadcastUpdate` stops waiting for a room to load
  when its context ends**, without cancelling the load. By @sjawhar (#477), as
  is the next.
- **`provider/websocket`: a force close while a peer is joining no longer calls
  the relay's `RoomDeactivated` before that room's `RoomActivated`**, which could
  leave the relay subscribed to a closed room. A room's teardown now releases
  only what that room activated, even if the room was replaced or the relay
  reattached.

## [1.65.0] — 2026-12-21

### Added

- **`crdt`: `Doc.StructCount` and `Doc.ClientCount`** report how many structs
  and clients a document holds, under the read lock and without allocating, so
  a server can see what a document will cost to encode before encoding it.
  Parked structs are not counted (`PendingStats` reports them). By @sjawhar
  (#383).

### Changed

- **`crdt`: `ApplyUpdateV1Landed` also returns the structs and delete ranges a
  failed apply left parked**, not only what it integrated, so a peer given that
  update parks what the document parks. `provider/websocket` relays it as
  before, and **`Server.Inject`** now broadcasts it to local peers when a
  relayed update fails partway, where it used to send nothing, whatever
  `MaxUpdateBytes` is, since the room already holds it. From @sjawhar's #340.
- **`crdt`: `WithClientID` panics for a client ID past 2^55−1**, the largest a
  V2 update can carry. Such a document already panicked in
  `EncodeStateAsUpdateV2`, and every decoder refused its updates. From
  @sjawhar's #340.

### Fixed

- **`crdt`: a re-sent parked struct parks once, as in Yjs.** A reconnecting
  peer re-sends structs a room already holds parked, and each copy parked
  again, so reconnects could fill `MaxPendingItems` with copies. A struct
  sent again now parks without the clocks the queue already holds at its start
  and end, and one the queue holds whole does not count toward the pending cap.
  From @sjawhar's #340.
- **`crdt`: an item that arrives with deleted content is deleted when it
  integrates**, and its range joins the transaction's delete set, as Yjs
  `ContentDeleted.integrate` does, so `OnUpdate` bytes, encoded state and
  snapshots carry the deletion. A V2 GC struct no longer adds its range to the
  delete set. From @sjawhar's #340.
- **`crdt`: a failed apply's landed update writes parked structs in clock
  order**, and the V1 encoder writes a struct an earlier one overlaps only
  from where that one ends, so no struct goes out at a clock it does not hold.
- **`crdt`: parking a struct in front of those parked before it no longer moves
  every parked span.** The pending queue's clock cover keeps its spans in blocks
  of at most 1,024, so a park moves at most one block's spans. Finding the
  block is a binary search, and a block that splits shifts the list of blocks,
  so both still grow with the queue, far more slowly.

## [1.64.0] — 2026-12-20

### Added

- **`crdt`: `ApplyOptions.MaxIntegrateScan` bounds one remote apply's
  conflict scans**, through the new `ApplyUpdateV1With` and
  `ApplyUpdateV2With`. YATA places an item by scanning right from its left
  origin, and an item that names an early left origin and no right origin
  scans to the end of the list, so a 10 KB update into a 40,000-item text held
  the document's lock for 2.3 s, and a 50 KB one for 11.5 s. Past the bound the
  apply stops partway with `ErrIntegrateScanBudget`, which wraps
  `ErrInvalidUpdate`: the document keeps what it integrated, `ApplyUpdateV1With`
  reports that part, and the same update sent again carries on from there. An
  item whose own scan passes the bound is refused on every send. A drain of the
  parked queue that passes what the apply left of the bound parks the rest
  without failing the apply, and a later apply with more of its bound left, or
  none, tries them again. Remote moves and subdocuments apply as before. By
  @sjawhar (#381).
- **`provider/websocket`: `Server.MaxIntegrateScan`** sets that bound for peer
  updates only. Relayed updates and stored state apply unbounded, so every node
  applies in full what the first one kept. A peer whose update passes it is
  sent a SyncStep1 so its client answers with the rest without a reconnect;
  the server asks again only once the peer has sent a SyncStep2, and a trip
  that landed nothing asks for nothing. Zero, the default,
  sets no bound.
- **`provider/websocket`: `Server.CloseRoomContext(ctx, name, force)`** is
  `CloseRoom` with a cancellable wait for a room that is still loading.
  Cancellation before the close starts returns `ctx.Err()` and leaves the room
  as it was. By @sjawhar (#375).

### Changed

- **`provider/websocket`: a caller waiting for another caller's room load can
  cancel.** `Apply`'s context, and a WebSocket upgrade request's, now also bound
  the wait for a room that another caller is loading; the shared load carries
  on. Cancellation still does not interrupt the caller that loads the room, or
  an `Apply` callback that has started. By @sjawhar (#375).

## [1.63.0] — 2026-12-16

### Added

- **`crdt.WithFormatCleanup(enabled)` and `Doc.SetFormatCleanup(enabled)`**
  turn off, for one document, the local transaction that follows a remote
  transaction changing formatted text and deletes the format markers it left
  redundant (Yjs `cleanupYTextAfterTransaction`). Those deletions are only safe
  once every peer receives them. A copy whose own updates reach no peer, such
  as a read-only mirror that renders its texts, integrates concurrent editors'
  changes in its own order, so its cleanup can delete a marker the editors keep
  and its text then renders differently from theirs, as in Yjs. With the
  cleanup off such a copy holds exactly the editors' state. The default is
  unchanged, and a root text that is never read runs no cleanup. By @sjawhar
  (#369).
- **`crdt`: `Doc.SetMaxPendingItems(n)`** sets the `WithMaxPendingItems` cap
  after construction, so stored state over the cap can load first.
  `provider/websocket` now loads a room's stored state uncapped and applies
  `Server.MaxPendingItems` once it is in. By @sjawhar (from #340).
- **`crdt`: `Doc.SetParkedOutOfState(on)` and `Doc.ParkedOutOfState()`** leave
  what a document holds parked, structs and delete ranges waiting for structs
  it lacks, out of `EncodeStateAsUpdateV1` and `EncodeStateAsUpdateV2`. Off by
  default, as Yjs carries them. On, a peer answered with the state holds
  nothing the document has not integrated, so a peer whose
  `WithMaxPendingItems` is lower than what the document has parked can still
  apply it. What is parked is kept, still drains when its gap fills, and
  `PendingStats` still counts it. A `provider/websocket` server turns it on for
  a room from `OnLoadDocument`. By @sjawhar (from #419).

### Fixed

- **`crdt`: an update over the pending cap is refused before it changes
  anything.** `WithMaxPendingItems` (`Server.MaxPendingItems`) was checked
  while the update integrated, so an update that would park items past the cap
  returned `ErrInvalidUpdate` after part of it had changed the document and
  told its observers, and `provider/websocket` still stored and relayed that
  part. The whole update is now checked against the room the queue has left
  before any of it integrates; a refused update changes nothing and fires no
  observer, `OnAfterTransaction` included, as for any apply that fails without
  changing the document (a malformed header, group framing or first struct
  too). An apply that fails after it changed something, such as an update cut
  short in its delete set, drains the pending queue on what it kept and tells
  its observers. By @sjawhar (from #340).
- **`crdt`: parked delete ranges are capped.** Delete ranges waiting for
  structs a document lacks had no bound, and every apply retried all of them,
  so a run of delete sets naming clocks nobody holds grew memory without limit
  and made each later update pay for it. The pending cap now also bounds parked
  delete ranges, separately from parked items, and an update that would grow
  them past it is refused before it changes anything. A client's parked ranges
  are retried only once its structs reach the lowest of them.
  `provider/websocket` loads a room's stored state, including what
  `OnLoadDocument` applies, before it applies the cap. **Compatibility:** a
  document's full state carries its parked ranges, so a peer whose cap is lower
  than the ranges a document has parked, such as a default `crdt.New()`,
  `provider/client` or `mobile` client joining a room whose stored state
  already holds more than 100,000, now refuses that state whole instead of
  applying it; raise that peer's `WithMaxPendingItems`, or call
  `Doc.SetParkedOutOfState(true)` on the room, to sync it. By @sjawhar (from
  #340).

### Performance

- **`crdt`: `UndoManager.Undo` and `Redo` no longer copy the stacks.** Each
  call copied the deletions of every remaining stack item for a map-key check,
  so undoing a whole stack of n items took O(n²) time. The check reads the
  stacks in place, as Yjs does, and copies them only when another goroutine
  edits, clears or undoes during the undo, so results do not change. An undo
  and redo pair with 10,000 stack items went from 95 µs and 660 KB to 2.3 µs
  and 4.8 KB (`BenchmarkUndoManager_UndoRedo`), the same as with 100 items. A
  transaction that merges into the newest stack item no longer copies that
  item's deletions, and a stack item that `Undo`, `Redo`, `Clear` or a new
  edit removes is no longer kept alive by the stack's backing array. By
  @sjawhar (#367, closes #281).

## [1.62.1] — 2026-12-15

### Fixed

- **`provider/websocket`: a reload after `CloseRoom` no longer misses edits
  the old room had yet to store.** A forced close removed the room before
  closing peers that joined during its flush, and any close removed it even
  when its flush failed, leaving the old persistence worker to store the rest
  on exit. A reload of the room in that window read the store first, so the
  new room came up without those edits. A load of that room now waits for the
  old worker to exit. While peers' updates are being applied, a force close
  closes the room's peers, waits for them to finish the message each is
  handling and flushes again before it removes the room, and a peer's update
  that arrives once the room is removed is refused, as the close already drops a closed peer's unread input. Closes
  that store everything before removing the room, and every other eviction,
  are unchanged (#455).

## [1.62.0] — 2026-12-15

### Added

- **`provider/websocket`: `Server.OnTokenAuthContext`, `OnTokenAuth` with the
  connection's context.** The hook receives a context derived from the
  `r.Context()` that `ServeHTTP` served the connection on, with the values the
  embedder put on it, so it can tell apart two connections to one room that
  send the same token. It is cancelled when the server closes the connection
  (`Shutdown`, a forced `CloseRoom`, a failed write) or `ServeHTTP` returns. It
  is called in place of `OnTokenAuth` when both are set; `OnTokenAuth` alone
  behaves as before. By @sjawhar (#351).
- **`provider/websocket`: `Server.PeerWriteQueueBytes` bounds the bytes
  waiting in a peer's write queue.** `PeerWriteQueueSize` bounds that queue in
  frames only, and the server answers each SyncStep1 with the room's full
  state on the sender's own queue, so a peer that sent SyncStep1 and never
  read made the server keep up to 512 copies of the document. With the budget
  set, once the frames waiting for a peer reach it, the next frame closes the
  peer, whatever `SlowPeerPolicy` is set, logged at Warn as
  `peer queued bytes over budget`. The frame that crosses the budget is queued
  whatever its size, and the connect handshake is not counted, so set it above
  the largest room state. Zero, the default, means no budget. By @sjawhar
  (#342).
- **`provider/websocket`: `ErrRoomInUse`, `ErrNotInApply`,
  `Server.CloseRoomWithin` and `Server.CloseRoomWithinContext`.**
  `CloseRoom(name, true)` returns `ErrRoomInUse` while an `Apply` callback or
  a relay `Inject` is inside the room, and keeps the room resident; if the
  close had already closed the peers, with `RoomIdleTimeout == 0` the room is
  evicted when that caller returns, so a retry can get `ErrRoomNotFound`, and
  with `RoomIdleTimeout > 0` the idle sweeper reclaims it.
  `CloseRoomWithin(name, doc, force)` is the close a caller makes from inside
  its own `Apply` on the room, as the callback's last act: `doc` is the
  document `Apply` passed to the callback, and that one caller is discounted.
  It returns `ErrRoomNotFound` when the name holds another room instance, and
  `ErrNotInApply` when nobody is inside the room. `CloseRoomWithinContext`
  can cancel the room-load wait. By @sjawhar (#342).

### Fixed

- **`provider/websocket`: a joining peer receives the room's state once.** On
  connect the server sent SyncStep1 and a SyncStep2 with the room's full
  state, then answered the peer's own SyncStep1 with a second full SyncStep2,
  so every join downloaded the document twice. It now sends SyncStep1,
  awareness only when the room holds awareness states, and the room's state
  only in answer to the peer's SyncStep1, as the y-websocket and Hocuspocus
  servers do. By @sjawhar (#342).
- **`provider/websocket`: a failed write closes the peer's connection.** The
  writer stopped but the connection stayed open, so a peer that kept sending
  stayed in its room and `OnLastPeer` did not fire. By @sjawhar (#342).
- **`provider/websocket`: when the server closes a peer while its read loop
  runs, the loop drops the input it has not handled** (a full write queue, a
  Hocuspocus close message, a cancelled request context, `Shutdown`,
  `CloseRoom(name, true)`). It used to answer each buffered SyncStep1 with the
  full state and apply, and store, each buffered update after the close. A
  client that reconnects sends those updates again. By @sjawhar (#342).
- **`provider/websocket`: `Shutdown` waits for the connections it serves**,
  bounded by its `ctx`, so no hook a connection runs (`OnTokenAuth`,
  `OnPeerUpdate`, `OnLastPeer`, `OnUnloadDocument`, …) is still running when it
  returns `nil`. Once it has begun, the server skips relay `RoomActivated` and
  `RoomDeactivated` calls, though one whose shutdown check passed just before
  can still start or finish after it. By @sjawhar (#342).
- **`provider/websocket`: the last peer's leave no longer evicts a room an
  `Apply`, a relay `Inject` or a join is inside**, in eager-evict mode
  (`RoomIdleTimeout == 0`), where the callback's later writes went to a
  document the server no longer held. The last of those callers to leave
  evicts the room instead, a failed join included. By @sjawhar (#342).
- **`provider/websocket`: `CloseRoom(name, true)` no longer evicts a room an
  `Apply` or relay `Inject` is inside**, which lost the callback's later
  writes; it returns `ErrRoomInUse`. A join in progress does not refuse it: the
  joiner is closed. `CloseRoom(name, false)` returns `ErrRoomHasPeers` while a
  peer, join, `Apply` or `Inject` is in the room, as before. By @sjawhar
  (#342).
- **`provider/websocket`: an eviction or `CloseRoom` no longer drops an edit
  committed during its flush.** The last peer's leave, the idle sweep and
  `CloseRoom` flushed the room and then removed it, missing an edit an
  `Apply`, `Inject` or peer made during the flush and left before the
  removal, so a reload in between came up without it. Each now flushes again
  while callers or peers keep leaving, up to four times; a `CloseRoom` still
  busy then returns `ErrRoomInUse` with force and `ErrRoomHasPeers` without,
  and in eager-evict mode the room is evicted once it is quiet.
- **`provider/websocket`: a peer closed for a full write queue or its byte
  budget is logged once.** By @sjawhar (#342).
- **`crdt`: the decoders refuse clocks past 2^53-1 and clients past 2^55-1.**
  No Yjs peer holds such a clock, and V2 cannot carry such a client. ygo
  accepted both, and a later `EncodeStateAsUpdateV2` panicked. The V1, V2 and
  merge decoders now return `ErrInvalidUpdate` for a struct, origin, parent or
  delete-range clock past 2^53-1 and a struct, origin or parent client past
  2^55-1. By @sjawhar (#340).
- **`crdt`: a non-UTF-8 subdocument guid is an error, not a panic.**
  `EncodeStateVectorFromUpdate`, `UpdateV1ToV2` and `MergeUpdatesV1` panicked
  on it; they now return `ErrInvalidUpdate`, as `ApplyUpdateV1` did and Yjs
  does. By @sjawhar (#340).

## [1.61.0] — 2026-12-14

### Added

- **`crdt`: `(*Transaction).ChangedTypes()` and `Parent()` on every shared
  type.** `ChangedTypes` returns each shared type an item was integrated into
  or deleted from in the transaction, once, in the order they first changed.
  `Parent()`, also on the `SharedType` interface, returns the containing type
  as Yjs `type.parent` does, or nil for a root or a detached type. Together
  they let an owner that applies remote updates learn which nested types an
  apply changed, and which top-level blocks they sit in, without a
  subscription on every node.
  - Unlike Yjs `transaction.changed`, `ChangedTypes` also names types the
    transaction created or deleted, and a deleted type a concurrent remote
    change still writes into until GC collects it (with GC off, or while an
    `UndoManager` is attached). A deleted type no longer appears among its
    `Parent()`'s children or values, which is how a caller drops those; a
    created type does, so leaving those out needs the caller to know what
    existed before.
  - A deleted type keeps its `Parent()` after the garbage collector frees the
    subtree, including inside the transaction that deleted it.
  - Neither names an internal placeholder (a root not yet opened by name, or a
    nested type of an unknown class). Once the root is opened, both name the
    type `Get*` returned.
  - Neither takes the document lock. `ChangedTypes` is safe in an
    `OnAfterTransaction` observer; walking `Parent()` outside a `Transact`
    callback races any other goroutine that writes the document.
  By @sjawhar (#336).
- **`crdt.NewXmlFragmentPrelim()`** returns a detached `YXmlFragment` to nest
  in a `YMap` or `YArray`, as `NewMapPrelim`, `NewArrayPrelim` and
  `NewTextPrelim` do for theirs: a y-prosemirror body inside a map, such as a
  slide element's text. Its children are staged until it attaches, it attaches
  once, and the update it builds is byte-identical with Yjs (prelim fixture
  `xml_fragment_nested_in_map`). By @arditgjeloshaj (#337).

### Fixed

- **`provider/websocket`: awareness keeps its sender connected.**
  `@hocuspocus/provider` and the `y-websocket` client renew awareness every
  15 seconds and reconnect after 30 seconds without a received message. ygo
  sent a read-write peer's awareness only to the other peers and dropped a
  read-only peer's, so a lone idle editor or viewer reconnected every 30
  seconds. Now each awareness update the room applies goes to every peer,
  the sender included, as `@hocuspocus/server` and `y-websocket-server` do; a
  entry the room refused or found stale is echoed to no one. A read-only peer's
  awareness update still changes nothing and reaches no other peer, and gets
  an empty awareness reply (`01 01 00`). Document updates still skip their
  sender. By @sjawhar (#338).

## [1.60.0] — 2026-12-11

### Added

- **`crdt`: `Doc.OnCommit` and `Doc.EncodeStateAsUpdateWithSeq` give each
  commit a sequence number.** Observers run after the document lock is
  released, so when transactions commit concurrently (two peers' updates on a
  server, say), `OnUpdate` can see the second commit before the first. A
  reader that renders the document after each commit then credits one commit
  with another's change. Each commit that adds or deletes something now takes
  the next number under the lock, with no gaps, and `OnCommit` receives it
  with the update and the origin as a `CommittedUpdate`.
  `EncodeStateAsUpdateWithSeq` returns the document's state and the number
  of the last commit it includes, read under one lock, so a reader registers
  `OnCommit`, takes that base, and applies the updates numbered after it in
  order. A number is taken last, after the encode when there is one, so every
  number reaches the observers registered at its commit; numbers advance with
  no observer registered, so a reader that took its base too early sees a
  gap.
  The format cleanup a remote change starts is a commit of its own, with a
  nil origin. Use case, design discussion and the ordering test idea by
  @sjawhar (#332).

### Fixed

- **`crdt`: an empty `YArray.Push` or `YArray.Insert` is a no-op.** It stored
  an item of length zero in the document, which Yjs never creates: Yjs builds
  an item only for non-empty content. Nothing reached the wire, but the item
  stayed in the store, and an array observer saw an event with no change.

### Performance

- **`crdt`: a commit tells whether it changed the document in O(1).** With an
  `OnUpdate` observer registered, every commit compared each client's clock
  against the transaction's start, so a keystroke into a document that had
  seen 10,000 clients paid a pass over all of them. The store now counts the
  non-empty structs it appends, and a commit compares that count instead: about 13%
  less time per keystroke with 1,000 or 10,000 clients (725 µs to 637 µs at
  10,000). The commit still reads the state vector twice, which is the rest.
## [1.59.2] — 2026-12-11

### Fixed

- **`crdt`: an observed `YText` whose format value is a map or a slice no
  longer panics on its next edit.** A `YText.Observe` observer makes the
  commit build a delta, and `attrDiff` compared format values with `!=`, so a
  format whose value is a map or a slice (a link mark's attributes, as
  y-prosemirror, Tiptap and Quill write them) panicked with "comparing
  uncomparable type map[string]interface {}" on the next local or remote edit
  of that text. It now compares them with `attrEqual`, as Yjs's `YTextEvent`
  does with `equalAttrs`, comparing nested values by content as the rest of
  the formatting code has since 1.57.1. `YXmlText` was affected too.
- **`crdt`: a type whose observer event cannot be built skips only its own
  observers.** Such a panic aborted the commit after the document was changed
  but before its GC and update encode, so `OnUpdate`, `OnAfterTransaction`,
  deep and subdoc observers all missed an applied edit, and a server persisted
  and relayed nothing for it. The commit now completes, every other observer
  fires, and then the panic reaches the caller. Contributed by @sjawhar
  (#335).

## [1.59.1] — 2026-12-10

### Performance

- **`crdt`: a transaction's conflict scans share one map.** YATA places an
  item by scanning right from its left origin, and each scan built two new
  sets of the items it passed. An item that names an early left origin and no
  right origin scans to the end of the list, so an update of many such items
  allocated the list's size once per item. One 10 KB update of 2,000 such
  items into a 40,000-item list allocated 4,511 MiB and held the document lock
  for about 5 s. The scans now mark the items they pass in one map per
  transaction: the same apply allocates 2.7 MiB in 55% less time. An update
  whose scans pass a few items makes two more allocations, for the map.
  Placement is unchanged. Contributed by @sjawhar (#380).

## [1.59.0] — 2026-12-08

### Security

- **deps: `golang.org/x/net` moves from v0.26.0 to v0.43.0.** It fixes
  GHSA-qxp5-gwg8-xv66 (HTTP proxy bypass with IPv6 zone IDs) and
  GHSA-vvgc-356p-c3xw (XSS in the HTML tokenizer). v0.43.0 is the newest
  release that keeps Go 1.23 as the minimum, which this module supports.
  GHSA-5cv4-jp36-h3mw, a denial of service in `x/net/html`, is fixed only in
  v0.55.0, which needs Go 1.25; ygo does not import `x/net/html`, and
  govulncheck finds no path to it. ygo reaches `x/net` only through
  `golang.org/x/net/proxy`, which `github.com/gorilla/websocket` imports.

### Fixed

- **`crdt`: structs are merged at the end of every transaction, as Yjs does
  (#274).** Yjs `cleanupTransactions` merges each struct in a transaction's
  delete set with its neighbours, and each struct the transaction added with
  the struct on its left, including one from an earlier transaction. ygo
  merged only string items created in the same transaction (`squashRuns`) and
  split halves, so text typed or deleted one transaction at a time kept one
  struct per transaction, and runs of contiguous tombstones were never merged.
  A document that had been typed into therefore encoded several times larger
  than Yjs's and held one item per keystroke, which in turn made every later
  insert walk that list. `cleanupTxnLocked` now runs the transaction GC and
  then `mergeTxnStructs`, before the update for the `OnUpdate` observers is
  encoded, where Yjs merges. A GC struct is never split.
  `EncodeStateFromSnapshot` cuts a struct at the snapshot's clock when a later
  transaction merged into it. The full state of a replayed editing session, of
  a document that receives its updates, and of 300 random single-client
  sessions is now byte-identical to Yjs in V1 and V2, with garbage collection
  on or off. An undo that traces a neighbour's restored copy splits that copy
  at the unit the `redone` link names, so the six undo sessions v1.57.2
  matched only in content now write Yjs's bytes. Deleting from a run now
  splits it, as in Yjs: `BenchmarkYText_Delete` is about 40% slower, while
  over three 5,000-transaction editing sessions the encoded state is about 89%
  smaller and loading it about 93% faster. A document edited by this version
  encodes differently from one edited by an earlier version; decoded content
  is unchanged and both directions interoperate.
- **`crdt`: the GC turns the items under a collected nested type into GC
  structs, as Yjs does, so a document that is rewritten often no longer grows
  past the decoder's limit (#413).** A document whose nested content was
  deleted and recreated again and again kept one deleted item per child, and
  grew past the 1,048,576 structs the decoder accepts. With the merge above,
  a server that only applies its clients' updates now holds it in as many
  structs as Yjs, and `RunGC` merges neighbouring GC structs too. An item
  that arrives in a collected type is stored as a GC struct. A removed
  subdocument no longer keeps its parent in memory, and `Doc.Load` no longer
  races with the GC, attach or undo. A stored state already over the limit
  still fails to decode.
- **`crdt`: an item next to a GC struct becomes a GC struct, as in Yjs.** With
  one live neighbour ygo integrated it beside the GC struct, at the wrong
  position or unlinked, so a replica of the room's state could show different
  text from the room. An item whose stored prefix is a GC struct integrates
  its suffix as a GC struct. A move that waits for a target arriving as a GC
  struct stops waiting, and waiting moves no longer cost a rescan per struct.
- **`crdt`: a Yjs `Y.XmlHook` keeps its type ref and hook name through V1 and
  V2 encoding.** `YMap.Get` and `YArray.Get` return it as a `*YMap`,
  `YXmlFragment.Children()` includes it, and readers give its entries.
- **`crdt`: a subdocument's opts are written as Yjs writes them.** `{}` for a
  subdocument with GC on, `meta` byte for byte, and no collection ID; a
  subdocument without one takes its parent's.

Thanks to @sjawhar for these fixes (#347) and @nameislocus for the report and
reproduction (#413).

## [1.58.0] — 2026-12-03

### Added

- **`provider/websocket`: `Server.PersistLocalOnly` stores a relayed edit
  only on the server it arrived on (#434).** Every server holding a room
  stored each update the room applied, relayed ones included. Servers that
  share one store therefore appended each edit once per server holding the
  room, so its version advanced N times for one edit. With the option set,
  the persistence observer skips a commit made only of what the relay
  delivered. A relayed commit that also integrates content only this server
  holds, such as a peer's update parked until the relayed one supplied what
  it depends on, is still stored. Off by default: a server with a store of
  its own needs every edit.

## [1.57.2] — 2026-12-02

### Security

- **deps: `github.com/gorilla/websocket` moves past GO-2026-6278.** v1.5.3
  draws a client's frame mask key from a cryptographically weak random
  source, and govulncheck reports both the `provider/websocket` server and
  `provider/client` as reaching it. The fix has no tagged release, so `go.mod`
  and `mobile/go.mod` pin the upstream commit that carries it
  (`v1.5.4-0.20240701034025-d67f41855da4`).

### Fixed

- **`crdt`: a delete set no longer turns a deleted emoji into two U+FFFD
  characters that a later undo restores on every peer.** Where ygo keeps
  deleted text (garbage collection off, or an `UndoManager` attached), a
  delete range that started or ended inside a deleted supplementary character
  split its surrogate pair, and the halves became two U+FFFD characters in
  the kept text. A later undo restored `x��y` in place of `x😀y`. Its update
  carried that text to live peers and into stored updates, so a peer that
  replays them gets it too, and nothing repairs text already restored this
  way. A delete range ends inside a pair only after a peer split an item
  there: a caller that passes a UTF-16 index inside a pair, which ygo and Yjs
  both accept, or a crafted update. `applyToPartial` now splits as Yjs's
  `readAndApplyDeleteSet` does: only a live item, and at the range end only
  on reaching it, after the deletions before it. The same change leaves a
  deleted item that undo restored whole, where it stayed split into several
  structs, and with garbage collection off it no longer splits a nested
  type's text when a range runs from the type into it.
- **`crdt`: the encoded state of a document that holds a struct parked over
  its own clocks no longer loses the text on those clocks.** A struct parks
  while it names a struct the document lacks, and it can stay parked over
  clocks the document holds. `EncodeStateAsUpdateV1` and
  `EncodeStateAsUpdateV2` merge a document's parked structs into its state,
  and the merge kept, on each clock, the struct that started first and was
  longest. The parked struct took those clocks, and a reader parked it again,
  with everything of its client after it: the state of a document that held
  1,000 typed characters read back as 3. `MergeUpdatesV1` and
  `MergeUpdatesV2` used the same rule. Where two different insertions claim
  one clock, a merge now keeps the earlier update's struct, and the other
  keeps only the clocks past it. This rule is deliberately not Yjs's: Yjs's
  `mergeUpdates` keeps the earlier update's struct where two start on one
  clock, but a parked struct that starts earlier then takes the clocks of the
  structs after it. Where the parked struct comes first in a merge's input
  and starts on the clock of a longer struct, a merge now keeps the parked
  struct, as Yjs does, and loses text that the old rule kept. A merge in
  which no two insertions claim one clock returns the same bytes as before. A
  struct cut in a merge now keeps an origin when it names only a right
  origin, as Yjs's `sliceStruct` gives it one.
- **`crdt`: encoders keep an origin that names a GC struct, as Yjs does.**
  They dropped it and wrote the item's parent instead, or the root name `""`
  when the item had none, so a receiver showed content that Yjs stores as a
  GC struct. This affected `MergeUpdatesV1/V2`, `DiffUpdateV1/V2`,
  `UpdateV1ToV2`, `UpdateV2ToV1`, and `EncodeStateAsUpdateV1/V2` of a document
  that holds a parked item. A state an earlier ygo stored this way is not
  repaired: it still holds the edit in a root type named `""`.
- **`crdt`: setting a map or slice value twice on a detached `YMap` no longer
  panics.** `YMap.Set` on a map that is not yet in a document compared the old
  and new values with `!=` to decide whether to release a staged shared type,
  so a second `Set` of a key that held a map or a slice panicked with
  "comparing uncomparable type" when the new value had the same type, the
  same value included. It now compares only a staged shared type.
- **`crdt`: an undo that follows restored copies splits only the last one, as
  Yjs does.** When an undo deleted an item that earlier undos had restored more
  than once as part of a longer copy, every copy on the way was split at that
  item. The split parts keep their link to the next copy, so they never merged
  again, and the document held more structs than Yjs, with other V1 and V2
  bytes. Undo now carries the offset along the copies and splits only the last
  one. The content was already the same as in Yjs.
- **`crdt`: undo copies a restored run's content after tracing its neighbours,
  as Yjs does.** When an undo traced a neighbour's restored copy into a run
  that the same undo restores, Yjs splits the run there and restores only the
  part before the split. ygo copied the content before the traces, so it
  restored the whole run: different content from Yjs after that undo, and
  other V1 and V2 bytes. A trace that passes through an earlier copy still
  restores the whole run. An undo after a redo of the same run also leaves
  the copy in between as one struct, where Yjs splits it: v1.56.2 wrote
  Yjs's bytes there, and this release does not, until ygo merges every
  neighbour at the end of a transaction, as Yjs does. Undo still differs from
  Yjs in a few sessions, always by restoring more content or the same
  content in another order, never by losing content. Byte parity with Yjs
  does not improve (#274).
- **`provider/websocket`: `CloseRoom` no longer leaves a peer that joins while
  it runs on the room it removes.** `CloseRoom` takes the room's list of
  peers, closes them and waits for them, makes the room's pending writes
  durable while the room can still be found, and only then removes the room
  from the server. A peer that connected after that list was taken and before
  the room was removed joined the room all the same. `CloseRoom` never closed
  it, so it stayed on a room the server no longer had and received no update
  until it reconnected for some other reason. With `force`, `CloseRoom` now
  closes that peer too before it returns; the peer's disconnect handler, and
  `OnLastPeer` with it, may still run after `OnUnloadDocument`. Without
  `force`, `CloseRoom` removed a room that had such a peer and returned nil;
  it now returns `ErrRoomHasPeers` and leaves the room open, as its doc says.
  It does the same while a peer is still joining the room, or an `Apply` or
  `Inject` call is still running on it, as the idle sweeper does.

### Performance

- **`crdt`: a delete set that deletes again inside a deleted run no longer
  costs time in proportion to the client's items.** `applyToPartial` split
  the item at both ends of each delete range, even an item already deleted,
  before deleting anything. Each split shifted the rest of the client's items
  in the store, and the commit then merged the halves back. Splitting only
  live items removes that cost for a stale or concurrent peer's delete set.
  With an `OnUpdate` subscriber, encoding each update still reads the whole
  store; that cost is separate.
- **`crdt`: squashing typed characters no longer walks every item of their
  client.** When an update carries characters typed in separate transactions,
  the receiver squashes them into one item and removes the rest from the
  store. The removal walked the client's whole item slice. It now starts at
  the first squashed item, which the transaction created and so lies at the
  end of the slice, as Yjs's transaction cleanup does.

## [1.57.1] — 2026-11-18

### Fixed

- **`crdt`: a binary value decoded from a V2 update no longer points into the
  caller's buffer.** `ApplyUpdateV2` kept the decoded `[]byte` of an `Any`
  value — a format or embed attribute, a map or array value — as a slice of
  the update it was given, so a caller that reused or pooled that buffer
  silently changed what the document held. The value is copied now, as
  `ContentBinary` and the V2 stream reader already did.
- **`crdt`: attribute values compare as Yjs's `equalAttrs` compares them.**
  `reflect.DeepEqual` decided whether a format changed anything, and it is
  stricter than Yjs on scalars: `int64(1)` and `float64(1)` were different
  where Yjs sees one number, and `[]` and `{}` were different where Yjs sees
  two empty objects. Each disagreement wrote a format marker Yjs does not
  write. The comparison is now `===` on scalars, or a compare of two objects'
  entries, sharing its `===` with the format cleanup's `jsIdentical`.
  Deliberately unlike Yjs, a nested object compares by content rather than by
  identity: `textValueAt` copies every map and slice a caller passes, so the
  document never holds the caller's object and identity would make every
  re-format of a nested attribute write a marker.
- **`crdt`: a binary attribute is written to a V1 update as Yjs writes it.**
  `JSON.stringify` of a `Uint8Array` is an object keyed by index, in index
  order, but `encoding/json` writes base64 for a Go `[]byte`, so `{"0":1,"1":2}`
  went out as `"AQI="`. V1 format values are JSON, which has no binary type:
  neither form restores the Go `[]byte` on a replica. A Yjs peer reads the old
  form as the string `"AQI="` and the new one as an index-keyed object, which
  is what it reads from its own peers. Binary values inside `ContentJSON` take
  the same V1 path and change with it. V2 uses `WriteAny` and is unchanged: it
  still carries a `[]byte` as one. A document that loaded an older V1 update
  holds the base64 string, not a `[]byte`, so it keeps writing that string —
  through a V1 or a V2 re-encode alike.

## [1.57.0] — 2026-11-18

### Added

- **`crdt.ApplyUpdateV1Held(doc, update, origin)`** applies a V1 update as
  `ApplyUpdateV1Landed` does and also reports whether the document already
  held all of it, so that the apply changed and parked nothing. It decides
  under the lock the apply holds. `provider/websocket` uses it to send a
  peer's update on unless the room already held it, without decoding the
  update a second time when the apply changes the document.

### Fixed

- **`crdt`: a panic while committing a transaction no longer wedges the
  document.** The commit released `d.mu` with a plain statement, so a panic
  raised between taking the lock and that statement left the write lock held
  for good: every later `Transact`, `GetText` or encode on that document
  blocked forever. Inserting a value the encoder rejects — a channel, say —
  into a document with an `OnUpdate` observer was enough to reach it. The
  unlock is now deferred, so the commit releases the lock however it exits.
  `decideFormattingCleanup` released the lock the same way and now defers it
  too.
- **`crdt`: V1 encoders write clients in descending order, as Yjs does.**
  The struct groups of a V1 update and the entries of a state vector were
  written with clients ascending, so a V1 update or state vector with more
  than one client was not byte-identical to Yjs's. This covers
  `EncodeStateAsUpdateV1`, the `OnUpdate` update, `MergeUpdatesV1`,
  `DiffUpdateV1`, `UpdateV2ToV1`, `EncodeStateFromSnapshot`,
  `EncodeStateVectorV1`, `EncodeStateVectorFromUpdate`,
  `EncodeStateVectorFromUpdateV2` and `EncodeSnapshot`. The V2 encoders and
  the delete-set encoders already wrote clients descending.
- **`crdt`: the update `OnUpdate` observers receive carries only the
  transaction's deletions.** It carried the whole document's delete set, so
  every update grew with the document's deletion history: after 1,000
  separate deletions, a one-character insert gave a 2,951-byte update. It now
  gives 12 bytes, as Yjs's `update` event does.
  `provider/websocket`'s `Server.Apply` no longer returns `ErrUpdateTooLarge`
  for a small edit to a room with a long deletion history.
- **`crdt`: a transaction that changes nothing no longer calls `OnUpdate`.**
  `OnUpdate` observers ran after every transaction, with an update of no
  structs: an update the document already held, a delete of deleted content,
  a delete set naming clocks the document lacks (which parks), and an empty
  `Transact`. They now run only when the transaction adds structs or deletes
  something, as Yjs emits its `update` event. A refused apply that integrated
  part of its update still calls them for that part. `provider/websocket`
  therefore stores and relay-publishes no such update, does not send a peer's
  update to the room's other peers when the room already held all of it (an
  update it parks still goes out), and `Server.Apply` returns `ErrNoChanges`
  when `fn`'s transactions change nothing. `mobile` drops its filter for the
  empty update.
- **`crdt`: `OnUpdate` receives the update encoded after the transaction's
  GC, as in Yjs.** ygo encoded the update before its GC, so content that one
  transaction both inserted and deleted went out in full where Yjs sends a
  `ContentDeleted` tombstone. A transaction that inserts "abc" and deletes
  "b" now sends the same 24 bytes as Yjs, not 25. This holds for local
  transactions and remote applies, also when the remote change is to a text
  that an observer watches or that has format markers: that change is now
  collected at commit too, and its format cleanup reads what it needs from
  before the GC. With GC off, or with an `UndoManager` attached, the update
  does not change. The update `ApplyUpdateV1Landed` returns for a failed
  apply is now encoded at commit too, after the GC and the end-of-transaction
  merges, so it holds the same structs as the `OnUpdate` update.
- **`crdt`: `OnAfterTransaction` fires before `OnUpdate`, as Yjs emits
  `afterTransaction` before `update`.** A committed transaction now calls
  per-type observers, deep observers, `OnAfterTransaction`, `OnUpdate`, then
  `OnSubdocs`, for local and applied updates alike. A transaction started
  inside an `OnAfterTransaction` callback now emits its update before the
  outer transaction's update, as one started inside an observer already did.
  Yjs queues such a transaction until the outer one is done.
- **`crdt`: a panicking observer no longer stops the other observers.** When
  an observer panicked, no observer after it ran: not the other observers of
  the same type, not deep observers, and not `OnUpdate`, so the update of the
  transaction was lost to relays and persistence. Now every per-type, deep,
  `OnAfterTransaction`, `OnUpdate` and `OnSubdocs` observer runs, and the
  panic then reaches the caller, as Yjs runs its type and deep observers. If
  more than one panics, the last panic reaches the caller, as in Yjs.
- **`crdt`: a write into a deleted nested type no longer calls its
  observers.** A write into a nested type after it was deleted, or in the
  transaction that deleted it, called that type's `Observe` and `ObserveDeep`
  callbacks and the `ObserveDeep` callbacks of its ancestors. This happened
  for a local write through a held handle and, with GC off, for a remote
  write that a peer made before it saw the deletion. Deleting a type that had
  children also called its own `Observe` and `ObserveDeep`. Yjs calls none of
  these, and now ygo does not either. The deletion still calls the observers
  of the type that lost the entry and the deep observers of its live
  ancestors.
- **`crdt`: observers of the types one transaction changed fire in a fixed
  order, the one Yjs uses.** `Observe` callbacks fire in the order the
  transaction first changed each type, and `ObserveDeep` callbacks in that
  order with each type's ancestors after it. ygo took this order from a Go
  map, so it changed from one run to the next. An applied update changes its
  types in the order its structs integrate, then in the order of its
  deletions, as in Yjs.
- **`crdt`: a text whose own observer panics no longer starts the remote
  format cleanup.** After a remote change, ygo deletes the format markers that
  the change left redundant. A formatted text was cleaned even when its own
  observer panicked, and a panic in any type observer could skip the cleanup
  for every text. Now the decision waits for the type observers even when one
  panics, and leaves out each text whose own observer panicked, as in Yjs. Any
  other changed text with formatting still starts the cleanup.
- **`crdt`: `YText.Delete` and an `ApplyDelta` delete clean up format markers
  as Yjs does (#297).** After a deletion, Yjs's `deleteText` looks at the
  markers from the deleted range to the next character. It deletes each
  marker that a later marker of the same key overrides, and each marker that
  sets the value the attribute had before the deleted range. `YText.Delete`
  used a different rule: it kept some of these markers and deleted some that
  Yjs keeps. `ApplyDelta`'s delete deleted no markers. So the same edits gave
  a document with different markers in ygo and in Yjs, and text that a peer
  inserted next to such a marker at the same time could get different
  formatting. Both now use Yjs's rule. As in Yjs, the cleanup also compares an
  object or array attribute value by identity, so a marker that restores such
  a value matches the marker it was copied from.

### Performance

- **`crdt`: delete sets sort without allocating.** `DeleteSet.sortAndCompact`
  and the V1 and V2 delete-set encoders sorted with `sort.Slice`, which
  allocates three times per call; they now use `slices.SortFunc`. The output
  is unchanged.
- **`crdt`: the delete set of a full-state encode or snapshot is built in one
  pass.** Each client's ranges are built in clock order and stored once, as
  Yjs's `createDeleteSetFromStructStore` does, in place of one map write per
  deleted item and a sort per client. The bytes do not change.
- **`crdt`: encoding against a state vector skips the items the peer has by
  binary search.** `EncodeStateAsUpdateV1`, `EncodeStateAsUpdateV2` and each
  transaction's `OnUpdate` encode called `Content.Len` on every item of every
  client and copied the matches; a client's items past the state vector are a
  suffix of its clock-sorted items, now found with `sort.Search`, as Yjs's
  `writeStructs` does. The bytes do not change.

## [1.56.2] — 2026-11-17

### Fixed

- **`provider/websocket`: a room re-created during the attach window is no
  longer left unsubscribed from the relay.** The activations held back for
  the length of `AttachRelay` (v1.56.1) were tracked by room name. A room
  leaves `s.rooms` before its teardown runs — the teardown waits for the
  room's persistence goroutine to drain first — so a replacement under the
  same name can be created, and hold its own activation, while the
  predecessor's teardown is still pending. That teardown then took the
  replacement's entry: the resident room was never offered to the relay, and
  with a relay that subscribes per room it stayed unsubscribed for as long as
  it was resident, silently diverging from the other nodes. The mirror
  ordering cost the subscription the other way, the teardown waiting out an
  in-flight activation and then issuing a `RoomDeactivated` for the room still
  using it. Held activations are now keyed by room instance, so a teardown
  settles only its own room's and a replacement keeps its own.

## [1.56.1] — 2026-11-17

### Fixed

- **`provider/websocket`: a relay that delivers traffic while `AttachRelay`
  is still running no longer splits that room across nodes.** `AttachRelay`
  started the relay before recording it on the server, so a message arriving
  in that window found `s.relay` still nil: the room it created came up with
  no outbound lane, no observers publishing its changes and no
  `RoomActivated`, and stayed that way until it unloaded. Edits by that room's
  peers on this node were never published to the other nodes, and with a relay
  that subscribes per room the other nodes' edits never arrived either — the
  room silently diverged across the cluster until everyone left it. The same
  window left the echo sentinel nil, and all four fields were read off-lock,
  which the race detector reported. The attach state is now one atomic value
  committed before `Start` and undone if `Start` fails, so a Start failure
  still leaves the server unattached and retryable. A room created in that
  window holds its outbound backlog on its lane until `Start` returns, rather
  than spending it on a relay that has not started yet and may refuse it.
  Its `RoomActivated` is held back for the same window and issued once
  `Start` succeeds, since a relay that subscribes per room cannot accept one
  before then and `getOrCreateRoom` issues exactly one per room.
  The exposure is a relay that
  delivers during `Start` — attaching to a bus other nodes already publish on
  — and it does not depend on this server accepting connections yet, since
  the relay itself creates the room. A relay is now offered
  neither `RoomActivated` nor `Publish` before its own `Start` has returned.
- **`provider/websocket`: `Shutdown` no longer hangs when the attach it is
  shutting down never finished.** It joined the outbound lane workers before
  cancelling the relay context, so a lane holding a payload through the
  attach window waited for a gate only `AttachRelay` can close — and a relay
  whose `Start` runs until its context dies was waiting for that same cancel.
  With no deadline on the `Shutdown` context neither side moved. An
  unfinished attach is now cancelled before the join.
- **`provider/websocket`: a remote update is no longer published back to the
  cluster after a failed attach is retried.** `Sink.Inject` stamped its
  update with the echo-guard origin read when the call began, but loading the
  room can block, and the attach that delivered it may have been rolled back
  and replaced by then — the room's observers hold the new attach's sentinel.
  The update then read as a local edit and was published straight back out.
  Cancelling the first attach does not prevent this: an injection carrying
  that attach's context observes the cancellation only after the update has
  been applied. The origin is now read from the room itself, after it is
  loaded.
- **`cluster/redis`: `Publish` waits for an in-flight `Start` instead of
  failing it.** `Publish` documents `ErrRelayNotStarted` as the answer for a
  relay `Start` has not been called on, but it also returned it while a
  `Start` was running — its started flag is only set once `Start` has
  subscribed and spawned its delivery goroutines. A local edit committed in
  that window was rejected rather than published. It now blocks until the
  attempt finishes, and still fails fast when no `Start` has been called or
  when the one that ran failed. `RoomActivated` and `RoomDeactivated` wait one
  out too: taking the lock only made them wait out a `Start` that already held
  it, so an activation that arrived first was dropped and the room was left
  with no Redis subscription.

## [1.56.0] — 2026-11-16

### Added

- **`provider/websocket`: `ConnectionConfig.Identity` and
  `PeerUpdateInfo.Identity` say which authenticated user sent an update.**
  `Server.Authorize` can attach any value naming the connection's user (a user
  ID, a session); ygo never reads it and hands it to `Server.OnPeerUpdate` with
  each update the connection sends. It names the connection that transmitted
  the update, not the author of the items in it: a reconnecting client's
  `SyncStep2` re-sends items other users authored under its own identity, and
  updates relayed from other cluster nodes or applied with `Server.Apply` never
  reach the hook at all. An in-band token accepted by `Server.OnTokenAuth`
  replaces the connection's `ConnectionConfig` whole, as it already did for
  `ReadOnly`, so its `Identity` replaces the one `Authorize` attached, a nil one
  included. Connections accepted by `AuthFunc`, or with no auth hook, carry a
  nil `Identity` until an accepted token supplies one.


## [1.55.0] — 2026-10-31

### Added

- **`provider/websocket`: `Server.MaxAwarenessClientsPerConn` bounds the
  awareness client IDs one connection may hold live in its room (#204).** A
  client can claim any ID, so one connection could fill a room's presence
  budget and, in a cluster, have the relay fan the fabricated IDs to every node
  holding the room. Each entry of a frame is judged as the room applies it,
  under the awareness lock, so the verdict uses the outcome the entry really
  has; an entry that would take the connection past the cap is refused and
  reaches neither the room, its other peers nor the relay, while the rest of
  the frame applies. Only IDs the connection introduced that are still live
  count, so a y-protocols timeout-removal broadcast and a full-state echo cost
  nothing and a room of any size is unaffected. Because a removal frees the
  slot, this bounds concurrent presence rather than lifetime ID creation. `0`
  (the default) selects 64, a negative value disables the gate, and a positive
  value is used as given, inverting the `0 = unlimited` convention of the
  neighbouring `Max*` fields. The cap is server-wide. With the gate on, peers
  cannot claim client ID `0`, the room's own awareness client, which no removal
  from the wire could retire, and a connection's departure removes the IDs it
  introduced and has not itself removed, not every ID it ever named in a
  frame.
- **`provider/websocket`: `Server.MaxForeignAwarenessClients` reserves part of a
  room's presence budget for local clients.** Once the room holds this many
  live awareness entries, presence relayed from another node is refused for a
  client ID that is not currently live (new, or removed and returning); a live
  client keeps updating. `0` (the default) disables it, and a value at or above
  a bounded `MaxAwarenessClientsPerRoom` has no effect. Size it as a large
  fraction of `MaxAwarenessClientsPerRoom`, because in an N-node cluster
  relayed presence is about (N-1)/N of a room, and note that in a room `Inject`
  created with no local peers it is that node's whole presence ceiling. See
  `docs/CLUSTERING.md`.
- **`awareness`: `Awareness.ApplyUpdateWith(update, origin, opts)` and
  `Awareness.SetMaxForeignClients(n)`.** `ApplyUpdateWith` is `ApplyUpdate`
  with `ApplyOptions`: `Foreign` holds the update to the foreign sub-cap, and
  `Admit` vets each entry, with the lock held, given whether the client is live
  before and after it. The `ApplyResult` it returns lists the clients applied
  and whether any entry was refused or not applied as sent.
  `SetMaxForeignClients` sets the sub-cap, which counts live entries only.

- **`crdt`: inspect live text-formatting boundaries with `YText.WalkFormatting` (#317).**
  The callback receives each non-deleted formatting marker's key and value,
  including boundaries that have no visible text and are absent from `ToDelta`.
  `YXmlText` inherits the method. The walk holds the document read lock and
  stops on the first callback error; callbacks must not mutate values or call
  document APIs. Existing readers, merging and wire formats are unchanged.

- **`crdt`: `ErrRootTypeMismatch`.** The panic raised when a named root is
  accessed as a different type than it already has wraps it, so callers can
  match it with `errors.Is`.

### Changed

- **`provider/websocket`: a connection that introduces more than 64 awareness
  client IDs now has the excess refused.** `MaxAwarenessClientsPerConn` is on
  by default. A browser tab introduces one ID, so ordinary clients are
  unaffected; an embedder that bridges many clients over a single connection
  must raise the cap or set it negative.
- **`awareness`: at the `SetMaxClients` cap, a new client asserting state
  reclaims the oldest removal tombstone instead of being refused.** Tombstones
  count toward the cap, so removal churn — ordinary, or a peer introducing and
  retiring IDs, locally or over the relay — used to fill a room and lock new
  live clients out until expiry reclaimed them. An unseen client's null is
  still refused at the cap, and so is a newcomer when every entry is live. A
  reclaimed tombstone's clock is forgotten early, as `PurgeTombstones` does
  after its grace period, but without `AwarenessExpiry` too: a delayed stale
  update for that client is then accepted as new. This applies to
  `Server.MaxAwarenessClientsPerRoom`.
- **`provider/websocket`: local peers are sent an awareness frame as is only
  when the room applied it exactly as sent.** Otherwise they get the room's
  state for the clients it applied. Previously the frame was always forwarded
  whole, so peers rendered presence the room had refused, discarded as stale,
  or dropped as invalid. This also stops re-broadcasting the equal-clock
  echoes y-websocket clients send of every update they apply, which made each
  awareness change cost about N² frames in a room of N clients instead of N.

### Fixed

- **`crdt`: accessing a root as a different type panics instead of discarding
  it (#293).** The first accessor fixes a named root's type for the document's
  lifetime; a later accessor of another type used to replace the root and lose
  its contents. The existing root is now left unchanged. A root that has only
  arrived in a peer's update has no type yet, so the first local accessor still
  decides it, as in Yjs.
- **`mobile`: a root-type mismatch is returned as an error, not a crash.**
  Methods with an error return return one wrapping `crdt.ErrRootTypeMismatch`;
  `GetText` returns `""`.

## [1.54.0] — 2026-10-22

### Added

- **`crdt.SnapshotContainsUpdateV1(snap, update)`** reports whether a snapshot
  already holds everything a V1 update carries (every struct below its state
  vector, every deletion in its delete set), without integrating the update.
  Matches Yjs `snapshotContainsUpdate`.
- **`crdt.DocContainsUpdateV1(doc, update)`** answers the same question for a
  live document without building a snapshot: it decodes the update first,
  holds the document's read lock only, and checks the update's deletion ranges
  against the store in one forward pass per client.
- **`crdt.ApplyUpdateV1Landed(doc, update, origin)`** applies a V1 update as
  `ApplyUpdateV1` does and, when the apply fails after part of the update
  integrated, also returns a V1 update of exactly that part: the structs this
  call added and the deletions it made.
- **`provider/websocket`: `Server.OnPeerUpdate`, a hook that runs in place of
  the room's own apply of a read-write peer's SyncStep2 or Update.** The hook is
  handed the room, its document, the update's V1 bytes and the origin, and an
  `apply` function that applies the update as the room does without a hook (a
  second call returns `ErrPeerUpdateApplied`; a call after the hook returned
  applies nothing and returns `ErrPeerUpdateHookReturned`), so an embedder can
  refuse an update before it reaches the room or any other peer - a
  per-document size bound, schema validation, write moderation - or hold a lock
  of its own across the apply. An update the hook refuses is not broadcast, is
  answered `SyncStatus(0)` on a Hocuspocus-framed connection, and closes the
  peer: with the code and reason of a `*PeerClose` the hook's error is or
  wraps (1000 or 3000-4999; reason cut to a close frame's 123 bytes), and with
  4205 "Reset Connection" for a plain error, a panic or any other code, as
  `@hocuspocus/server` closes on a rejection. An update `apply` applied is
  broadcast and answered `SyncStatus(1)` whatever the hook returns. Read-only
  peers never reach the hook. The hook is the counterpart of
  `@hocuspocus/server`'s `beforeHandleMessage`. Nil, the default, leaves the
  behaviour unchanged.

### Fixed

- **`crdt`: a zero-length delete range no longer deletes anything.** Applying
  a V1 update whose delete set held a range of length 0 tombstoned the whole
  item containing that clock, so a 6-byte update from any peer could delete
  text another client wrote. Yjs deletes nothing for such a range, so ygo and
  Yjs peers also diverged. Zero-length ranges are now skipped when applied and
  never parked as pending deletions. V2 updates cannot carry one (V2 writes
  each length as `len-1`), but the V2 encoder underflowed on one taken from a
  V1 input, so `UpdateV1ToV2` and other V2 encoding of such a delete set wrote
  an update that failed to decode; the V2 encoder now drops them.
- **`provider/websocket`: a Hocuspocus-framed connection is answered a
  `SyncStatus` (tag 8) for every SyncStep2 or Update it sends.** ygo defined
  the tag but never sent it, so `@hocuspocus/provider`'s unsynced-changes count,
  which only a `SyncStatus(true)` lowers, never returned to zero against ygo,
  and `hasUnsyncedChanges` stayed true for the life of the connection. With
  `HocuspocusFraming` set, every SyncStep2 or Update, under Sync (tag 0) or
  SyncReply (tag 4), now gets exactly one `SyncStatus`, in the order the frames
  arrived: 1 once the room applied it, and for a read-only connection 0 for an
  Update and, for a SyncStep2, 1 when the room already holds everything in it
  and 0 otherwise. Where those updates decode, this is how `@hocuspocus/server`
  answers. ygo answers 0 when the room did not fully apply the update (it
  overflows `MaxPendingItems`, say). For a sync frame that does not decode, ygo
  sends no `SyncStatus` and closes the connection with 1002 (protocol error).
  For a read-only SyncStep2 whose update does not decode, ygo answers 0 and
  keeps the connection. All three differ from `@hocuspocus/server` on purpose
  (see the release notes). Connections on plain y-websocket framing get no
  `SyncStatus`. The read-only SyncStep2 answer uses `crdt.DocContainsUpdateV1`,
  so it takes only the document's read lock.
- **`provider/websocket`: the part of a partly applied update never reached
  the room's other peers.** ygo integrates an update item by item, so one that
  overflows `MaxPendingItems` can leave part of itself in the room, but the
  server broadcast nothing for an update it could not fully apply. It now
  broadcasts that part, and only that part (from
  `crdt.ApplyUpdateV1Landed`), to the room's other peers on either framing.
- **`provider/websocket`: frames a peer sent after the server queued its close
  were still handled.** Once the server queues a close for a connection (the
  1002 above, or 4401 after a failed in-band auth), the read loop handles
  nothing more from it, including frames it has already received, as it
  already did after a context-cause close.

## [1.53.1] — 2026-10-21

### Fixed

- **`provider/websocket`: with `RoomIdleTimeout` set, the idle sweeper now
  reclaims rooms that only `Apply` or a relay delivery touched.** `Apply` and
  `Server.Inject` (both the sync and the awareness paths) cleared the room's
  idle stamp and nothing set it again, while the sweeper collects only empty
  rooms that carry a stamp and the only other stamp is the last peer leaving.
  A room `Apply` created with no peer, or a room `Inject` created on a node
  with no local peer for it, was therefore never swept and never counted
  toward `MaxResidentRooms`; and one `Apply` on an idle room whose last peer
  had left pinned that room until process exit. Each of these calls now stamps
  the room idle when it returns, on every return path, if no peer is connected,
  so such a room is evicted `RoomIdleTimeout` after the last call, durably
  flushed first, and counts toward `MaxResidentRooms`. A room stays resident
  while a call on it is still running. With `RoomIdleTimeout` at zero (the
  default) nothing changes: such rooms stay until `CloseRoom`, as documented.

## [1.53.0] — 2026-10-20

### Fixed

- **`mobile`: `gomobile bind -target=android` failed (#315).** Two separate
  breakages. `gomobile bind` now requires `golang.org/x/mobile` in the bound
  module's dependency graph, and it was not there. Then the generated JNI code
  did not compile: `SyncClient.SetOnStatus`'s parameter was named `o`, which
  gobind also uses for the receiver's local in every method. The parameter is
  now `observer` (source-compatible).

### Changed

- **`mobile/` is now its own Go module, `github.com/reearth/ygo/mobile`.**
  `golang.org/x/mobile` requires Go 1.26, so adding it to the root module would
  have raised the Go floor for every user of the library. The root module keeps
  Go 1.23 and its dependencies unchanged, but no longer contains the `mobile`
  package: direct importers must require `github.com/reearth/ygo/mobile`
  (tagged `mobile/v1.53.0`). `mobile/go.mod` pins `gomobile` and `gobind` as
  tools and builds against the surrounding checkout through a `replace`
  directive: run `go install tool` and `gomobile bind` from inside `mobile/`.
  CI now runs the `mobile/` tests, lint, govulncheck and a real
  Android bind.

## [1.52.0] — 2026-10-20

### Added

- **`provider/websocket`: close a peer with an application close code (#264).**
  When the request context passed to `(*Server).ServeHTTP` is cancelled with a
  cause (`context.WithCancelCause`) that implements `CloseCode() (int, string)`,
  the server now sends the peer a close frame with that code and reason before
  closing the socket. An embedder can end one session with a code in the
  4000–4999 range (for example "session revoked") that a client can tell apart
  from a network drop. A wrapped cause (`fmt.Errorf("...: %w", cause)`) counts.
  Only codes 1000 and 3000–4999 are sent; the reason is truncated to 123 bytes
  and invalid UTF-8 is dropped from it. The peer's input is ignored from the
  cancel on, and the close frame waits at most one second, so a revoked peer
  that stops reading cannot keep writing into the room. Any other cause, or an
  unsendable code, closes the socket exactly as before, with no close frame
  (abnormal closure, 1006).

## [1.51.13] — 2026-10-20

### Fixed

- **`crdt`: deleting or reading a deeply nested shared type used one stack frame
  per nesting level.** A peer can build a document of any depth through many
  small, valid updates. Deleting the outer container, or reading the document
  with `ToJSON`, `ToSlice`, `Entries` or `ToXML`, recursed once per level, so a
  deep enough document ended the process with a fatal stack overflow that
  `recover` cannot catch. At Go's default stack limit that takes millions of
  levels, tens of megabytes of updates and gigabytes of heap, so this was a
  costly denial of service rather than a small-payload crash. Deletion now
  walks the subtree through parent links in the same depth-first order, and
  the readers walk nested types with an explicit stack. Results and their
  order are unchanged.

### Performance

- **`crdt`: `YArray.ToJSON` and `YMap.ToJSON` write JSON directly.** They no
  longer build intermediate slices and maps, and the document's read lock is
  held only while values are copied out; sorting keys and formatting happen
  after it is released. On 10,000-element containers the lock is held 52–76%
  less time than before, `ToJSON` runs 31–87% faster for numbers and 15–17%
  faster for mixed values, takes about as long for objects (−1% to +2%), and
  uses 30–89% less memory. Output
  bytes and errors are unchanged.

## [1.51.12] — 2026-10-20

### Fixed

- **`crdt`: trim partially received ranges when retrying pending updates.**
  Out-of-order overlapping V1/V2 updates no longer duplicate text or array
  elements. Orphaned ranges whose containers were garbage-collected are trimmed
  too, preventing incorrect clocks after checkpoint restore and lost later updates.

### Performance

- **`crdt`: resolve large within-update dependency queues in producer-first order.**
  An immutable range index and iterative scheduler avoid repeated reverse-chain
  retries. Contiguous client tails are processed before dependents, preventing
  deferred tails from scanning a growing set of descendants. Prefix coverage
  reuses the range index so shorter overlapping copies cannot hide a producer.
  Small and entirely blocked queues avoid indexing; remaining unresolved items
  retain the fixed-point fallback and persistent pending limit.
- **`crdt`: loading, merging and out-of-order applying a text that several
  peers typed into in turn no longer take seconds** (#311). For five peers
  taking 20,000 turns (about 149,000 characters), loading the full state went
  from ~200 ms to ~8 ms, `MergeUpdatesV1` of that state plus 500 updates from
  ~1.8 s to ~4 ms, and applying the 20,000 updates newest first from ~3.1 s
  (6.8 GB allocated) to ~12 ms. Each path retried every blocked struct until
  nothing changed, and with clients interleaved each retry made little
  progress:
  - a blocked struct now waits on the one clock it is missing and is retried
    when that client's clock passes it, both for a single update's queue after
    the dependency walk above and when parked updates are drained;
  - `MergeUpdatesV1`/`V2`, `DiffUpdateV1`/`V2`,
    `EncodeStateVectorFromUpdate`/`V2` and `UpdateV1ToV2`/`UpdateV2ToV1`
    follow each origin chain once when inferring parents, instead of
    re-scanning every struct until no parent changes.

  Results are unchanged and match Yjs for randomized multi-peer histories
  delivered in order, reversed, shuffled, as full state and merged. Reported
  with a proposed approach by @melodysdreamj.

## [1.51.11] — 2026-10-14

### Fixed

- **`crdt`: a write into a nested type that a concurrent peer deleted no
  longer stays live.** Yjs drops it: `Item.integrate` deletes an item whose
  parent is deleted, and an item whose parent was collected becomes a GC
  struct. ygo kept it live, so `InsertSetFromDoc` and the delete set differed
  from Yjs while `ToJSON`/`ToXML` matched. A nested type inserted into a
  collected container also let its own children integrate live. Such items
  are now deleted, and an orphan is stored as a GC struct with no content or
  origins, so it is no longer re-encoded with its content and its children are
  orphaned too. Yjs fixtures in `crdt/testdata/stranded_yjs_fixtures.json`
  pin the live and deleted sets for V1 and V2.

## [1.51.10] — 2026-10-14

### Fixed

- **`crdt`: a small crafted V2 update could pin a CPU core.** Since v1.51.8,
  `ApplyUpdateV2` scans group headers before decoding an update with more than
  one client group. For a JSON item, that scan stepped over each declared value
  without reading any bytes, so a length the update could never supply cost up
  to about a million iterations per item. An update of a few dozen bytes could
  spin for seconds, and a crafted one far longer, before being rejected. The
  scan now skips V2 JSON content in constant time. V1 updates and valid V2
  updates are unaffected.
- **`persistence`: the bundled stores keep large incremental updates instead
  of refusing them, and every edit after them.** `MemoryPersistence`,
  `FilePersistence` and `sqlite.Store` check an update in `AppendUpdate` by
  decoding it alone into a scratch document, which took the crdt default
  pending cap of 100,000. Decoded without the room's stored state, an update
  parks every struct that depends on that state, and when its client already
  has edits stored, that is every struct in it. So an update the room had
  applied was refused with `crdt: invalid update` whenever more than 100,000
  of its structs depended on stored state: any update of more than 100,000
  structs from a client with stored edits, or a batch of smaller updates the
  server coalesced past that count. With the server's default write
  coalescing, the refused batch stayed queued and every later edit in the room
  was merged into it and refused with it, so the room stayed in memory after
  its last peer left, and every edit since the first refused write was lost
  when it closed. The scratch document now has no pending cap: it is discarded
  after the one decode, and the decoder's per-update item limit already bounds
  what it can park. Updates that do not decode are still refused. The three
  stores share the check (`internal/updatecheck`), and the `AppendUpdate`
  godoc says how a custom adapter should build its scratch document.
- **`provider/websocket`: `BroadcastUpdate` and the cluster relay no longer
  refuse large incremental updates.** `BroadcastUpdate` checked an update the
  same way, so it returned `ErrInvalidUpdate` for an update of more than
  100,000 dependent structs that the room had already applied. A clustered
  node runs that check after `Server.Inject` applies a relayed update to its
  room, so such an update reached the room and never the node's own peers.
  `BroadcastUpdate` now uses the stores' check; each room's document still
  enforces `MaxPendingItems` when it applies an update.
- **`crdt`: the comment on the default pending cap no longer says it matches
  the decoder's per-update limit.** It is 100,000; the per-update limit is
  2^20.

## [1.51.9] — 2026-10-12

### Performance

- **`crdt`: avoid unrelated-key conflict scans during map integration.** New
  keys and causal replacements after the current key winner bypass the scan;
  contended writes consider only the same key. XML children and attributes keep
  separate conflict orders, so concurrent child order is independent of delivery.

## [1.51.8] — 2026-10-11

### Fixed

- **`crdt`: an update with several groups for one client applied the overlap
  twice.** When a V1 or V2 update carried more than one wire group for the same
  client, each group was trimmed only against the state from before the update,
  so overlapping structs were integrated again: the store held duplicates, the
  text showed repeated content and the state vector went backwards, with no
  error. ygo now matches yjs, which keeps only the last group for each client
  and drops earlier groups without integrating them. An update whose group
  framing is malformed is rejected before any group is integrated, so a bad
  later group can no longer leave the earlier ones applied. This is a behaviour
  change for such updates: content found only in an earlier group for a client
  is no longer applied. yjs and ygo never encode repeated groups, so their
  updates are unaffected. The pending-limit preflight counts only the groups
  that are integrated, so a dropped group can no longer cause a rejection.
  `MergeUpdatesV1/V2`, `DiffUpdateV1/V2`,
  `EncodeStateVectorFromUpdate(V2)` and the `ContentMap` constructors apply the
  same rule, so merging or diffing such an update no longer changes what it
  applies. (#305, #308)
- **`crdt`: rejecting some crafted incomplete updates allocated far more than
  their size.** The pending-limit preflight kept a full decoder copy for every
  blocked wire group whose dependency was present in the update but could never
  resolve, such as a dependency cycle or a client that reaches a clock only
  through a gap or a skip. A 6–10 MiB update could allocate up to 470 MiB
  before being rejected. Preflight now keeps a small record per blocked group
  and its blocked structs as compact varints, and rules out dependencies a
  client can never reach before keeping anything. Rejecting these updates now
  allocates at most about 11 times their size, and in linear time. Updates that
  can resolve are still accepted. (#306)

## [1.51.7] — 2026-10-11

### Fixed

- **`crdt`: a complete checkpoint could be rejected by the pending limit.**
  When a V1/V2 update's structs depended on other structs later in the same
  update, they were parked as pending and counted against the cross-update
  pending limit, so a large but complete document state (for example a
  many-client checkpoint) failed to apply. Dependencies inside the update are
  now resolved first, and only structs still missing after that count against
  the limit. A rejected update adds nothing to the persistent pending queue,
  but changes integrated before the rejection are not rolled back. Preflight
  keeps one cursor per wire group rather than metadata for every blocked
  struct, so incomplete updates stay cheap to reject. The pending limit, wire
  format and public API are unchanged. Thanks to @kovaa-dev.

## [1.51.6] — 2026-10-11

### Performance

- **`crdt`: replacing a map value no longer scans unrelated keys.** Direct
  replacements after the previous rightmost value skip the shared-list scan.
  Concurrent and non-adjacent replacements retain conflict resolution.

## [1.51.5] — 2026-10-09

### Performance

- **`crdt`: garbage collection after a transaction no longer rescans each
  client's history once per deleted range.** `gcTxnDeleteSet` started every
  range lookup at the start of the client's structs, so many sparse deletions
  rescanned the same prefix. It now binary-searches for the struct containing
  the range start; results are unchanged. At 50,000 structs a GC pass over
  sparse ranges drops from about 212 ms to 0.28 ms. Thanks to @kovaa-dev.

## [1.51.4] — 2026-10-09

### Fixed

- **`crdt`: text inserts picked up formatting yjs clears (#285).** `ApplyDelta`
  inserts, `InsertEmbed`, and `Insert` with attributes inherited the formatting
  around the cursor. They now clear every attribute they don't name, as yjs
  `insertText` does; cleared and restored markers follow yjs's order. `Insert`
  with nil or empty attributes still inherits, as yjs `insert` does with the
  argument omitted.

- **`crdt`: formatting emptied by a remote delete was never cleaned up (#284).**
  yjs deletes format markers left covering no text after a remote transaction;
  ygo kept them, so later text inherited stale formatting. ygo now runs the same
  cleanup, as a local transaction with a nil origin, and only on texts yjs would
  clean (not on a root first accessed after its markers arrived).

- **`crdt`: formatted inserts dropped the right origin yjs keeps (#287).**

- **`crdt`: two identical documents could clean up the same update
  differently.** Delete sets were applied in map order. They now apply, and
  retry when parked, in yjs's order, and V1 writes delete-set clients
  descending like yjs and V2.

### Changed

- Applying a remote update to formatted text may be followed by a local,
  nil-origin cleanup transaction with its own update and observer events. The
  default `UndoManager` captures it, as yjs's default tracked origins do.
- A remote update that adds formatting to a text now walks that whole text, as
  yjs does (about 170µs per update on a 100k-character document). Plain text is
  unaffected. A random-position `InsertEmbed` into heavily fragmented formatted
  text costs a full walk too.
- V1 encodings list delete-set clients in descending order. Decoders accept
  either order.

## [1.51.3] — 2026-10-08

### Fixed

- **`crdt`: applying an update no longer merges same-client items that were
  inserted toward different right neighbours.** `ApplyUpdate`
  merged adjacent, clock-contiguous items from one client without checking
  that the right item was inserted directly after the left one and that both
  had the same right origin, and `RunGC` merged tombstones the same way. The
  merged item kept only the left item's right origin. A peer that received
  the items in one apply (a late joiner, an offline client catching up, a
  server loading a stored state) then placed the next concurrent insert inside
  that run differently from the peers that received the items one by one, and
  every later encoding of its state (a sync step 2, a compacted state) gave
  the right item's characters the wrong right origin, for ygo and Yjs alike.
  Items now merge only under Yjs's `Item.mergeWith` conditions. States that
  were already encoded with the merged items keep the wrong right origins.

## [1.51.2] — 2026-10-08

### Fixed

- **`crdt`: a struct parked before its root type was first accessed was lost.**
  When an update for a root (`"t"`) arrived ahead of a dependency, its structs
  were parked with a placeholder parent; calling `GetText("t")` (or any root
  accessor) for the first time before the dependency arrived left them pointing
  at the discarded placeholder, so they never appeared in the type and peers
  diverged permanently. First access now repoints parked structs too (#290).

## [1.51.1] — 2026-10-07

### Fixed

- **`crdt`: undo restored a deleted nested type empty.** `ContentType.Copy`
  shared the original type, whose children were all tombstoned, and
  `UndoManager` never collected a nested type's children for redo. Deleting a
  map key holding `YText("Hello")` and undoing gave `""`. Undo now redoes the
  container first and re-inserts its children into a fresh copy, matching
  yjs's `redoItem`; undo → redo → undo unwinds fully.

- **`crdt`: `UndoManager` could revert or lose other peers' edits.** A stack
  item stored one state-vector span, and merging two captured transactions
  widened it over every clock in between, so a remote insert that landed
  between them was undone too. Undo also overwrote a map key a remote peer had
  set since. Stack items now record each captured transaction's own
  insertions and deletions, as yjs does, and map redo keeps a newer remote
  value. Related fixes found on the way: two merged first edits on a fresh doc
  lost the first one; an item inserted and deleted within one capture window
  came back on undo; edits inside a nested type were not captured, so undo
  removed them without restoring what they overwrote; and an edit made right
  after an undo merged into the older stack item, so the next undo reverted
  both. Where yjs's own redo drops a value restored into a redone nested map,
  ygo keeps it, so every peer converges.

- **`crdt`: `YArray.Get` could panic or return the wrong element after undo,
  redo or `Move`.** Four causes, found by a new random undo/redo/move harness:
  undo/redo did not shift search markers (`index out of range [-1]`); a
  `Move` left a stale insert hint behind; undoing a `Move` left its target
  pointing at the dead move, so the element counted in `Len` but rendered
  nowhere; and `ToSlice` dropped a moved nested type that `Get` returned.
  Deleting the winning move now hands the target to the next live move by the
  same rule integration uses, once per parent at commit.

- **`crdt`: V1 updates carrying `ContentJSON` were unreadable by yjs, and yjs's
  were unreadable by ygo.** ygo wrote and read V1 `ContentJSON` values as lib0
  `Any`; yjs writes one `JSON.stringify` string per value. V1 now matches yjs
  (V2 already did), and still reads the old `Any` form, which re-encodes in
  the new one. `YArray.Get`/`Slice`/`ForEach` and `YMap.Get`/`ForEach` also
  skipped `ContentJSON` values that `ToJSON` showed. Embed and format values
  are no longer HTML-escaped when encoded, matching `JSON.stringify`.

- **`crdt`: `Transaction.Local` was `true` for every transaction.** Applying a
  remote update now reports `false`, as documented and as in yjs, and a
  default `UndoManager` no longer captures remote updates.

- **`crdt`: staging a detached type into its own staged content crashed with a
  stack overflow.** `YMap.Set`, `YArray.PushType`/`InsertType` and
  `YXmlFragment.Insert` now panic at the call site when the result would
  contain itself, like the existing double-staging check.

- **`crdt`: a `YArray.Move` could be lost or rendered in the wrong place.**
  A client moving an element it had already moved did nothing, because the
  new move lost arbitration to its own earlier one; the latest move by a client
  now wins, by one rule applied at integration, pending-move resolution and
  re-arbitration (#276). Undoing the delete of a moved element restored it at
  its pre-move position; it now returns to the move destination (#277).
  `YArrayEvent.Delta` now reports undoing a move, a target passing to another
  move, and deleting a moved element (#275).

- **`crdt`: `RunGC` could make peers diverge on maps.** Its tombstone merge
  pass merged items of different map keys and left a key's map entry pointing
  at an absorbed item, so a later concurrent `Set` diverged. Merges now require
  the same parent, key and move owner, as yjs's `mergeWith` does (#282).

- **`crdt`: remaining `UndoManager` differences from yjs.** Restored map values
  now compete in yjs's first-delete client order, runs yjs would merge are
  restored as one item (so a concurrent insert no longer lands inside them),
  and a remote tombstone inside a deleted map no longer blocks restoring the
  key (#278).

- **`crdt`: one detached XML node could be staged into two parents** (#279),
  **XML attributes stored as `ContentJSON` read as missing, and map reads
  returned the first value of a multi-value item** where yjs returns the last
  (#280).

- **`crdt`: `YMap.Set` could silently lose a write.** It used the replaced
  entry's first ID as the new item's origin. When the entry was a merged run
  from yjs (two sets of one key in one transaction, then a delete), a writer
  with a lower client ID than the run's author kept the value locally, but every
  other peer and yjs dropped it. `Set` and XML `SetAttribute` now take the
  entry's last ID, as yjs does, and a split entry keeps its key pointing at the
  last unit (yjs `splitItem`), so this also holds for runs a pre-1.51.1 ygo
  peer has already split.

- **`crdt`: `YText.ApplyDelta` dropped embeds,** so copying a text with
  `ApplyDelta(ToDelta())` or forwarding observer deltas lost every embed and its
  formatting. Embeds are now inserted, byte-identical to yjs's `applyDelta`.

- **`crdt`: values JSON cannot encode were silently written as `null`** in
  embeds and text attributes (#283). Functions, channels and complex numbers
  now panic at the call. Non-finite numbers are kept (a yjs peer can send them)
  and written as `null` individually in V1, as `JSON.stringify` does. Values
  are normalised to the lib0 `Any` form at the call (`json.Number`, typed
  slices and maps, structs, pointers), so a value that encoded in V1 can no
  longer make every later V2 encode of the doc panic.

- **`crdt`: undoing the delete of a re-moved element** now steps back through
  each of its moves.

### Changed

- `YXmlFragment.Insert` (and `InsertElement`/`InsertText`) panic when a node
  is already attached, staged on another parent, or passed twice.
- `YText.Insert`, `InsertEmbed`, `Format` and `ApplyDelta` store values in
  normalised form (an `int32` reads back as `int64`, a struct as
  `map[string]any` using its JSON tags), and panic on functions, channels,
  complex numbers, nesting deeper than 100 levels, and shared types or `*Doc`
  anywhere in a value (previously written as `{}` in V1, failing V2).
- When another client's restored copy of a moved element owns its moves, a
  later move by a third client can win where the original mover's would have.
  Every peer still agrees.
- Reusing a child of a detached XML node that was never attached in another
  parent now panics; the node is still staged on its first parent. Delete it
  from that parent first.
- When the same client moves an element twice, the second move wins.
- `Transaction.Local` is `false` inside `ApplyUpdate`, `ApplyUpdateV1` and
  `ApplyUpdateV2`. Observers that read it now see `false` for remote changes.
- `UndoManager` never captures remote updates, even with
  `WithTrackedOrigins` naming the remote origin (yjs would capture them).
- `UndoManager` captures edits nested inside a tracked type.
- `Undo`/`Redo` discard stack items that would change nothing and apply the
  next one, so one call can undo an older step; they return `false` when
  nothing changed, even if the stack was not empty.
- An item inserted and deleted within one capture window stays deleted on
  undo. Call `StopCapturing` between the two to undo them separately.
- ygo 1.51.0 and older cannot read V1 updates carrying `ContentJSON` written
  by this version or by yjs. V2 is unaffected.
- A yjs `undefined` inside `ContentJSON` re-encodes as `null`, as it already
  did for `ContentAny`.

## [1.51.0] — 2026-10-06

### Fixed

- **`crdt`: an update carrying a skip struct silently lost the content that
  later filled the gap (#251).** A skip struct marks clocks the sender
  withheld. Both `ApplyUpdateV1` and `ApplyUpdateV2` treated it as the
  opposite — clocks the receiver already had — and advanced the client's
  clock over the hole. Structs after the skip integrated with no predecessor,
  and the update that later filled the gap was discarded as already
  integrated. No error was returned. The doc's encoded state was also
  corrupt: it renumbered the post-skip structs into the hole, so yjs threw
  `TypeError` (in `Item.getMissing`) applying it.

  Skip structs come from merging non-contiguous updates from one client
  (`MergeUpdatesV1`/`MergeUpdatesV2`, or yjs's `mergeUpdates`, whose output is
  byte-identical). The websocket persistence worker produces such merges when
  concurrent committers enqueue out of clock order across a coalescing flush,
  so an adapter that replays its stored log update by update could lose
  writes. The bundled adapters rebuild with `MergeUpdatesV1` over the whole log,
  which heals the gap, so they were not affected on load.

  Structs after a skip now park until the missing range arrives, matching yjs
  13.6.30 in both arrival orders. `TestUnit_ApplyUpdateV1_SkipStruct` asserted
  the old behaviour and now asserts yjs's.

- **`crdt`: `UpdateV1ToV2` and `UpdateV2ToV1` returned an empty update for any
  incremental or delete-only input.** Both converted by integrating into a
  scratch doc and re-encoding its state, so structs whose clocks did not start
  at 0 parked there and a delete set naming items the scratch doc lacked was
  dropped. They now convert at the struct level, like `MergeUpdatesV1`, and
  match yjs's `convertUpdateFormatV1ToV2` / `convertUpdateFormatV2ToV1` byte
  for byte. Only a first, self-contained update converted correctly before.

- **`crdt`: `EncodeStateAsUpdateV1`/`V2` left out structs and deletions still
  parked on a missing dependency.** A snapshot taken while anything was parked
  lost it for good once the filler arrived. Both now merge in the parked
  structs and delete set, as yjs's `encodeStateAsUpdate` does with
  `pendingStructs`/`pendingDs`, and match its output byte for byte. `OnUpdate`
  payloads are unchanged. Reported with a reproduction by @sjawhar on #257.

## [1.50.0] — 2026-09-10

### Added

- **`cluster/redis`: an at-least-once delivery tier built on Redis Streams
  (#206).** `Config.Transport` selects it; the zero value is `PubSub`, so every
  existing deployment is unchanged and no new field has to be set.

  Redis pub/sub is at-most-once by Redis's own definition: a subscriber that
  cannot keep up loses the message for good, and no amount of client-side
  buffering changes that. #187 asked for "no silent divergence on
  backpressure" and PR #200 could only bound the damage. This tier delivers a
  bounded version of it: each room becomes a Redis stream, and a reader that
  stalls or restarts resumes from where it left off.

  The guarantee is bounded and stated as such: **at-least-once within
  `min(StreamRetention, StreamMaxLen / publish-rate)`** — defaults 60s and 4096
  entries, the two enforced separately (`MAXLEN ~` inline on `XADD`, `XTRIM
  MINID` on a `TrimInterval` sweeper), so whichever binds first is the real
  window. 60s matches y-redis's own `REDIS_MIN_MESSAGE_LIFETIME`. It is not a
  no-loss guarantee: a reader lagging past its room's window loses what was
  trimmed underneath it, and `StreamStats.Gaps` makes that loss provable rather
  than silent.

  Sync streams are read from the **oldest retained entry**, not the tail. V1
  updates are idempotent, so replay is harmless — which eliminates the race
  between loading a snapshot and starting to read, and makes late-joiner
  catch-up fall out for free. No cursor is persisted anywhere; a lost cursor
  costs a replay, not a loss.

  Under lane backpressure the reader declines to advance its cursor rather than
  merging or dropping the backlog. The entries stay in the stream and are read
  again next cycle, so backpressure toward Redis is safe here for the first
  time — what it costs is lag, and lag past the window shows up as `Gaps`.

  Awareness gets its own stream, read from the tail and never replayed. Sharing
  the sync stream would let heartbeat traffic evict sync entries out of the
  retention window, and replaying presence would resurrect clients that are
  long gone. Awareness entries are excluded from gap accounting for the same
  reason.

  New `Config` fields: `Transport`, `StreamPrefix`, `StreamRetention`,
  `StreamMaxLen`, `AwarenessMaxLen`, `AwarenessRetention`, `Readers`,
  `TrimInterval`, `ReadBlock`. `New` **rejects** rather than silently adjusts:
  an unknown `Transport`; a client `PoolSize` not greater than `Readers`; a
  `TrimInterval` not less than `StreamRetention`; and a `ReadBlock` outside
  `[1ms, 250ms]` — 250ms because a blocked `XREAD` cannot be interrupted, so
  that value is also how long `Close` and a newly activated room may wait, and
  1ms because go-redis truncates sub-millisecond values to `BLOCK 0`, which
  Redis reads as "block forever". Nothing is validated in `PubSub` mode.

  New `StreamStats` and `(*Relay).StreamStats()` report `Replayed`, `Gaps`,
  `Restarts`, `Trimmed`, `Stalled` and `Deferred`. `Gaps` counts provable
  losses via a sequence number that is monotonic per **(node, stream)** — a
  per-node counter would report a hole every time a node published to a second
  room — and should be alerted on by presence, not by rate. `Stalled` and
  `Deferred` count the two reasons a cursor advance is declined and are kept
  apart deliberately: one asks for capacity, the other is an activation bug.
  `StreamStats` is separate from `Stats` because each type's fields are
  permanently zero under the other tier.

  Pub/sub remains **supported, not deprecated**: `PUBLISH` costs nothing, while
  `XADD` is a write with replication, AOF/RDB, and memory proportional to
  `retention × rate × update size`. At-most-once is a legitimate choice.
  Migration is `Both` mode, which publishes to and reads from both tiers and
  needs no deduplication — roll every node to `Both`, then roll every node to
  `Streams`. Redis Cluster is deliberately unsupported: a multi-key `XREAD`
  needs one hash slot, and forcing one would bake `Readers` into key names, so
  a config typo would have two nodes addressing different streams for the same
  room. See [docs/CLUSTERING.md](docs/CLUSTERING.md).

  Review fixes folded into the tier before release: a sync payload pushed onto
  a lane whose worker was retired between the reader resolving it and the push
  no longer advances that stream's cursor, so the entries are re-read for the
  successor residency instead of being skipped; a **negative** `ReadBlock` is
  rejected as documented rather than defaulted to 250ms (only the unset value
  defaults); the `XTRIM MINID` cutoff is derived from the **Redis server's**
  clock via `TIME` rather than the application host's, so a skewed app node can
  no longer trim entries that are still inside the window (a failed `TIME`
  skips the sweep), and the sweep pipelines its `XTRIM`s in chunks instead of
  one round trip per key, which the 10,000-room target needs to finish inside
  `TrimInterval`. Three documentation overclaims were corrected with them:
  `StreamStats.Gaps` detects jumps only after this process has observed a
  baseline for a source (loss during a reader's own downtime is bounded by the
  retention window, not reported), and the idle `XREAD` rate is room-dependent
  — `Readers × ceil(2 × rooms ÷ Readers ÷ 512) ÷ ReadBlock`, i.e. ~160/s at
  10,000 rooms, not the 16/s that holds only for a single batch per reader.

## [1.49.5] — 2026-09-02

### Fixed

- **`provider/client`: a rejected auth token could still reach a second
  attempt.** v1.49.3 (#238) taught the two PROACTIVE handshake writes — the
  Auth frame and SyncStep1 — to recognise a rejection that was already sitting
  unread when the write failed. But the client also writes in RESPONSE to the
  server's handshake: reading the server's own SyncStep1 makes it answer with a
  SyncStep2 reply, and that write is in the same race. When the rejection won
  it, the reply write failed with EPIPE, surfaced as an ordinary retryable I/O
  error, and `runReconnectLoop` dialled again with a token the server had
  already refused.

  Two of the session's FIVE write sites were covered; the SyncStep2 reply, the
  awareness-query reply, and `flushLane`'s own write (which sends a local edit
  queued while the handshake is still in flight) were not. The classification
  now happens in a single place that every write site reaches.

  A source-level guard, `TestUnit_EveryWriteSiteClassifiesAuthRejection`, now
  asserts that every error-checked connection write routes through it. This bug
  reached `main` twice by the same mechanism — a write site nobody had written
  a behavioural test for — and a behavioural test can only ever cover the sites
  someone thought of. The guard caught the `flushLane` site during this very
  change, after it had already been missed once.

  The fix also removes a latent contract violation introduced with #238's:
  `classifyHandshakeWriteErr` called `ReadMessage` on the connection while the
  read-pump goroutine was also in `ReadMessage`, which gorilla explicitly
  forbids ("no more than one goroutine calls the read methods"). That is also
  why it was unreliable — the pump and the classifier raced for the very frame
  the classifier was looking for, so whichever lost saw nothing.
  `classifyWriteErr` instead consults the pump's existing channels, which is
  race-free: frame handlers run from `runLoop`'s own select, so there is
  exactly one consumer at any moment.

  Impact is unchanged from #238 and still limited: the connection terminated
  correctly with `ErrAuthRejected`, so there was never an infinite retry, hang,
  or data loss. A rejected client made two authentication attempts instead of
  one, which matters where a server counts auth failures for rate-limiting or
  lockout.

  Present since v1.48.0, and only narrowed by v1.49.3. It kept failing
  `TestClient_Auth_WrongTokenIsTerminal` intermittently on `main` after that
  release — reproduced here at `authCalls=2` on run 46 of 400, reporting
  `send sync step 2 reply: ... write: broken pipe`. The new
  `TestClient_Auth_RejectionSurvivesSyncReplyWriteFailure` forces that timing
  deterministically. Mutation-checked in both directions: unguarding the reply
  site fails only the new test while #238's still passes, and unguarding the
  proactive writes fails only #238's — so the earlier test structurally could
  not have caught this (#240 follow-up).
## [1.49.4] — 2026-09-02

### Fixed

- **`provider/websocket`: a failing `MemoryPersistence` fold was retried on every
  write.** The adapter folds a room once it has accumulated `CompactEvery`
  un-folded records, and the ledger's progress mark advances only on success —
  deliberately, so records cannot pile up unnoticed behind a fold that never
  runs. But the trigger compares the outstanding count against a fixed
  threshold, and a failed fold leaves that count above the threshold, so the
  fold was re-attempted on *every* subsequent write rather than once per
  `CompactEvery` writes.

  Each retry pays a full merge over a log the failed retry could not shrink, so
  the cost is quadratic in the write count. Measured with `CompactEvery=10` and a
  fold that fails after doing its read+merge: 800 writes cost 791 attempts and
  320,355 merged records before, 7 attempts and 1,270 merged records after — the
  gap widens with scale (33× fewer merged records at 100 writes, 252× at 800).

  The automatic trigger now backs off: each consecutive failure doubles the
  number of writes before the next attempt, capped at 64× the base cadence, and
  the first success resets it. The cap is deliberate — a fold that never runs is
  a log that never shrinks, so the retries have to continue and the un-folded
  backlog has to stay bounded. Backing off in units of writes rather than
  wall-clock keeps a quiet room from spinning and lets a recovered store be
  retried on its next writes instead of after a sleep unrelated to its load.

  This is safe precisely because a failed fold is not a durability event: the
  updates are already stored, and an un-folded record is still a stored record.
  The reasoning does not transfer to the store path.

  Backoff governs only the automatic trigger. An explicit `Compact` call,
  `LoadDoc`, and the server's `CompactableAdapter` path all still fold on
  demand; `Server.CompactEvery` has its own damping and was never affected.

  Present since v1.49.0 (#239).

### Changed

- **`modernc.org/sqlite` v1.34.5 → v1.39.0** (with `modernc.org/libc`,
  `mathutil` and `memory` pulled along). Five minor versions of upstream fixes
  for the pure-Go SQLite driver behind `persistence/sqlite` and
  `provider/client`'s local store.

  v1.39.0 is the ceiling, not the latest: v1.39.1 requires Go 1.24 and the
  current v1.57.0 requires Go 1.25, while this module's floor is Go 1.23. Going
  further means raising that floor, which is a breaking change for consumers and
  a separate decision — see `.github/dependabot.yml`, where gomod version
  updates are disabled for exactly this reason (security updates still flow).
  The `go` directive normalises from `1.23` to `1.23.0`; the floor is unchanged
  and no `toolchain` directive is introduced.

## [1.49.3] — 2026-09-01

### Fixed

- **`provider/client`: a rejected auth token could be retried.** `Options.Token`
  is documented as terminal — a server that refuses the token is reported once,
  never retried — and `runReconnectLoop` enforces that by returning on
  `ErrAuthRejected` before its backoff sleep. But both detectors for a rejection
  live on the READ path: the `PermissionDenied` data frame and the 4401 close
  code. The client writes the Auth frame and then immediately writes SyncStep1
  without waiting for a reply, so when the server's rejection and close won that
  race the SyncStep1 *write* failed, the read loop was never entered, and the
  failure surfaced as an ordinary retryable I/O error. The reconnect loop then
  dialled again with a token the server had already refused.

  The rejection was not actually lost when this happened — data the peer sent
  before closing stays readable even after the local write fails with `EPIPE` —
  so the client was discarding evidence it already had. A handshake write
  failure now drains the read side, bounded by 250ms and gated on
  `Options.Token` being set, and reports `ErrAuthRejected` when it finds the
  rejection in either form.

  Present since v1.48.0. Observed as intermittent CI failures of
  `TestClient_Auth_WrongTokenIsTerminal` with `authCalls=2` on v1.49.0's and
  v1.49.2's `main` runs; that test could not reproduce it on demand, so the new
  `TestClient_Auth_RejectionSurvivesHandshakeWriteFailure` forces the condition
  deterministically with a test hook between the two handshake writes.

  Impact is limited: the connection still terminates correctly with
  `ErrAuthRejected`, so there was never an infinite retry, a hang, or data loss.
  A rejected client made two authentication attempts instead of one, which
  matters where a server counts auth failures for rate-limiting or lockout.

## [1.49.2] — 2026-09-01

### Fixed

- **Benchmarks: the observed-transaction benchmark could not measure what it
  claimed.** Test-only; no library source changed in this release. Three
  separate flaws made the #180 suite agree with the performance claims in #189
  instead of testing them, which let one claim survive review and
  implementation before measurement showed it was backwards.
  - The pre-existing `BenchmarkObservedTxn_Apply` is blind by construction: a
    single client appending merges into a handful of `ContentString` items, so
    its observer walk is O(items) and effectively O(1) however many characters
    the document holds.
  - Its replacement measured a document that grew while being measured. Every
    iteration inserts, and Go picks `b.N` by timing progressively larger runs,
    so the reported ns/op tracked `b.N` rather than the size named in the
    sub-benchmark. `n=1000/observed` reported 114,392 ns/op before the fix and
    ~7,300 ns/op after: roughly 16x of the original figure was artifact. The
    document is now rebuilt, with the timer stopped, once it drifts 2% past
    `n`.
  - The fixture was O(n^2) — two encode+apply round trips per character, so 4k
    characters took 60ms and larger sizes were untestable. It is now linear:
    50k builds in 103ms.
- **Benchmarks: `BenchmarkDeleteSet_IsDeleted` sampled the wrong range
  counts.** It covered 1/10/100/1000 and skipped 0, 2, 4, 8 and 16. A
  transaction's delete set holds one range per distinct deleted region, so
  ordinary editing produces 0 or 1 and a pure insert produces an empty set —
  the omitted region is where every real workload sits. `computeDelta` calls
  `IsDeleted` once per pre-existing item, so sub-nanosecond differences there
  are multiplied by the document's item count on every observed transaction.

See #189 for the measurements this produced, including one proposed
optimisation that was implemented, reviewed, measured, and rejected.

## [1.49.1] — 2026-08-25

### Fixed

- **`crdt`: `ApplyUpdateV2` silently dropped document content when the update
  contained GC structs.** The V2 client-group loop short-circuited `case 0`
  (GC): it recorded the collected range in the transaction's delete set, then
  advanced `clock` and `continue`d. Nothing was appended to the store for that
  range and the group's `existingEnd` watermark never moved, so the client's
  struct list had a hole in it. Every subsequent struct from that client then
  tripped the same-client clock-gap check and was parked in `store.pending`
  with a `missing` watermark that could never be satisfied, because the
  predecessor it was waiting for had arrived in this same self-contained
  update. `ApplyUpdateV2` returned `nil` throughout, so callers saw success
  and a quietly smaller document. Because origins are cross-client, one
  stalled client cascaded: items in other clients whose `origin` pointed into
  the stalled range stalled behind it. Measured on 94 real documents written
  by `yrs`: `yjs@13.6.32` read 974 nodes and 951 edges, ygo read 535 and 451,
  and 63 of the 94 documents came out wrong — the largest losing 45 of 46 map
  entries. The V1 decoder has always been correct here, and its comment names
  this exact failure ("track progress so subsequent items in the group are not
  falsely gapped"): it decodes a GC struct into a placeholder `Item`
  (`ContentDeleted`, `Deleted: true`, no parent) and runs it through the same
  clock-accounting, park and offset logic as every other struct, appending it
  to the store via the `Parent == nil && Deleted` branch. The V2 path now does
  the same, so a GC struct occupies its clock range instead of leaving a hole.
  The delete-set entry is retained alongside it, so already-held items in the
  range are still tombstoned and never-seen ranges still park in `pendingDs`.
  Reproducible with `yjs` alone — no `yrs` involved — with a two-peer document
  that deletes nested shared types (#231).

- **`crdt`: `tryIntegrate` appended a partially-overlapping GC placeholder
  untrimmed.** Both decode loops trim a GC placeholder to its not-yet-integrated
  suffix before `store.Append` (offset + `Content.Splice`), but the pending-queue
  retry did not. A GC placeholder parked for a same-client clock gap can be
  retried after the store's clock for that client has advanced INTO — but not
  through — its range, and the retry then appended the original item, leaving two
  structs covering the same clocks in a per-client list that `Append` and the
  state vector both assume is contiguous and ordered. Pre-existing on the V1
  path; the V2 GC fix above makes it reachable from V2 as well, since GC structs
  now become items that can enter the pending queue at all.

### Added

- **`crdt/testdata/gc_yjs_fixtures.json` and
  `testutil/gen_fixtures_gc.js`: conformance fixtures whose updates contain GC
  structs.** Every other fixture file here is built from a single-client
  document with no deletion history, so **not one of the 202 pre-existing V2
  fixtures carried a single GC struct** — verified by decoding all of them with
  `Y.decodeUpdateV2` and classifying each struct. That is why #231 shipped: the
  V2 GC branch had no external-encoder coverage at all. The two existing
  GC-specific tests (`gc_container_parent_test.go`,
  `gc_container_attr_misgraft_test.go`) do exercise V2, but they encode with
  `EncodeStateAsUpdateV2`, and a self round-trip cannot catch a decoder that
  disagrees with an external encoder. The only tests that hand-built a GC
  struct onto the wire fed it through `ApplyUpdateV1`.

  Three scenarios (map, array, XML fragment), each two-peer with real
  deletions, carrying 30, 12 and 8 GC structs. Two peers matters: a
  single-client document produces no cross-client origins, and it was the
  cascade through those origins that turned #231 from a lost item into a lost
  document. The generator asserts every row still contains GC structs, and
  `TestConformance_GCFixtures_ActuallyContainGCStructs` asserts it again on the
  Go side, so a future yjs GC-heuristic change cannot silently empty this
  coverage back out to plain Items. Worth recording for anyone extending the
  file: deleting **plain values** never produces a GC struct — yjs only
  substitutes a placeholder once the deleted item's *parent* has been
  collected, so the deleted content has to be a nested shared type. Measured
  while writing this: deleting nested `Y.Map`s from a map or an array, or
  `Y.XmlElement`s from a fragment, yields one GC struct each; deleting a run of
  plain array values or a span of `YText` yields zero (#232).

## [1.49.0] — 2026-08-21

### Added

- **`provider/websocket`: `MemoryPersistence.Compact` and a `CompactEvery`
  field.** `Compact(ctx, room)` folds a room's appended update log into one
  blob on demand, satisfying the optional `CompactableAdapter` interface so
  `Server.CompactEvery` and on-unload compaction apply to this adapter too —
  additively, on top of the threshold below. `CompactEvery int` bounds how
  many appended updates a room accumulates before `MemoryPersistence` folds
  itself, independent of whether the caller ever sets `Server.CompactEvery`;
  0 or less means the default of 500, matching `provider/client`'s own
  compaction default. `MemoryPersistence` deliberately does **not** implement
  `PersistenceAdapterContext`: an in-memory append has nothing to abort, and
  implementing it anyway newly satisfies that interface, switching the
  server's persistence worker onto its cancellable-ctx path — where the
  coalescing-disabled path's final shutdown drain reuses a ctx a separate
  goroutine cancels concurrently, discarding a still-queued committed write
  with only a log line. Measured: 51-151 of 200 concurrent writes dropped
  across trials when this was tried during development, attributable to this
  method. (The separate, pre-existing gap in the coalescing-disabled shutdown
  drain — it drains its queue once and exits, regardless of adapter — also
  drops writes under this same repro shape. It was filed as #229 and is fixed
  in this same release, below; it is not what this method's removal fixes.)

### Fixed

- **`provider/websocket`: `MemoryPersistence.StoreUpdate` re-merged the whole
  document on every write.** Each call ran
  `crdt.MergeUpdatesV1(existing, update)` against the room's full accumulated
  state, so one incremental write cost O(document) and a session of N writes
  cost O(document²) overall — exactly the shape `PersistenceAdapter`'s own doc
  warns adapters against. `MemoryPersistence` now delegates to
  `persistence.MemoryPersistence` + `persistence.LegacyAdapter`
  (`KeepVersions = 1`): each write **appends** the update (O(update)), and the
  room folds its own backlog into one blob every `CompactEvery` writes, so the
  O(document) cost is paid once per `CompactEvery` writes rather than on every
  one. Measured per-write cost, old merge-on-write vs. new
  append-then-compact: ~9.6× faster at 100 updates already in the room
  (13,975ns → 1,457ns), ~77.7× at 1,000 (132,871ns → 1,710ns), ~360× at 10,000
  (1,676,329ns → 4,653ns). Read literally, #186's acceptance criterion ("flush
  cost no longer grows with doc size") is **not fully met**: the growth
  constant is divided by `CompactEvery` (500 by default), not eliminated —
  per-write cost is still `append + O(document)/CompactEvery`, so it keeps
  growing with document size, just far more slowly. Flat, constant-time
  writes are not achievable for this storage model, since `LoadDoc` must
  still return the room as one V1 blob. The trade this makes explicit:
  `LoadDoc` is no longer O(1) — it now folds whatever records the room still
  holds (bounded by `CompactEvery`) and persists that fold, so subsequent
  loads are cheap again (#186).
- **`provider/websocket`: transactions committed during `Shutdown` were
  silently dropped by the persistence worker.** The worker's shutdown exit
  drained `r.persistCh` **once** and returned, but its producer —
  `doc.OnUpdate` — watched only the room-teardown signal, never
  `shutdownCh`. `Shutdown` closes `shutdownCh` as its first act and the peer
  connections much later, so peer read loops kept committing for the whole
  close-and-join window; everything they committed after that one-shot sweep
  landed in the 256-slot buffer with no reader and was lost without even a
  log line — while the package documented the opposite guarantee. Affected
  the **default** configuration and every adapter. Same class as the
  relay-side #202. The worker now publishes its retirement (a new
  `room.persistRetire` latch) **before** its final drain, which gives the
  producer two airtight cases and no third one: a send that completed while
  the latch was open is necessarily seen by the final drain, and otherwise
  the committing goroutine performs the write itself. The escape hatch that
  used to drop the update now has a durable destination. `Shutdown` then joins
  those committer-performed writes — bounded by the caller's ctx, placed after
  the persistence join and before the relay wind-down so #202's ordering is
  untouched — because otherwise the usual `srv.Shutdown(ctx)`-then-exit shape
  would kill the process mid-write, narrowing the loss window rather than
  closing it. The worker's exit triggers are unchanged, so this cannot
  introduce the opposite failure — a shutdown that hangs waiting for a producer
  that never appears. **The guarantee is exactly: given that you stopped
  accepting new connections first, then — provided `Shutdown` returns
  `nil` — for every room that was present and had finished loading when
  `Shutdown` began, any commit whose `Transact` returned before `Shutdown`
  returned has been handed to the adapter: the write attempt completed and
  was not abandoned mid-flight.** Whether the adapter *accepted* that write
  is a separate question this does not answer, and every qualifier here is
  real. `Shutdown` snapshots the room set once and skips rooms still
  mid-load, and `ServeHTTP` has no shutdown gate, so a connection accepted
  during `Shutdown` can create or finish loading a room after that snapshot
  — one `Shutdown` never waits on (pre-existing; called out here because the
  sentence would otherwise read as promising against it). A commit that
  *begins* after `Shutdown` observes its last in-flight write is not covered
  and cannot be — peer read loops and `*crdt.Doc` holders are producers the
  server has no way to join. Every wait inside `Shutdown` is bounded by the
  caller's `ctx`, not by the work actually finishing, so a non-nil return
  (e.g. `context.DeadlineExceeded`) means even the weaker "handed to the
  adapter" claim does not hold — a final flush or a stranded write may still
  have been in flight when the deadline hit. And even on a `nil` return, an
  adapter error or a recovered panic while storing a commit is logged, not
  propagated through `Shutdown` — so a `nil` return tells you the write
  attempt completed without being abandoned, never that the adapter accepted
  it; a caller who needs that stronger property has to get it from the
  adapter itself. Three consequences worth knowing rather than
  discovering: a straggler write is synchronous for its committer and delays
  that update's relay fan-out (the persistence observer is registered before
  the relay ones); a caller that retains a `*crdt.Doc` past teardown now keeps
  writing for a room the server considers gone, where those commits were
  previously dropped silently; and both widen the window in which `Compact`
  can overlap a `StoreUpdate` for the same room NAME, which
  `CompactableAdapter`'s godoc now scopes explicitly (#229).
- **`provider/websocket`: context-aware adapters lost the shutdown tail on
  the coalescing-disabled path.** That path handed the worker's
  **cancellable** ctx — the one a sibling goroutine cancels on `shutdownCh` —
  to its final drain, so any `PersistenceAdapterContext` implementation
  (including `persistence/sqlite` via `NewLegacyAdapterContext`) returned
  `ctx.Err()` and the write was discarded; measured at 51-151 of 200
  concurrent writes dropped per trial. Both paths' final flushes now use
  `context.Background()`, and a store aborted by cancellation is **retained**
  and re-stored on the exit path rather than dropped — the same
  retain-and-re-flush rule the coalescing path already applied to an
  unflushed batch. Cancellation still aborts a write already in flight when
  shutdown begins; it just no longer decides which committed transactions
  count. Note the trade: because the final flush and the retained re-stores
  run under `context.Background()`, an adapter that blocks indefinitely now
  wedges that room's worker at exit, so `Shutdown` can return
  `context.DeadlineExceeded` where it previously returned `nil` by discarding
  the data. A second, unrelated cause of the same error: `Shutdown`'s wait
  covers every committing goroutine, so a sustained writer on a retained
  `*crdt.Doc` can hold it above zero until the deadline expires with no wedged
  adapter anywhere (#229).
- **`provider/client`: three follow-ups from the #165 review rounds
  (#228).** `Client.Close`, called a second time, always returned `nil`
  regardless of what the owned store's `Close` actually returned on the
  first call — `closeErr` was a variable local to `Close`, re-declared fresh
  (and never touched, since `closeOnce.Do` is a no-op on a repeat call) on
  every call after the first. It is now cached on the `Client` and returned
  consistently by every call. `Client.maybeCompact` could lose a concurrent
  `storeWrites` increment: it read the counter via `Load()` and then reset
  it unconditionally via `Store(0)`, discarding any `Add(1)` that landed in
  between (from a concurrent local edit's `onDocUpdate`, incrementing from
  either the caller's own goroutine or the loop goroutine). It now consumes
  exactly its threshold via `Add(-threshold)`, which cannot lose a
  concurrent increment either side of it — impact was compaction cadence
  drift, never lost data. And `Close`'s teardown closed the WebSocket
  connection without ever sending a close frame, so the server logged an
  abnormal closure (1006) for every ordinary, on-purpose disconnect; it now
  sends `WriteControl(CloseMessage, CloseNormalClosure)` before
  `conn.Close()`, mirroring every other control frame this package already
  sends.

### Documentation

- **`docs/ARCHITECTURE.md`: package dependency graph redrawn.** It listed
  only `provider/{websocket,http}` and omitted five packages shipped between
  v1.19 and v1.48 — `persistence/`, `cluster/`, `mobile/`,
  `provider/webhook`, and `provider/client`. Every arrow in the new graph was
  verified against real imports with `go list` across 14 packages, including
  the non-obvious one: `awareness/` does **not** import `crdt/`.
- **`docs/ARCHITECTURE.md`: the "Garbage collection" section documented an
  API that does not exist.** It told readers to write `doc.GC = true` /
  `doc.GC = false`; `Doc` has no exported `GC` field, and the flag is set at
  construction with `crdt.New(crdt.WithGC(false))`. The section also
  described only the automatic per-transaction pass, omitting two behaviours
  shipped since: automatic collection is **suspended while any `UndoManager`
  is registered** (undo re-inserts a copy of the deleted content, so that
  content must still be present), and `crdt.RunGC` performs tombstone
  reclamation (#166) — replacing deleted content with `ContentDeleted`
  tombstones and then merging adjacent tombstones from the same client into
  single nodes. Its destructive effect on `RestoreDocument` is now stated.
- **`docs/ARCHITECTURE.md`: "Compatibility testing" described only the
  fixture layer.** The randomised layer under `testutil/fuzz/` was missing
  entirely, including `TestFuzzConvergenceMoves` — the oracle that caught the
  `YArray.Move` divergence fixed in v1.40.0. All four oracles are now listed
  with what each one proves, which need node, and how to reproduce a failing
  seed.
- **`mobile`: the package doc understated the bound surface.** It named only
  `*Doc` and `*Awareness` as bound pointers, omitting `*SyncClient` and
  `*Subscription`, and claimed the package never exposes callbacks — it
  exposes three observer *interfaces* (`DocObserver`, `AwarenessObserver`,
  `SyncStatusObserver`), which is the only callback form `gomobile bind`
  supports in that direction. The claim is now precise (no Go **func
  values**), and `docs/ARCHITECTURE.md`'s `mobile/` section says the same.

## [1.48.0] — 2026-08-10

### Added

- **`provider/client`: an embeddable offline-first sync client (#165).** A
  `*crdt.Doc` that is immediately readable and editable — connected,
  disconnected, or never-yet-connected — hydrated from a local store before
  any dial (`client.New`/`client.Options.StorePath`, a CGo-free SQLite store
  by default), and kept in sync with any `provider/websocket`-compatible
  server via the same wire protocol (`client.Connect`). There is
  deliberately **no separate offline-op queue**: the y-protocol sync
  handshake (SyncStep1/SyncStep2) already declares what each side has and
  sends what the other is missing, so an edit made while disconnected is
  simply carried by the next successful handshake — the local store exists
  only for the gap the handshake cannot cover, the process itself going
  away while still offline. Reconnect uses jittered exponential backoff
  (`Options.MaxBackoff`, default 30s) reset only on a **completed
  handshake**, not merely a successful dial, plus WebSocket ping/pong
  keepalive (`Options.PingInterval`, default 30s) so a half-open connection
  converts to an ordinary retryable error instead of hanging forever.
  Awareness re-broadcasts on every reconnect and heartbeat so a quiet
  client is not reaped by a server's `AwarenessExpiry`. Optional in-band
  Hocuspocus token auth (`Options.Token`) mirrors `provider/websocket`'s
  `OnTokenAuth`; a rejected token is terminal (`ErrAuthRejected`), not
  retried — see its doc for why this is **not** a confidentiality gate (the
  server serves a room's full content before it has read the token).
  `Client.Stats().Dropped` follows a durability-based rule, not a
  connection-based one: a document update backed by a local `Store` is
  never counted (the store, and the next hydrate+handshake, still deliver
  it), a storeless one is, and awareness updates always are, since presence
  is not document state and the handshake never carries it. The outbound
  path reuses `internal/relaylane` — the same bounded, coalescing lane
  `provider/websocket` uses server-side — so an application's `Transact`
  never blocks on the network. `Client.Close` follows the same
  durability-first, bounded-drain, then-teardown discipline `Server.Shutdown`
  established for #202: store writes are already durable by the time Close
  starts (they happen synchronously on the caller's own goroutine), the
  sync loop is joined, observers are unsubscribed, and whatever is still
  queued on the outbound lane is drained and counted into `Stats().Dropped`
  rather than silently discarded. See [docs/CLIENT.md](docs/CLIENT.md).

- **`mobile.SyncClient`: the `gomobile` binding for `provider/client` (#165).**
  Makes the existing on-device editor (`mobile/`, v1.34.0) self-syncing:
  `NewSyncClient(url, dbPath, token)` returns a client whose `Doc()` is
  usable immediately and which dials, persists, and reconnects on its own,
  off the platform UI thread. `SetOnStatus`/`SyncStatusObserver` mirrors
  `client.Client.OnStatus` across the gomobile boundary with a pinned
  `SyncState*` int64 mapping (independent of `provider/client.State`'s own
  enum order, so it can never silently renumber); `SyncedOnce()` is the
  poll-friendly mirror of `Synced()` for platform code that cannot receive
  on a Go channel. See [mobile/README.md](mobile/README.md#self-syncing-syncclient).

### Fixed

- **`provider/websocket`: a disconnect-synthesised awareness removal could
  tie with, and suppress, that same client's rejoin (#226).**
  `encodeAwarenessRemoval` used to encode a disconnecting client's removal
  at that client's current clock **plus one**. `Awareness.Heartbeat`, which
  a rejoining client calls to re-announce itself, also bumps by exactly one
  from that same base clock — so a prompt reconnect landed on the identical
  clock as the server's removal. At an equal clock,
  `Awareness.ApplyUpdate`'s tie-break always favors the null (removal) side
  over an active one, regardless of which a given peer received first, so
  every other peer in the room could end up believing the rejoining client
  had left, even though it was back and announcing itself correctly.
  `encodeAwarenessRemoval` now encodes the removal at the client's current
  clock **unbumped**, matching y-protocols' `removeAwarenessStates` (which
  bumps only for the awareness instance's own local client, never when
  synthesising a removal on another client's behalf). This makes any
  subsequent genuine heartbeat from the rejoining client strictly newer
  than the removal, so the tie no longer arises.

## [1.47.1] — 2026-08-09

### Fixed

- **Staging one detached shared type onto two containers now fails at the
  second call, not at attach.** `PushType`/`InsertType`/`YMap.Set` accepted a
  handle that was already staged on a *different* detached container (or, for
  a map, under another key of the same map); both stagings succeeded and the
  losing container's attach later panicked inside `flushPrelim` with a message
  naming `PushType` — a function the caller may never have used. Each staging
  entry point now tracks the container a detached handle is staged on and
  rejects a spoken-for handle at the call site, naming the entry point
  actually invoked. Removing a staged handle (map overwrite, `YMap.Delete`,
  staged `YArray.Delete`) releases it for restaging — moving a staged type by
  deleting it first remains legal, and same-key overwrite with the same
  handle stays a no-op. Pre-existing since the prelim constructors (v1.43.0),
  narrowed but not closed by v1.46.0's same-array guard (#222).

## [1.47.0] — 2026-08-09

### Added

- **`cmd/ygo-server` can capture versions on a timer.** Two flags wire the
  binary to the auto-versioning the library has supported since v1.41.0:
  `-version-interval` sets how often each **changed** room is captured (a quiet
  room is never re-versioned), and `-keep-snapshots` bounds how many
  auto-captured versions each room retains. Both default to off, so a default
  run is unchanged. Retention is per label, so `-keep-snapshots` only ever trims
  the server's own `auto` versions and cannot evict a snapshot an application
  named deliberately. Setting `-keep-snapshots` without `-version-interval` now
  warns at startup, because retention is applied at capture time and would
  otherwise be silently inert (#167).

### Fixed

- **`ygo-server`'s documented flag list was missing two flags.**
  `-awareness-expiry` and `-max-awareness-clients` had shipped without being
  added to the package doc's `Usage` block. Both are documented now, and a test
  asserts every declared flag appears there so the list cannot drift again
  (#167).

- **`WithTrackedOrigins` refuses origin tokens that cannot be told apart.**
  Tracked-origin matching is Go interface equality, and pointers to zero-size
  types break the "fresh pointer = unique token" idiom: every zero-size
  allocation may share one address (`runtime.zerobase`), so two
  `new(struct{})` tokens compare equal and tracking one silently captured the
  other's transactions — the same aliasing that once disabled relay publishing
  inside `provider/websocket` for six releases. The library cannot make
  caller-supplied values distinct after the fact, so `WithTrackedOrigins` now
  panics on a pointer-to-zero-size origin with guidance to use a non-zero-size
  token type (e.g. `type token struct{ _ byte }`). Distinct named zero-size
  VALUE types (`originA{}` vs `originB{}`) remain legal — interface equality
  compares the dynamic type first, so they never alias each other. The origin
  identity semantics are now documented on `WithTrackedOrigins`, `Transact`,
  and `OnUpdate` (#203).

## [1.46.0] — 2026-08-09

### Added

- **`YArray.InsertType` places a detached shared type at an index**, as its own
  nested item. It is to `Insert` what `PushType` is to `Push`: `Insert` batches
  plain values into a single `ContentAny` item, which a nested type cannot
  share, so before this the only way to place a nested type anywhere but the
  end was `PushType` followed by `Move` — and `Move` emits `ContentMove`, a ygo
  extension other implementations mis-parse, usually silently
  ([#207](https://github.com/reearth/ygo/issues/207)). Attached placement
  mirrors `Insert` (live-index semantics, splitting a plain-value run when the
  index falls inside it, unresolvable indices anchoring at the tail); on a
  detached array the type splices into the staged content and plain-value runs
  split around it at attach. Conformance fixtures pin both shapes byte-identical
  to `yjs@13.6.30`, and the plain-value rejection now names `InsertType` first.

### Fixed

- **`Server.Shutdown` no longer silently discards queued outbound relay
  updates.** Shutdown used to cancel the relay context as its second act —
  before closing peer connections and before the persistence drain — while
  each lane worker's cancellation path returned without draining and nothing
  joined the workers. Everything peers committed during that window vanished
  with `RelayStats().Dropped` and `HardDrops` both reading zero, and a
  `relay.Publish` call could still be in flight after `Shutdown` returned,
  making the documented "caller `Close()`s the relay last" ownership rule
  unsafe. `Shutdown` now retires every outbound lane after the persistence
  drain, drains them under the still-live relay context (so the final tail is
  actually published), joins the lane workers bounded by `Shutdown`'s ctx,
  and only then cancels the relay context — which also stops inbound
  delivery, safely deferred because `Inject`/`Apply`/`BroadcastUpdate` have
  refused with `ErrServerShutdown` since `shutdownCh` closed at the top of
  `Shutdown`. A backlog that cannot be delivered before the caller's ctx
  expires is counted in `Dropped` instead of vanishing: there is no longer
  any path where updates are lost while both counters read zero (#202).

### Changed

- **`RelayStats.Dropped` now counts every lost outbound payload, not only
  pre-lane discards.** Previously it only counted payloads that never reached
  a lane; a payload taken from a lane and then lost — `relay.Publish`
  returning an error (no retry path exists), or a backlog discarded because
  shutdown could not deliver it — was logged but uncounted. All three paths
  now increment `Dropped`, and the documented shutdown exception ("`Dropped`
  reading zero after a `Shutdown` does not mean nothing was lost") is gone:
  zero now means zero (#202).

- **Contract amendment for `cluster.Relay` implementers:** `Publish` must
  return promptly once its ctx is cancelled. `Server.Shutdown` relies on this
  to unwedge a blocked `Publish` after the caller's deadline; an
  implementation that ignores cancellation stalls the shutdown join and
  leaves its worker goroutine running past `Shutdown`. Both shipped relays
  (`cluster.MemRelay`, `cluster/redis`) already conform (#202).

## [1.45.0] — 2026-08-05

### Fixed

- **Auto-captured versions no longer evict deliberately-named snapshots.**
  `LegacyAdapter`'s snapshot retention kept the newest `KeepSnapshots` for a room
  with no regard for how each was created, so with `Server.AutoVersionEvery`
  enabled a snapshot named `"before-migration"` was silently deleted once
  `KeepSnapshots` newer auto versions existed — at a 15-minute interval with
  keep-50, roughly half a day of continuous editing. The two classes have
  opposite retention needs: auto versions are numerous and individually
  disposable, which is the point of bounding them, while a named snapshot is an
  explicit user act. Retention is now scoped to the label class, so an auto save
  only trims auto versions and a named save only trims that same name (#212).

### Added

- **`LegacyAdapter.TrimSnapshots(ctx, room, label) (int, error)`** applies the
  same label-scoped retention on demand, for callers that write snapshots
  through `SnapshotStore.SaveSnapshot` directly rather than via `SaveVersion`.
  That path was never trimmed at all — retention only ever ran from
  `SaveVersion`, so with auto-versioning off `KeepSnapshots` had no effect — and
  it still is not trimmed unless this is called. It reports how many snapshots
  it deleted, attempts every surplus snapshot even when one delete fails, and
  joins the failures rather than stopping at the first (#212).

### Changed

- **`KeepSnapshots` is now a per-label bound rather than a per-room one**, so a
  deployment using varied labels retains more snapshots after upgrading than
  before. There is deliberately no per-room total cap: capping the total is what
  evicts named snapshots in the first place. The doc comment now states the full
  scope, including that direct `SnapshotStore` writes are never trimmed and that
  an application letting end users name snapshots has user-driven growth (#212).
- **The `SnapshotStore` conformance suite now exercises room names that need
  encoding.** It previously used the literal `"room"` for every call site, so no
  implementation was ever checked against a name needing escaping on the
  snapshot path — where the per-room counter object embeds the room name and IDs
  are often recovered by parsing them back out of an object name, so a collision
  silently maps one room's IDs onto another's instead of failing, and a wrong ID
  decides which state a user restores. The core round-trip now runs under a name
  set shared with the room-lister suite (which gains `"../escape"` and a
  decomposed counterpart to the existing precomposed Unicode name), and the
  cross-room isolation case runs over name pairs that collide under naive
  encoding. Verified against a deliberately-colliding store: the previous suite
  passed it, the current one fails it. **Third-party `SnapshotStore`
  implementations may newly fail conformance; that is the intent.** The in-tree
  memory, file, and sqlite backends pass unchanged (#211).

## [1.44.0] — 2026-08-04

### Changed

- **Invalid UTF-8 is now rejected where it enters the document.** Go strings are
  arbitrary byte sequences, but the wire format is UTF-8 and the decoder rejects
  anything else, so a string containing invalid UTF-8 previously encoded without
  complaint into an update that neither ygo nor Yjs could decode — a room that
  silently stopped converging, and a stored update that could never be reloaded.
  `YMap.Set`, `YArray.Insert`/`Push`, `YText.Insert`/`ApplyDelta`/`InsertEmbed`/
  `Format`, the root-type accessors, the XML node-name and attribute setters,
  `EncodeRelativePosition` and `WithGUID` now panic on invalid UTF-8, naming
  the offending input. Values are walked recursively, because V2 writes
  attribute and embed values through `WriteAny` unsanitised where V1 routes
  them through `json.Marshal`. `Encoder.WriteVarString` panics as a backstop
  for the paths with no such targeted check — `YXmlElement.NodeName` and
  `ContentAttribute.Name` are exported fields a caller can assign directly,
  bypassing `NewYXmlElement`/`NewContentAttribute`. Valid UTF-8 — including
  emoji, combining marks and non-Latin scripts — encodes byte-identically to
  before (#209).
- **Room names must be valid UTF-8.** `internal/roomname.Valid` previously
  accepted them, because ranging over a string yields `RuneError` for invalid
  bytes. Affects the HTTP and WebSocket providers alike (#209).
- **A client whose awareness state can't be encoded as valid UTF-8 now
  broadcasts as `null` for that client, instead of panicking the broadcast.**
  `Awareness.EncodeUpdate` marshals state through `json.Marshal`, which
  normally coerces invalid UTF-8 to U+FFFD — except for a `json.RawMessage`
  value, which passes its bytes through once they pass JSON syntax
  validation, so invalid UTF-8 inside one could still reach
  `WriteVarString` and panic. Awareness state is ephemeral presence data,
  not CRDT document content, so this path degrades rather than panics: one
  peer's cursor drops instead of crashing every peer's broadcast (#209).

### Added

- `Encoder.WriteVarStringE` returns `ErrInvalidUTF8` instead of panicking, for
  callers encoding untrusted input (#209).

## [1.43.0] — 2026-08-02

### Added

- **Public prelim constructors for `Y.Map`, `Y.Text` and `Y.Array`**: `NewMapPrelim`,
  `NewTextPrelim`, `NewArrayPrelim` and `YArray.PushType` let code outside the
  package construct a detached nested type and attach it to a document. This
  generalises to the core types what [#147](https://github.com/reearth/ygo/pull/147)
  and [#170](https://github.com/reearth/ygo/pull/170) established for `YXml`, and
  closes the API asymmetry recorded in `crdt/nested_map_yjs_interop_test.go`.
- **`YMap` and `YArray` stage their content while detached**, mirroring Yjs's
  `_prelimContent`: mutations (`Set`, `Delete`, `Insert`, `Push`, `PushType`,
  `Move`) edit the staged content directly and the net result materialises once,
  when the container item integrates. Nested children therefore materialise
  top-down with parent-first clocks — the ordering genuine Yjs produces and can
  decode — and a multi-call build emits the same structs Yjs emits rather than
  one per call. `YText` is unchanged: Yjs stages `Y.Text` as deferred operations
  (`_pending`), which the existing model already matches.
- **Detached reads answer from the staged content.** `Len`, `Get`, `Keys`,
  `Has`, `ToSlice`, `Entries`, `ForEach` and `ToJSON` report what a detached
  `YMap` or `YArray` holds, recursively unwrapping staged nested types. This is
  for the core types what [#170](https://github.com/reearth/ygo/pull/170) did
  for detached XML nodes, rather than reversing that convention in a sibling
  API.
- **Cross-language conformance fixtures for prelim construction**
  (`testutil/gen_fixtures_prelim.js`, `crdt/prelim_yjs_conformance_test.go`):
  authored-sequence fixtures with a pinned clientID, in the same shape
  `gen_fixtures_yxml.js` uses. Go replays each build and must produce
  byte-identical V1 bytes to `yjs@13.6.30`, and must decode Yjs's own output to
  the same canonical JSON. Plus a fuzz target over nested prelim shapes.

### Changed

- **Shared types are rejected as plain values**: `YMap.Set` panics on an
  attached shared type, and `YArray.Insert`/`Push` panic on a shared type
  among `vals` (use `PushType`). Previously these stored the type inside a
  `ContentAny`, which read back as an empty blob and panicked the encoder at
  commit time — inside `Doc.Transact` when an `OnUpdate` hook is registered, so
  the failure moves from a process-killing panic in the transaction machinery to
  a rejection at the call site.

### Fixed

- **`YMap.Get` returns nested types**: a key holding a `Y.Text`, `Y.Map` or
  `Y.Array` previously read back as `(nil, false)` despite being fully
  materialised and visible through `ToJSON`, because `Get` handled only
  `ContentDoc` and `ContentAny`. It now mirrors `YArray.Get`.
- **`YArray.Move` on a detached array no longer emits `ContentMove`.** It now
  reorders the staged content, so the attached result carries ordinary content
  that other implementations decode. Emitting the wire extension here was
  reachable through the prelim API and diverged silently: verified against
  pycrdt 0.13.1, the peer accepted the update without error and read the
  pre-move order while ygo read the moved one
  ([#207](https://github.com/reearth/ygo/issues/207)).

## [1.42.0] — 2026-08-01

### Fixed

- **cluster: `Server.Apply` writes were silently never relayed to other nodes, since v1.20.0.**
  `Server.Apply` and `AttachRelay` each minted their origin sentinel with
  `new(struct{})`. Go's zero-size-allocation guarantee lets the runtime
  satisfy every such allocation from the same `runtime.zerobase` address, so
  the two "distinct" sentinel pointers compared equal. Two silent
  consequences: the relay's echo guard misidentified every `Apply`-driven
  commit as its own echo and dropped it before publish — permanent, silent
  cross-node divergence for any deployment combining `Server.Apply` with a
  relay, present since the cluster relay's introduction and not caused by
  this release; and separately, a concurrent relay-injected update could
  bleed into the delta `Apply` returns to its own caller, since the aliased
  sentinel also broke `Apply`'s own origin check. Fixed by giving each
  sentinel its own named, non-zero-size, unexported type
  (`relayOriginSentinel`, `applyOriginSentinel`).
- **cluster: head-of-line blocking in relay delivery, both directions (#187).**
  `cluster/redis`'s subscriber called `Sink.Inject` synchronously in its receive
  loop, so one slow room's `Inject` call stalled inbound delivery for every
  room on the node. `provider/websocket` had the mirror-image defect outbound:
  one shared queue and one worker for all rooms, so one slow `Publish` call
  stalled outbound delivery for every room. Each room now has its own bounded
  lane and worker in both directions, identity-guarded across room
  eviction/reload, so a slow `Inject`/`Publish` call for one room no longer
  blocks any other room's delivery. This isolates the delivery work itself;
  see the coalescing entry below for the narrower, still-shared cost that
  remains at enqueue time. `MemRelay`, the in-process reference relay, is
  unaffected by this — it still delivers every room from one goroutine per
  node (`cluster.Sink.Inject`'s contract permits, but does not require, the
  per-room isolation `cluster/redis` now provides).
- **cluster: relay updates are coalesced instead of dropped under saturation.**
  A full lane merges its queued `KindSync` backlog via `crdt.MergeUpdatesV1`
  rather than dropping it (a full `KindAwareness` slot instead replaces the
  queued blob with the newest one — counted as `AwarenessSuperseded`, not a
  drop; awareness is idempotent heartbeat state, so this was already fine).
  The previous outbound drop was justified in-comment by "peers reconcile via
  sync step 1/2", which does not hold for a hot room — reconciliation
  requires a room reload, and a room with a connected client never reloads.
  This does not make either direction merge-free. Outbound: once a room's
  queued backlog exceeds its cap, `Lane.Push` collapses it synchronously on
  the Transact commit-path goroutine before returning — the guarantee is that
  the commit path never *blocks*, not that it never merges (the merge cost
  itself is tracked separately as #184). Inbound: that same `Lane.Push` runs
  on `cluster/redis`'s single subscriber goroutine, which is shared across
  every room on the node, so a wedged room's merge attempt can still delay
  reading (and therefore delivering) other rooms' messages for as long as the
  merge takes — bounded and amortized while merges keep succeeding, unbounded
  (one attempt per message) while they keep failing, mirroring the outbound
  degenerate case. A hard drop remains possible on either side, but only when
  the merge keeps failing — a saturated lane can no longer drop from volume
  alone, so `HardDrops` now signals merge failure specifically, not exhausted
  capacity.

### Added

- `cluster/redis.Config.RoomQueueSize`, `cluster/redis.Relay.Stats()` (with
  `Coalesced`/`AwarenessSuperseded`/`HardDrops`/`RouterDrops`), and
  `websocket.Server.RelayStats()` (with `Coalesced`/`AwarenessSuperseded`/
  `HardDrops`/`Dropped`). `relayDropped` (now `RelayStats.Dropped`) was
  previously incremented and read nowhere, making outbound relay loss
  invisible; `RouterDrops` (a message for a room this node no longer hosts, or
  one whose `Kind` this node does not recognise, discarded by the inbound
  router) is new instrumentation with no prior equivalent. Alerting posture:
  `Coalesced`/`AwarenessSuperseded` are routine on a busy room — alert on
  their rate trending up, not their mere presence;
  `RouterDrops` is likewise routine under ordinary room churn — alert on
  rate; `HardDrops`/`Dropped` should always be zero — alert on presence, they
  mean data was lost and nodes may be diverged. Both `Stats()` methods are
  guaranteed monotonic across the life of the relay/server but not guaranteed
  exact: a small number of documented, benign race windows can undercount
  (never overcount, never decrease) — see their doc comments.

### Changed

- **`cluster.Sink.Inject` may now be called concurrently for distinct rooms.**
  Calls for the same room remain serialised and in publish order.
  `*websocket.Server` is already safe (it is the same path concurrent
  connections already take); third-party `Sink` implementations must confirm
  they are. This is a permission the interface now grants, not a guarantee
  every relay exercises — `cluster/redis` delivers rooms concurrently,
  `MemRelay` currently does not.
- **`cluster.Relay.Publish` may now be called concurrently for distinct
  rooms, and two concurrent calls for the SAME room are possible.**
  `provider/websocket` now drives `Publish` from one worker goroutine per
  room (see the head-of-line fix above), not one per server, so distinct
  rooms are expected to overlap; additionally, across a room's
  eviction/reload handoff a predecessor lane's final drain can briefly
  overlap with the successor lane's worker publishing for the same room
  name. This was reviewed and accepted as benign — the `Relay` contract
  imposes no per-room ordering, `KindSync` blobs are commutative and
  idempotent, and stale awareness is dropped by the awareness clock gate —
  but it means a third-party `Relay` written against the old implicit
  single-caller assumption (e.g. an unlocked per-room sequence counter, or
  appending to an unsynchronised buffer) must confirm it is safe for
  concurrent use before upgrading, exactly as a custom `Sink` must. Both
  shipped relays already are: `MemRelay.Publish` snapshots its node list
  under its own mutex before sending; `cluster/redis`'s `Publish`
  deliberately takes no lock and uses atomics plus channels.
- `cluster/redis`'s package documentation now states the at-most-once delivery
  reality explicitly: a dropped update parks every later edit from that client
  on the receiving node, persistence heals that only on room reload, and idle
  residency (#183) lengthens that window rather than shortening it. It also
  corrects two overclaims: `Coalesced` non-zero was described as meaning "a
  room fell behind" (it's routine on any busy room, alert on rate, not
  presence — this now matches `Stats`' own doc), and "one slow room never
  stalls delivery for another" is now scoped to the delivery work itself, not
  the shared enqueue-time merge cost described above.
- `cluster.Relay`'s `RoomActivated`/`RoomDeactivated` contract now documents a
  pre-existing implementer requirement: during a room's eviction/reload window
  a successor room instance can activate the same name before the
  predecessor's deactivate call for that name has landed. A `Relay` must
  reference-count activations per name (or otherwise tolerate the overlap)
  rather than treat `RoomDeactivated` as an unconditional unsubscribe. Both
  shipped relays (`cluster/redis`, `MemRelay`) already do; this was previously
  undocumented on the interface. `RoomDeactivated` also now documents the
  companion case on the *publish* side: a trailing `Publish` for that room can
  still arrive after `RoomDeactivated` returns, since teardown stops the
  room's outbound lane asynchronously and its final drain runs on the lane
  worker's own goroutine; a `Relay` that releases per-room publish-side state
  from `RoomDeactivated` would drop that update. Both shipped relays are
  unaffected (`cluster/redis`'s `RoomDeactivated` is inbound-only; `MemRelay`
  no-ops both calls).

## [1.41.0] — 2026-07-30

### Added

- **`SnapshotStore`: enumerable, individually-deletable labelled snapshots**
  (`persistence/snapshots.go`): a new optional extension interface with
  `SaveSnapshot`/`ListSnapshots`/`GetSnapshotState`/`DeleteSnapshot`, plus
  `SnapshotInfo{ID, Label, CreatedAt, Size}` and
  `SnapshotVersionedPersistence`. Implemented by the memory, file, and sqlite
  backends and covered by a new shared conformance suite
  (`RunSnapshotStoreConformance`).

  This closes a lifecycle gap in the existing name-keyed
  `CaptureSnapshot`/`RestoreSnapshot` pair, which could be written and read by
  exact name but **not enumerated, not individually deleted, and carried no
  metadata** — making labelled snapshots an unbounded, unreclaimable resource
  that only `Delete(room)` could clear. Applications building a user-facing
  version history needed all four operations, and previously had to maintain
  their own parallel index with no way to reconcile it against storage.

  Snapshots are ID-keyed with **non-unique** labels, so repeated saves under the
  same label create distinct snapshots instead of overwriting. IDs are unique
  and monotonic *within a room* and are never reused there, but are not
  guaranteed globally unique — always carry the room alongside the ID.
  `ListSnapshots` returns newest-first, matching `ListVersions`, and does not
  read state blobs so listing stays cheap. The older name-keyed pair is
  unchanged and still supported, but is superseded for new code.

- **`RoomLister`: store-wide room enumeration** (`persistence/rooms.go`): a new
  optional `ListRooms` extension implemented by the memory, file and sqlite
  backends, with its own conformance suite. `VersionedPersistence` could only be
  addressed one room at a time, so store-wide retention, cleanup, migration and
  reconciliation all required an external index of room names with no way to
  detect drift against what was actually persisted. It reports every room holding
  at least one update or snapshot, so a snapshot-only room stays reclaimable, and
  returns the original room name rather than a backend's on-disk encoding.

- **Auto-versioning: `VersionableAdapter` + `Server.AutoVersionEvery`**
  (`provider/websocket`): the server can now drive a user-facing version history
  itself instead of leaving every application to build one. When the persistence
  adapter implements `VersionableAdapter` and `AutoVersionEvery > 0`, the server
  asks it to capture a labelled version (`AutoVersionLabel`, `"auto"`) at most
  once per interval per room, **and only when the room actually changed**, plus
  once on room unload if it changed after the last version. A quiet room is never
  versioned. That pairing is the point: versioning per update is what makes a
  history panel unusable.

  `persistence.LegacyAdapter` implements it over `SnapshotStore`, with a new
  `KeepSnapshots` field bounding retained versions (0 = keep all, matching
  `KeepVersions`, which is the separate update-log axis). A store without
  `SnapshotStore` support returns the new `ErrSnapshotsUnsupported` rather than
  silently discarding versions.

  The hook lives in the persistence worker's `store()` helper, so both the
  coalescing and the strict per-update paths are covered without touching either
  select loop, and all of its state is owned by that one goroutine.

### Performance

- **`FilePersistence.ListSnapshots` no longer reads snapshot state blobs**: it
  read each record in full via `os.ReadFile` just to report metadata, making
  listing O(total snapshot bytes) and contradicting the `SnapshotStore` contract's
  promise that listing stays cheap. It now reads only the 12-byte header plus the
  label and derives `Size` from the directory entry, so listing is O(records).

### Fixed

- **sqlite `Delete(room)` now also removes labelled snapshots**: the
  `snapshot_versions` rows for a room survived a room delete, contrary to the
  documented "removes all data for room" contract. The memory and file backends
  were already correct. Caught by the new conformance suite.

### Testing

- **Honest performance and scalability benchmark suite**
  ([#180](https://github.com/reearth/ygo/issues/180)): the full
  `dmonad/crdt-benchmarks` B1-B4 set plus cluster-relay, persistence and
  websocket scale benchmarks, a `benchmark` CI workflow, and `BENCHMARKS.md`
  publishing the results with their caveats rather than only the flattering
  numbers.

- Two new shared conformance suites, `RunSnapshotStoreConformance` and
  `RunRoomListerConformance`, run against all three backends so a third-party
  backend can self-verify the new contracts.

## [1.40.0] — 2026-07-28

### Fixed

- **`YArray.Move` could diverge across peers depending on merge order**
  ([#191](https://github.com/reearth/ygo/issues/191)): when a move integrated
  before its target item (ascending-ClientID integration order), it silently
  dropped its target claim. Moves now defer target arbitration until the
  target integrates, so all peers converge on the same result regardless of
  merge order.
- **Orphaned websocket rooms on early connection failure**
  ([#192](https://github.com/reearth/ygo/issues/192)): a room created for a
  connection that failed before any peer registered (connection-limit denial
  or WebSocket upgrade failure) is now reaped instead of leaking the room and
  its persistence/awareness goroutines.

### Testing

- Added a Go-internal multi-peer move-convergence fuzzer sweep
  (`TestFuzzConvergenceMoves`, [#191](https://github.com/reearth/ygo/issues/191)).
  Move is a ygo wire extension the yjs reference implementation cannot
  decode, so moves are validated by internal convergence rather than the yjs
  cross-impl oracle.
- Added yjs-interop guard tests for nested `Y.Map` (and non-finite `NaN`)
  values round-tripping through the V1 and V2 wire formats
  ([#194](https://github.com/reearth/ygo/pull/194)), confirming ygo preserves
  a nested shared type's entries exactly as a real yjs client emits them.

## [1.39.0] — 2026-07-24

### Performance

- **O(1) amortized positional access for `YText`/`YArray`**
  ([#181](https://github.com/reearth/ygo/issues/181)): a Yjs-style
  bidirectional, move-aware search-marker structure replaces the old
  forward-only position cache behind `YArray.Get`/`Slice`, the shared
  `deleteRange` used by `YText`/`YArray` deletes, and `YText.Format` /
  `ApplyDelta`'s positional cursor. Internal only — no public API change.
  Measured on a 100k-node document: random-position insert ~101× faster
  (632µs → 6.3µs), reverse (backward-walking) insert ~916× faster
  (1.15ms → 1.26µs — this was the O(n²) cliff the old forward-only cache hit
  on backward walks), random `Get` ~114× faster (481µs → 4.2µs).

### Fixed

- **`YText.ApplyDelta` format-bleed into a following insert**
  ([#181](https://github.com/reearth/ygo/issues/181)): an `insert` op with no
  `Attributes` of its own no longer inherits formatting from a preceding
  `{retain, attributes}` op — matching the Yjs/Quill rule that an insert's
  formatting comes only from its own `Attributes`. This is a behaviour
  change: code relying on the old bleed-through will see different
  formatting output. Also fixed: consecutive attribute-less inserts could
  integrate out of order.
- **Room load no longer serializes under the global room-map lock**
  ([#182](https://github.com/reearth/ygo/issues/182)): `LoadDoc` /
  full-state decode / `OnLoadDocument` previously ran while holding the
  server's single rooms lock, so one slow or large room load stalled every
  other room's create/lookup/evict process-wide. Loading now runs off-lock
  behind a per-room `ready` barrier — concurrent connects to distinct rooms
  load in parallel — while a reentrant load into a room still loading (e.g.
  the cluster relay's `Inject`) waits on the same barrier instead of
  double-loading.

### Added

- **`Server.RoomIdleTimeout` and `Server.MaxResidentRooms`**
  ([#183](https://github.com/reearth/ygo/issues/183)): `RoomIdleTimeout
  time.Duration` keeps a room resident in memory for this long after its
  last peer disconnects — the durable flush-before-evict still runs
  immediately, but the in-memory doc and worker stay warm so a quick
  reconnect skips a full `LoadDoc` reload; zero (the default) preserves the
  previous eager-evict-on-last-peer behaviour. `MaxResidentRooms int` bounds
  how many idle-resident rooms stay warm at once — once the count exceeds it,
  a background sweeper evicts the least-recently-idle rooms first; zero is
  unbounded and only meaningful together with `RoomIdleTimeout > 0`.


## [1.38.0] — 2026-07-24

### Added

- **Awareness `OnUpdate` event + `Meta(clientID)` accessor**
  ([#105](https://github.com/reearth/ygo/issues/105)): `OnUpdate` fires on every
  applied awareness entry including heartbeats, distinct from the content-only
  `OnChange`; `Meta(clientID)` returns the per-client `{Clock, LastUpdated}`,
  retained for tombstones to match Yjs `y-protocols`/yrs.
- **Hocuspocus in-band token auth + docName framing**
  ([#104](https://github.com/reearth/ygo/issues/104)): opt-in
  `Server.HocuspocusFraming` reads/writes docName-prefixed frames for real
  `@hocuspocus/provider` interop; new `Server.OnTokenAuth` hook handles the
  in-band Auth message (tag 2), replying `Authenticated`/`PermissionDenied` and
  closing denied connections with WebSocket code `4401`. Complements (does not
  replace) `AuthFunc`/`Authorize`; `OnTokenAuth` is a handshake reply and
  optional read-only downgrade, not a document-confidentiality gate.

### Changed

- **Awareness `OnChange` no longer fires on content-identical re-emits**
  ([#105](https://github.com/reearth/ygo/issues/105)): a remote heartbeat via
  `ApplyUpdate` and a local same-content `SetLocalState` now fire `OnUpdate`
  only, not `OnChange` — use `OnUpdate` for heartbeat/liveness signals.
  `Heartbeat()` now fires `OnUpdate` (previously fired no observers). A
  reactivated (removed→returning) client is now classified `Updated` rather than
  `Added`, matching Yjs/yrs. The in-repo `provider/websocket` cluster relay now
  subscribes to awareness via `OnUpdate` (not `OnChange`) so that cross-node
  liveness (heartbeats) keeps propagating to other nodes; other `OnChange`
  consumers, such as the mobile UI presence observer, intentionally remain
  content-only.

## [1.37.0] — 2026-07-23

### Fixed

- **Lost edits on quick refresh with coalesced persistence**: the websocket
  server evicted a room from its in-memory map before the pending coalesced
  batch was flushed, so a fast reconnect could reload stale state from the
  backing store and miss the just-made edit. The room-teardown paths
  (`handleDisconnect`, `CloseRoom`) now flush the batch durably — and await it —
  while the room is still discoverable, then re-check and evict; a peer that
  reconnects during the flush reuses the live in-memory document. Follow-up to
  the v1.36.0 coalescing work ([#175](https://github.com/reearth/ygo/issues/175)).

### Added

- **`CompactableAdapter`** (optional `PersistenceAdapter` extension) and
  **`Server.CompactEvery`** ([#175](https://github.com/reearth/ygo/issues/175)):
  the server calls `Compact(ctx, room)` on room unload, and — when
  `CompactEvery > 0` — after every N persistence flushes, letting an adapter
  bound stored-version growth. `persistence.LegacyAdapter` implements it (new
  `KeepVersions` field) by forwarding to the existing
  `VersionedPersistence.Compact`.

## [1.36.0] — 2026-07-22

### Changed

- **Websocket persistence writes are now coalesced by default (behaviour
  change)** ([#175](https://github.com/reearth/ygo/issues/175)): the per-room
  persistence worker debounces backing-store writes — a 2s window that resets
  on every new update, capped by a 10s max wait measured from the batch's
  first update — and merges each coalesced burst into a single `StoreUpdate`
  call, instead of writing once per committed transaction. This cuts
  persistence latency and version churn under load (Hocuspocus parity). Only
  servers with a `PersistenceAdapter` configured (`NewServerWithPersistence`
  or an explicit persistence set) are affected; a plain `NewServer()` has no
  persistence and is unaffected. Restore the previous strict per-update
  behaviour with `Server.PersistCoalesceWindow = -1`.

### Added

- **`Server.PersistCoalesceWindow` and `Server.PersistCoalesceMaxWait`**
  ([#175](https://github.com/reearth/ygo/issues/175)): new `time.Duration`
  fields to tune or disable persistence coalescing. Zero uses the defaults
  (2s window, 10s max wait); a negative `PersistCoalesceWindow` (e.g. `-1`)
  disables coalescing entirely, reverting to strict one-`StoreUpdate`-per-update
  writes; `PersistCoalesceMaxWait` is clamped to be at least
  `PersistCoalesceWindow`.

## [1.35.0] — 2026-07-20

### Fixed

- **Head-of-line blocking in the websocket broadcast writer**
  ([#172](https://github.com/reearth/ygo/issues/172)): `runWriter` held the
  per-peer write mutex (`wmu`) across the blocking `conn.WriteMessage`. Because
  `broadcast()` takes the same `wmu` to enqueue frames for *other* peers, a
  single slow or stalled peer could block the broadcasting peer for up to
  `writeTimeout`, and the write-queue-overflow branch could never be reached
  while a write was in flight. The write path now holds `wmu` only long enough to
  read the `closed` flag, then runs `SetWriteDeadline` + `WriteMessage` without
  it — safe because `runWriter` is the sole goroutine that calls
  `conn.WriteMessage`, and gorilla/websocket permits `conn.Close()` concurrently
  with a write. This also fixes a false-positive slow-peer test that only ever
  passed on its own client read-deadline expiring.

### Added

- **`SlowPeerResync` policy for graceful slow-peer recovery**
  ([#172](https://github.com/reearth/ygo/issues/172)): new
  `provider/websocket.Server.SlowPeerPolicy` field of type `SlowPeerPolicy`.
  `SlowPeerDisconnect` (default) is unchanged — it closes a peer whose bounded
  broadcast queue (`PeerWriteQueueSize`) overflows, forcing reconnect-and-resync.
  `SlowPeerResync` instead keeps the connection open: it drops the now-stale
  delta, flags the peer, and has `runWriter` send a full-state `SyncStep2` (plus
  current awareness) once the write queue drains, so a transiently-slow peer (a
  brief GC pause, a busy tab, a burst of large updates) converges in place
  without reconnect churn. Set it before the server starts serving.

### Changed

- **Default `PeerWriteQueueSize` bumped 256 → 512**: a larger per-peer broadcast
  queue gives transiently-slow peers more slack before overflowing (matching the
  yrs shared broadcast ring of 512), so the slow-peer path is hit less often;
  the `SlowPeerResync` policy then handles the overflows that still occur.
  Callers can still override via `Server.PeerWriteQueueSize`.

## [1.34.0] — 2026-07-18

### Added

- **On-device editing for the mobile bindings**
  ([#118](https://github.com/reearth/ygo/issues/118)): `mobile.Doc` gains
  gomobile-safe mutators — `InsertText`, `InsertTextWithAttributes`, `DeleteText`,
  `FormatText`, `InsertArray`, `DeleteArray`, `SetMap`, `DeleteMapKey` — each
  validated and transaction-wrapped, returning an error (never panicking) on bad
  input. A Swift/Kotlin app is now a full editor, not just a viewer.
- **Push change-notifications for the mobile bindings**
  ([#119](https://github.com/reearth/ygo/issues/119)): `Doc.Observe` delivers the
  V1 update bytes plus a `local` flag after each committed transaction;
  `Awareness.Observe` delivers `{added,updated,removed}` client-id sets. Delivery
  is on a background goroutine; `Subscription.Close()` unsubscribes and all
  observers detach on `Doc`/`Awareness` `Close`.
- **`Awareness.PurgeTombstones(grace)` reclaims aged removal tombstones**
  ([#166](https://github.com/reearth/ygo/issues/166)). When a client is removed
  or expires, its entry is kept as a null-state tombstone so its clock can still
  encode removals and reject stale re-adds. These tombstones were never
  reclaimed: because they count toward `SetMaxClients` (deliberately, to bound a
  peer inventing null-state client IDs), a high-churn room's entry count grew
  monotonically and could eventually **refuse new, legitimate clients** — and
  every full `EncodeUpdate(nil)` kept re-broadcasting them. `PurgeTombstones`
  drops tombstones older than `grace` (a non-positive `grace` is a no-op; the
  local client is never purged; no observer event fires). `StartAutoExpiry` now
  runs it automatically each tick as a second stage — `RemoveExpired(timeout)`
  then `PurgeTombstones(2*timeout)` — so `grace` outlives normal update
  reordering before a tombstone's clock is forgotten. Callers driving expiry
  manually should pair `RemoveExpired` with `PurgeTombstones`.

### Changed

- **Idiomatic Yjs JSON from the mobile read accessors**
  ([#109](https://github.com/reearth/ygo/issues/109)): `Doc.GetTextJSON` now emits
  idiomatic single-op Yjs delta (`[{"insert":"hi","attributes":{...}}]`) and
  `Awareness.StatesJSON` emits `{"<clientID>": <state>}` without the internal
  clock. These reshape two mobile read accessors whose output was pre-stable
  (`GetTextJSON` was explicitly documented as unstable); no core-library change.

## [1.33.0] — 2026-07-18

### Fixed

- **XML wire conformance with yjs (`Y.XmlFragment`/`Y.XmlElement`/`Y.XmlText`).**
  Three fixes make ygo's XML types byte-conformant with yjs@13.6 over both V1
  and V2 updates (the y-prosemirror shapes: element attributes, nested
  elements, text marks, concurrent merges):
  - Detached XML subtrees and detached `YText` now **buffer** mutations
    (Yjs `_prelimContent`/`_prelimAttrs`/`_pending` parity) and materialise
    items only when the subtree attaches, top-down — children first, then
    attributes. Building a tree bottom-up previously assigned child clocks
    below the container's, emitting same-client forward parent references
    that crash `Y.applyUpdate` in yjs (`findIndexSS` TypeError) and that
    ygo itself parked forever on re-apply (fragment emptied). A detached
    fragment/element **reflects its buffered prelim content** to readers
    (`Len`, `Children`, attribute getters, `ToXML`), matching yjs's
    `_prelimContent`-aware `length`/`toArray()` — so `Insert(txn, Len(),
    node)` appends rather than prepending, and iteration sees what was
    inserted before attach. Nested `YXmlText` content stays opaque until
    attach (`Len` 0, empty `ToString`), mirroring yjs. (Reflecting prelim
    *attributes* on read is intentionally more complete than yjs, which
    hides `_prelimAttrs` until integrate; ygo keeps detached reads
    consistent with the attached view. Wire bytes are unaffected either way.)
  - Non-string XML attribute values (e.g. a ProseMirror heading's
    `level=1`, a number) are no longer dropped by the attribute getters.
  - The V2 encoder no longer deduplicates keys, matching the yjs reference
    encoder exactly (yjs ships `writeKey` with dedup deliberately disabled;
    older yjs clients cannot read deduped updates). The decoder still
    accepts both shapes.

### Added

- **Typed XML attribute accessors** — `YXmlElement.SetAttributeValue`,
  `GetAttributeValue`, `GetAttributeValues` preserve the attribute's wire
  value type end-to-end. The string-typed `GetAttribute`/`GetAttributes`
  now render non-string scalars best-effort instead of dropping them.
- **XML JS-fixture conformance suite** — `crdt/yxml_yjs_conformance_test.go`
  applies genuine yjs@13.6 update bytes (decode, byte-identical re-encode in
  V1 and V2, byte-identical authoring against pinned clientIDs,
  diff-vs-state-vector, concurrent merge in both orders), mirroring the
  existing YMap/YText conformance suites.

### Changed

- **V2 updates can be larger for XML-heavy documents**: with key dedup
  disabled on encode (yjs parity, see above), every repeated key —
  `ContentFormat` keys like `strong`, repeated element node names like
  `paragraph` — is re-emitted rather than back-referenced. This is the size
  cost of byte-compatibility with the yjs reference encoder.

## [1.32.0] — 2026-07-17

### Added

- **Transaction-scoped root accessors** — `Transaction.GetText`, `GetMap`,
  `GetArray`, `GetXmlFragment` resolve (and create on first use) root types from
  inside a `Transact` callback without re-locking, reusing the lock the
  transaction already holds. Previously the natural `doc.GetText(...)` call
  inside a callback self-deadlocked the non-reentrant document lock, silently
  and permanently ([#138](https://github.com/reearth/ygo/issues/138)). The
  accessors are valid only inside the callback that received the transaction and
  **panic once the transaction has committed** (e.g. from an
  `OnAfterTransaction` observer or a retained `*Transaction`) instead of
  silently touching document state without the lock.
- **Randomized convergence fuzz framework
  ([#70](https://github.com/reearth/ygo/issues/70)).** `testutil/fuzz`
  generates seed-reproducible multi-peer scenarios (random ops across
  Text/Array/Map/XML, nested containers, delivery via Apply/Merge/Diff on V1 and
  V2, plus GC), asserts all ygo peers converge, and — when Node + `yjs` are
  present — checks ygo against real Yjs both logically and by round-trip
  (`TestFuzzCrossImpl`). Failures print a seed (`FUZZ_SEED=<n>` to replay) and
  shrink to a minimal scenario (`fuzz.Shrink`); a regression corpus
  (`testutil/fuzz/corpus`) locks in known cases. CI runs a fixed 1,000-seed set;
  `FUZZ_ITER=50000` drives heavier local soak runs. This framework found the
  YArray.Push (#158) and YText tombstone-anchoring + cache-invalidation (#160)
  divergences fixed in v1.31.5 and v1.31.6.
- **Cross-language Yjs conformance is now enforced in CI
  ([#99](https://github.com/reearth/ygo/issues/99)).** Cross-impl tests hard-fail
  (no silent skip) under `YGO_REQUIRE_NODE=1`; a symmetric Map/Array/Text/XML
  fixture matrix (V1+V2) decodes genuine `yjs@13.6.30` bytes node-free; and a
  fixture-drift CI job regenerates from the pinned yjs and fails on divergence.

### Changed

- **Documented the locking contract honestly** on `Transact` and the
  Doc-level accessors: anything that takes the document lock —
  `Doc.GetText`/`GetMap`/`GetArray`/`GetXmlFragment`, `Doc.Load`,
  observer registration, and nested `Transact` on the same `Doc` — still
  deadlocks silently when called inside a `Transact` callback (Go exposes
  no goroutine identity with which to detect it). Use the transaction
  accessors or resolve handles before the transaction.

## [1.31.6] — 2026-07-13

CRDT convergence + correctness patch. No API changes. Found by ygo's
cross-implementation convergence fuzzer (#70), which compares ygo's public API
against live Yjs. Three related, tombstone-triggered fixes
([#160](https://github.com/reearth/ygo/issues/160)).

### Fixed

- **`YText.Insert` anchored a run before an adjacent tombstone, diverging from
  Yjs (the text-path mirror of #158).** `Insert`/`InsertEmbed` anchored a new
  run relative to the last **live** item, leaving `originRight` pointing at an
  adjacent tombstone, so the run landed *before* it. Yjs's text path advances
  its cursor past deleted items before anchoring, landing *after* them; two
  peers inserting next to the same tombstone therefore ordered their runs
  differently. `Insert`/`InsertEmbed` now advance the anchor past adjacent
  deleted items. (Only text was affected — Yjs's array path doesn't skip
  tombstones, so arrays/maps/XML already converged.)
- **Stale `firstLiveCache` after inserting past leading tombstones.** Inserting
  a live run after leading tombstones made it the first live item without it
  becoming the list head, so the only insert-time `firstLiveCache` invalidation
  (the new-head branch) never fired. A later `Delete` then walked from a stale
  cached head and tombstoned the wrong indices (it could silently no-op).
  `integrate` now also invalidates when a live item lands after a deleted left
  neighbour. (Exposed by the fix above.)
- **Stale `posCache` after a remote delete-only apply (pre-existing).** Remote
  applies run with `Local==true`, so `item.delete`'s position-cache
  invalidation was skipped and the remote delete-set path never cleared it. A
  remote update that only tombstoned an item left cached `(index → item)`
  entries for still-live items after it with an index that was too high, so the
  next local positioned insert resolved the wrong neighbour. The remote
  delete-set path now invalidates the position cache after deleting a countable
  item.

## [1.31.5] — 2026-07-13

CRDT convergence patch. No API changes. Found by ygo's cross-implementation
convergence fuzzer (#70), which compares ygo's public API against live Yjs.

### Fixed

- **`YArray.Push` diverged from Yjs's `push` when the array's tail was a
  tombstone ([#158](https://github.com/reearth/ygo/issues/158)).** `Push`
  delegated to `Insert(Len())`, which anchors the new element after the last
  **live** element (the live-index walk skips tombstones). Yjs's `push`
  (`typeListPushGenerics`) anchors after the last **physical** item, tombstones
  included. When the tail was a deleted element the two produced different YATA
  anchors (`origin=nil, rightOrigin=tombstone` vs `origin=tombstone,
  rightOrigin=null`), so a ygo peer and a Yjs peer that both pushed concurrently
  onto such an array ordered the merged result differently. `Push` now appends
  after the physical tail, matching Yjs. `Insert` at an explicit index is
  unchanged — it already matched Yjs's `insert`.

## [1.31.4] — 2026-07-13

CRDT convergence patch. No API changes. Found by the randomized convergence
fuzzer (#70) once nested containers were exercised, and confirmed to converge
in real Yjs where ygo diverged.

### Fixed

- **A deleted-and-GC'd container's orphaned attribute could be mis-grafted onto
  an unrelated root map, diverging peers
  ([#156](https://github.com/reearth/ygo/issues/156)).** When an XML element (or
  other nested container) is deleted, auto-GC (default `gc:true`) replaces its
  `ContentType` with a `ContentDeleted` tombstone, so a concurrent attribute
  write on that element arrives as a keyed item whose parent can no longer be
  resolved. A store-wide fallback (`findParentForMapEntry`) then attached that
  orphan to the **first** map-type parent it happened to find while scanning the
  store — a choice that depends on integration order and Go map iteration, so
  two peers that saw the same updates in different orders ended up with a
  spurious key (e.g. `"id"`) on the root map on one side only. The fallback is
  removed at all three resolve sites (V1 within-update, V1 doc-level drain, and
  V2); such orphans now drop on every peer, matching Yjs, which integrates an
  item with an unresolved parent as a no-op. The divergence was pre-existing and
  had been masked by the pre-#154 hard abort; it hit 3 of the first 1000 fuzzer
  seeds, and all 1000 now converge.

## [1.31.3] — 2026-07-13

CRDT convergence patch. No API changes. Found by the new randomized convergence
fuzzer (#70) once nested containers were exercised, and confirmed against real
Yjs.

### Fixed

- **Deleting a GC'd nested container aborted a concurrent child-merge
  ([#154](https://github.com/reearth/ygo/issues/154)).** When a nested container
  (e.g. an XML element) is deleted, auto-GC (default `gc:true`) replaces its
  `ContentType` with a `ContentDeleted` tombstone. A concurrent remote update
  that still referenced that container by parent-ID then failed a
  `ContentType` type-assertion and returned a hard "parent item is not a
  ContentType" error, aborting the **entire** update/merge instead of dropping
  the one orphaned child. All four sites (V1/V2 decode and within-update
  resolve) now treat a non-ContentType parent-by-ID as an orphan
  (`parent = nil`) and continue, matching Yjs. This also reverses the
  overly-strict resolve-pass error introduced in v1.31.2.

## [1.31.2] — 2026-07-13

CRDT convergence patch. No API changes. Both fixes were found by ygo's new
randomized convergence fuzzer (#70) and confirmed by independent harness-free
isolation.

### Fixed

- **`ApplyUpdateV2` mis-positioned an item whose `OriginRight` was a
  not-yet-integrated clock ([#151](https://github.com/reearth/ygo/issues/151)).**
  V2 decodes client groups in descending client order, so a higher-clientID
  item could reach integration before its lower-clientID right neighbour
  existed and land at the wrong position, diverging from `ApplyUpdateV1` for an
  identical logical update. `applyV2Txn` now defers such an item (first-pass
  `OriginRight`-clock guard plus a retry-loop `itemFutureDep` check), matching
  the V1 apply path — the C-2 `rightOrigin`-parking fix (#65/#68) that had never
  been ported to V2.
- **`MergeUpdates`/`DiffUpdate` stripped a real item's origin when its parent
  was outside the input set, on both V1 and V2
  ([#152](https://github.com/reearth/ygo/issues/152)).** The re-encoders cleared
  `Origin`/`OriginRight` whenever the referenced neighbour's `Parent` was nil —
  but a `Parent` is also nil when its anchor lives in the receiver's base rather
  than in the merged update. Stripping detached the item, so the receiver
  integrated it at the type head (reorder/loss). The encoders now strip only
  when the neighbour is a genuine GC orphan (no `Parent` and no
  `Origin`/`OriginRight`/`parentID`); genuine GC-origin handling (#125) is
  preserved.

## [1.31.1] — 2026-07-11

Correctness and performance patch. No API changes. Several of these fixes were
surfaced by ygo's new randomized convergence fuzzer (#70).

### Fixed

- **YMap key silently lost on `ApplyUpdateV1` ([#149](https://github.com/reearth/ygo/issues/149)).**
  When a map-keyed item's origin was authored by a higher-clientID peer, the
  item decoded before its origin's client group and took the V1 deferred-parent
  retry path, which resolved the parent but did not inherit `ParentSub`. The
  item integrated keyless and vanished from the map — a single document's own
  full-state encode could fail to round-trip, dropping a live key
  non-deterministically by arrival order. The V1 within-update resolver now
  inherits `ParentSub` like the sibling sites and the V2 decoder already do.
- **`ApplyUpdateV2` hard-failed on a deferred parent-by-ID child
  ([#146](https://github.com/reearth/ygo/issues/146)).** When a nested
  container's first child was authored by a higher-clientID peer, V2's
  descending client-group order decoded the child before its parent. The V2
  decoder now defers and resolves it (parity with the V1 `#140` fix) instead of
  returning `parent item not found`.
- **V2 struct-level merge/diff dropped a deferred parent-by-ID child.**
  `MergeUpdatesV2`/`DiffUpdateV2` re-encoded such a child as a GC placeholder,
  losing its content and parent link. `encodeItemV2` now excludes `parentID`
  from the GC-orphan path and re-emits the explicit parent-by-ID, and both the
  V1 and V2 resolve passes return a consistent error on a genuinely corrupt
  (non-container) parent-by-ID rather than silently orphaning.
- **`examples/peer-sync` deadlocked ([#138](https://github.com/reearth/ygo/issues/138)).**
  The example called `GetText`/`GetArray`/`GetMap` inside a `Transact` callback
  (a re-entrant document-lock hang); the shared-type handles are now resolved
  before the transaction, matching `examples/http-sync`.

### Performance

- **V2 string-column decode is now O(n), not O(n²).** `ApplyUpdateV2` on
  string-heavy documents drops roughly 6×, on par with `ApplyUpdateV1`.
## [1.31.0] — 2026-07-09

### Added

- **Subdocument lifecycle (#63).** A `Doc` can now embed another `Doc` as a
  subdocument — its own clock space and GUID, nested inside a parent doc's
  `YMap` — mirroring Yjs's subdocuments feature. Embedding uses the existing
  `YMap.Set(txn, key, value)`: pass a `*crdt.Doc` as the value and it is
  wired up as a `ContentDoc`; `YMap.Get` returns the `*crdt.Doc` back out. A
  `Doc` may be embedded only once — embedding the same `*Doc` a second time
  panics with the new `crdt.ErrSubdocAlreadyIntegrated` (create a second
  `Doc` with the same GUID instead).
- **`Doc.GetSubdocs()` / `Doc.GetSubdocGUIDs()`** — the subdocuments
  currently resident on a doc, sorted by GUID. The registry reconciles on
  every committed transaction regardless of whether anything observes via
  `OnSubdocs`.
- **`Doc.OnSubdocs(func(crdt.SubdocsEvent)) func()`** — subscribes to
  subdocument lifecycle changes; returns an unsubscribe closure (same
  pattern as `Observe`). Fires at most once per transaction.
- **`crdt.SubdocsEvent{Added, Removed, Loaded []*Doc}`** — reports docs newly
  embedded, docs detached (their `YMap` entry deleted), and docs that should
  now be synced. Embedding and deleting the same doc within one transaction
  cancels out, so no event fires for a net no-op.
- **`Doc.Load()`** — signals that a subdocument's data should be synced.
  Flips `ShouldLoad()` to `true` and, for a doc already embedded in a
  parent, emits a `Loaded` event on the parent. Idempotent. Must not be
  called from inside a `Transact` closure — like `GetText`, it acquires a
  document lock itself (the parent's, not the callee's).
- **`crdt.WithAutoLoad(bool)`**, **`crdt.WithShouldLoad(bool)`**,
  **`crdt.WithCollectionID(string)`** — new `DocOption`s for subdocument
  configuration, plus matching accessors `Doc.AutoLoad()`, `Doc.ShouldLoad()`,
  and `Doc.CollectionID()`. A doc constructed directly defaults
  `ShouldLoad()` to `true`; a doc materialized from a decoded update starts
  `false` (derived from `autoLoad`, matching Yjs) until `Load()` is called.
- **`crdt.Example_subdocs`** — a runnable godoc example
  (`crdt/example_subdocs_test.go`) showing embed → `OnSubdocs` → `GetSubdocGUIDs`.
- **`ContentDoc` opts round-trip on both wire formats.** A subdocument's
  guid/gc/autoLoad/collectionId opts now survive V1 and V2 encode/decode
  (previously the V2 encoder wrote an empty opts object) and survive
  `MergeUpdatesV1`/`MergeUpdatesV2`. Byte-parity with real Yjs is verified by
  decoding a fixture captured from a genuine `yjs@13.6.30` `Y.Doc` that
  embeds a subdocument.

### Changed

- **`crdt.New()` now defaults a Doc's `guid` to a random uuidv4** (was `""`).
  This is Yjs parity (JS Yjs defaults `guid: uuidv4()`) and needed so every
  locally-created doc has a usable identifier for subdocument embedding. It
  is an observable change to `Doc.GUID()`: code that previously saw `""` from
  a `crdt.New()` doc (without `WithGUID`) now sees a random UUID string. Docs
  constructed with `crdt.WithGUID(...)` are unaffected.

Live cross-peer subdocument sync (a provider recognizing `Added`/`Loaded`
events and syncing the subdocument's contents over the wire) is a separate,
tracked follow-up — see [#142](https://github.com/reearth/ygo/issues/142).

## [1.30.1] — 2026-07-08

### Fixed

- **`MergeUpdatesV1`/`DiffUpdateV1` silently dropped a nested-type child whose
  parent is referenced by item-ID when the container is in a later client group**
  (the deferred parent-by-ID / C-3 case). The struct-level merge decodes structs
  without integrating them, so a deferred child kept `Parent == nil` with only
  `parentID` set; `encodeItem` then (1) matched the GC-orphan guard and re-encoded
  the child as a content-less GC placeholder, and (2) wrote an empty-named root
  type for the parent — either way detaching the child. A 37-byte full-state
  update round-tripped through `MergeUpdatesV1` came back 20 bytes with the child
  reduced to a GC placeholder, so `MergeUpdatesV1(u)` was not equivalent to
  apply-then-encode. Regression from the struct-level merge rewrite (#125),
  present v1.27.0–v1.30.0. Fixed by excluding deferred `parentID` items from the
  GC-orphan guard and re-emitting the explicit parent-by-ID when `Parent` is
  still unresolved. Consumers that reconstruct a document by folding a base
  snapshot plus tail updates through `MergeUpdatesV1` (e.g. loading from
  persistence) no longer lose nested-type children authored by a lower-clientID
  peer. (#140)

## [1.30.0] — 2026-07-03

This release bundles two additive features: read-only WebSocket connections
(#59) and the CRDT attribution API (#56).

### Added

- **`websocket.Server.Authorize`** — a richer alternative to `AuthFunc`:
  `func(*http.Request) (ConnectionConfig, bool)`. The bool accepts/rejects the
  connection (false → 401, as before); the returned `ConnectionConfig` describes
  the accepted connection. The first field is `ReadOnly`. When `Authorize` is set
  it takes precedence over `AuthFunc`; `AuthFunc` is unchanged and still grants
  read-write. This enables Hocuspocus-style read-only connections — public-read
  docs, viewer roles, monitoring connections (#59).
- **`websocket.ConnectionConfig`** — per-connection configuration returned by
  `Authorize`. Currently carries `ReadOnly bool`; extensible for future
  per-connection settings. (#59)
- **`crdt.IDSet`** (yjs-v14 `IdSet`) — a per-client set of item-ID runs
  (`(clock, len)`), with `Add`, `Has`/`HasID`, `Clients`, `Ranges`, `IsEmpty`,
  and `Clone`. Wire codec `EncodeIDSet`/`DecodeIDSet` is byte-compatible with
  published yjs v14's `writeIdSet`/`readIdSet` (pinned `npm:yjs@14.0.0-16`). (#56)
- **`crdt.IDMap`** (yjs-v14 `IdMap`) — `IDSet` plus attribution metadata per
  range; overlapping ranges split and their attributes join on read
  (`Add`, `Has`, `Clients`, `Ranges`, `Slice`, `IsEmpty`). Wire codec
  `EncodeIDMap`/`DecodeIDMap` is byte-compatible with published yjs v14's
  `writeIdMap`/`readIdMap` (same pin). (#56)
- **`crdt.ContentAttribute`** (yjs-v14 `ContentAttribute`) — one `{Name,
  Value}` attribution fact. `NewContentAttribute`/`MustContentAttribute`
  validate `Value` against the lib0 `any` domain so an unsupported value
  (`ErrUnsupportedAttributeValue`) fails at the call site instead of panicking
  inside the encoder. (#56)
- **`crdt.ContentIDs`** / **`crdt.ContentMap`** — the insert/delete pair of
  `IDSet`s or `IDMap`s for one update or doc. `EncodeContentIDs`/`DecodeContentIDs`
  and `EncodeContentMap`/`DecodeContentMap` encode inserts then deletes, following
  yjs-main's `writeContentIds`/`writeContentMap` composition; each half is
  byte-verified against the same yjs v14 pin, but no published yjs v14 rc
  exposes a top-level `ContentMap`/`encodeContentMap` export to pin the
  wrapper itself against (that API exists only on yjs's unreleased `main`). (#56)
- **Builders**: `ContentIDsFromUpdateV1`/`ContentIDsFromUpdateV2` (extract from a
  V1/V2 update without integrating it — the entry point for stamping an incoming
  update), `InsertSetFromDoc`/`DeleteSetFromDoc` (yjs
  `createInsertSetFromStructStore`/`createDeleteSetFromStructStore`),
  `CreateContentMapFromContentIDs` (yjs `createContentMapFromContentIds` — stamp
  insert/delete IDs with attributes). (#56)
- **Set algebra**: `MergeIDSets`/`MergeIDMaps`, `ExcludeIDSet`/`ExcludeIDMap`,
  `IntersectIDSets`/`IntersectIDMaps`, `FilterIDMap`, `IDSetFromIDMap`,
  `IDMapFromIDSet`, plus the `ContentMap`-level wrappers
  `MergeContentMaps`/`ExcludeContentMap`/`IntersectContentMaps`/`FilterContentMap`. (#56)
- **`crdt.Example_attribution`** — a runnable godoc example
  (`crdt/example_attribution_test.go`) showing the full stamp → encode → store
  → decode round trip. (#56)

### Changed

- **Read-only WebSocket peers drop inbound writes.** A peer accepted with
  `ConnectionConfig{ReadOnly: true}` still receives document and awareness
  broadcasts and can request state (its `SyncStep1` is answered with `SyncStep2`)
  and query awareness, but its inbound writes are dropped server-side: sync
  `SyncStep2`/`Update` messages, Hocuspocus `SyncReply` (tag 4), and awareness
  updates are not applied or broadcast. Stateless signals (tags 5/6) are not
  gated by read-only. This is additive — connections authorized via `AuthFunc`
  (or with no auth hook) remain read-write. (#59)

### Security

- **Decode ceilings on all four attribution decoders.** `DecodeIDSet`,
  `DecodeIDMap`, `DecodeContentIDs`, and `DecodeContentMap` bound every
  length-prefixed count (client count, range count, attribute count) against the
  decoder's remaining input before allocating, and `DecodeIDMap` additionally
  caps the per-range attribute pre-allocation (the pointer-slice analogue of the
  `encoding` `maxAnyElements` guard, N-C2), so a crafted/truncated payload cannot
  trigger an oversized allocation ahead of the eventual read failure. Errors are
  wrapped in `ErrAttributionDecode`. (#56)

### Docs

- New README **Attribution** section: the primitive/builder/algebra surface,
  a stamp→encode→store→decode code sample mirroring the godoc example, the
  y-redis (y/hub) positioning, the exact yjs v14 pin this release is verified
  against, the scope boundary between byte-verified `IDSet`/`IDMap` and the
  `ContentMap` wrapper (which follows yjs-main's composition but has no
  published function to pin against yet), and the GC caveat for rendering
  attributed history (retain updates, or create the doc `WithGC(false)`). (#56)

## [1.29.1] — 2026-06-29

### Fixed

- **WebSocket clustering deadlock**: `getOrCreateRoom` invoked the relay's
  `RoomActivated` callback while holding the server's rooms lock (`s.rmu`). A relay
  that replays stream history from within `RoomActivated` by calling `Sink.Inject`
  re-entered `getOrCreateRoom` and blocked on the same non-reentrant mutex,
  deadlocking the goroutine while it still held the lock and wedging the entire
  instance — every subsequent room create or serve blocked. This was reachable in
  normal multi-node operation: the second instance to activate a room whose cluster
  stream already had history ran a catch-up replay at activation time and
  deadlocked. `RoomActivated` now fires after the rooms lock is released and the
  room is published, so a re-entrant `Inject` finds the room and returns instead of
  deadlocking. This mirrors `RoomDeactivated`, which already fired off-lock. (#133)

## [1.29.0] — 2026-06-19

### Added

- **`http.Server.AuthFunc`** — an optional `func(*http.Request) bool` called before
  any document is read or mutated; returning false rejects the request with 401.
  The HTTP provider previously had no auth hook (any caller could GET full state or
  POST arbitrary updates), so this brings it to parity with the WebSocket provider's
  existing `AuthFunc` (security finding S-5, #50).
- **`http.Server.MaxUpdateBytes`** — configurable POST-body cap (bytes); oversize
  bodies are rejected with 413 before being buffered. Zero keeps the existing
  64 MiB default. (#50)
- **`websocket.Server.MessageRateLimit` / `MessageRateBurst`** — optional per-peer
  inbound message rate limit (token bucket, `golang.org/x/time/rate`). Each peer
  gets its own limiter; a peer that exceeds it is **disconnected** rather than
  having the offending message dropped (silently discarding a CRDT update would
  leave the peer permanently diverged). Zero (the default) is unlimited, preserving
  existing behaviour (security finding S-7, #51).

### Changed

- **The HTTP provider now validates room names**, rejecting empty, oversized,
  `.`/`..`, and control-character names with 400. This is a behaviour change:
  names that were previously accepted are now rejected. The rule matches the
  WebSocket provider's and is centralised in a shared internal validator so both
  providers enforce one definition. (#50)
- **`websocket.Server.AllowedOrigins` now supports `*` wildcards.** Each entry
  may contain one or more `*` wildcards, each matching any run of characters
  (e.g. `https://*.netlify.app`, `https://pr-*---web-*.run.app`), in addition to
  exact origins and the bare `*` allow-all. Literal segments are anchored to the
  start and end of the Origin, so a wildcard cannot spoof a different host
  (`https://*.example.com` does not match `https://x.example.com.evil`); a
  *trailing* `*` matches only an optional `:<port>` (`https://app.example.com*`
  matches `https://app.example.com:8443` but not `https://app.example.com.evil`).
  Matching is case-insensitive. Previously only exact matches (and a bare `*`)
  were honored, so wildcard entries silently never matched. (#129)

## [1.28.0] — 2026-06-18

### Added

- **`crdt.CreateDocFromSnapshot(src, snap)`** reconstructs the state a snapshot
  captured into a new, independent `Doc` — the Go equivalent of Yjs JS's
  `createDocFromSnapshot`. Items inserted after the snapshot are excluded and
  post-snapshot deletions are not applied, so a key/element deleted after the
  snapshot reappears in the reconstruction. The returned doc is non-GC, so it can
  be snapshotted or restored from again. (#58)
- **`crdt.ErrSnapshotSourceGCed`** is returned by `CreateDocFromSnapshot`,
  `RestoreDocument`, and `EncodeStateFromSnapshot` when the source doc has GC
  enabled: a GC-enabled doc replaces deleted items' content with length-only
  tombstones at transaction commit, so an item deleted after the snapshot no
  longer carries the content it had at snapshot time and reconstruction cannot be
  faithful. Create the source `WithGC(false)`.

### Changed

- **`RestoreDocument` and `EncodeStateFromSnapshot` now guard against a
  GC-enabled source.** They return `ErrSnapshotSourceGCed` rather than silently
  producing an incomplete document/update when the source had GC enabled
  (previously they returned wrong data with a nil error). `RestoreDocument`
  delegates to `CreateDocFromSnapshot`. Callers already following the documented
  `WithGC(false)` snapshot-history contract are unaffected. (#58)

### Performance

- **`Item.integrate` conflict scan no longer reallocates its conflict-tracking
  map on every conflict-group reset.** It now reuses the map via `clear()`
  (matching Yjs's `conflictingItems.clear()`) instead of allocating a fresh one,
  which had made conflict-scan allocation quadratic in the conflict-group size.
  Under high same-position contention (many peers inserting at the same index)
  this cuts convergence allocations sharply — about −92% allocs, −55% bytes and
  −29% time at 400 concurrent same-position inserts — with no measurable change to
  the common low-contention path (`BenchmarkTwoPeerConvergence` allocations
  unchanged). Closes the last open item (C) of #54; A shipped in v1.16.0 and B was
  measured and intentionally not adopted.
## [1.27.0] — 2026-06-16

### Fixed

- **`YText.Format` no longer strips formatting outside its range.** Re-applying
  or toggling a format over a sub-range of an already-formatted run deleted the
  closing marker that bounded content *after* `index+length`, stripping the
  surrounding run's formatting — most visibly on documents loaded via
  `ApplyUpdate` (un-split runs; cf. yjs#606), but also on freshly-typed text.
  `Format` is now a faithful port of the Yjs JS `formatText` algorithm
  (cursor-based, with `minimizeAttributeChanges` / negated-attribute
  restoration), so it opens markers only where the value changes, deletes only
  in-range overlapping markers, and restores the post-range state. Verified
  against `yjs@13.6.30` across fresh and loaded docs.
- **`UndoManager` undo of a deletion now propagates to peers (CRDT-sound).**
  Undo previously flipped `Deleted = false` in place, which produced no wire
  record: a peer that already had the tombstone never revived the content, and a
  back-sync re-deleted it locally — silently losing the undo. Undo now re-inserts
  a copy of the deleted content as a new item (Yjs `redoItem`), so the
  restoration is a normal insert that converges across peers. Works for YText,
  YArray, and YMap. (Undoing a deletion of items inside a *deleted nested type*
  remains a known gap.)
- **`MergeUpdatesV1` / `DiffUpdateV1` no longer drop non-integrable structs.**
  They applied the input to a temporary document and re-encoded its *integrated*
  state, so any struct whose dependency was missing (it parked in the pending
  queue) was silently dropped — corrupting the common partial-diff case. They now
  merge at the **struct level** (Yjs `mergeUpdates`/`diffUpdate` parity): decode
  every struct without integrating, merge per client (dedup/slice overlaps,
  preserve clock gaps as skip structs), union delete sets, and re-encode — so
  non-integrable structs survive verbatim. Verified against `yjs@13.6.30`.

### Added

- **`crdt.SharedType`** — the previously-unexported interface satisfied by
  `YText` / `YArray` / `YMap` / `YXml*` is now exported, so `NewUndoManager`'s
  scope can be named from outside the package (`crdt.NewUndoManager(doc,
  []crdt.SharedType{txt, arr})`). It was effectively unusable externally before.
  Its methods stay unexported, so only ygo's own types can satisfy it.
- **Struct-level update utilities** (closes #57): `MergeUpdatesV2`,
  `DiffUpdateV2`, and `EncodeStateVectorFromUpdate` / `EncodeStateVectorFromUpdateV2`
  — the V2 columnar equivalents of the merge/diff fixes above, plus extracting a
  state vector directly from an update without integrating it. All verified
  against `yjs@13.6.30`.

### Changed

- **`YText.ToDelta` coalesces adjacent inserts with equal attributes** into a
  single op, matching Yjs JS `toDelta`. Previously each backing Item emitted its
  own op, so a run split across Items (e.g. by a `Format` boundary) produced
  several adjacent ops with identical attributes. Consumers that relied on the
  one-op-per-Item shape will now see fewer, coalesced ops (the rendered text and
  attributes are unchanged).

## [1.26.0] — 2026-06-15

### Security

- **`cmd/ygo-server` is now secure by default.** The server wires no
  authentication of its own, so it now binds `127.0.0.1:1234` (loopback only) by
  default instead of all interfaces. A non-loopback bind still works but logs a
  prominent `SECURITY` warning, since any host that can reach the port could
  otherwise read and modify every document. Front a public deployment with an
  authenticating reverse proxy.

### Fixed

- **Large single fields no longer fail to sync below the message cap (N-12).** A
  single wire field (`VarBytes` / `VarString`) was capped at a fixed 16 MiB even
  though every message layer allows 64 MiB by default — so a document with one
  >16 MiB text node or binary embed was silently rejected inside an
  otherwise-valid message. A field is now bounded by the size of the message that
  carries it (policed by the provider's own `MaxMessageBytes`), removing the
  silent failure without weakening the out-of-memory guard: `ReadVarBytes`
  returns a sub-slice that aliases the buffer, so the buffer length is the real
  bound and a crafted oversized length prefix is still rejected without
  allocating.
- **`RelativePosition` resolution matches Yjs at the end of a type.** A position
  anchored to a root type (a null-item / tname anchor — the form
  `CreateRelativePositionFromIndex` produces for an end-of-type cursor) now
  resolves to the end of the type when `Assoc >= 0` (and to the start when
  `Assoc < 0`), matching `toAbsolutePosition` in the Yjs JS reference. Previously
  it always resolved to index 0, snapping an end-of-document cursor back to the
  start. This is a resolution-semantics fix; the wire format was already aligned
  in v1.23.1 (C-4).

### Added

- **Malformed inbound frames are logged.** The websocket server previously
  dropped unreadable or unappliable messages (bad framing, malformed awareness,
  un-appliable sync / stateless) silently. It now logs each discard at `Debug`
  level with the room and error, so an operator can diagnose why a peer's edits
  never land. The level is `Debug`, not `Warn`, because the rate is
  attacker-controlled — keeping this from becoming a log-flood vector.

### Compatibility

No breaking API changes. The `ygo-server` binary's default `-addr` changes from
`:1234` to `127.0.0.1:1234`; deployments that relied on the previous
all-interfaces default must now pass `-addr :1234` (or a specific address)
explicitly — and will then see the new security warning.

## [1.25.0] — 2026-06-11

### Security

- **Bounded awareness memory growth (DoS hardening).** A peer could exhaust a
  room's memory by sending awareness updates that invent unbounded client IDs —
  including null-state entries, which bypassed the existing per-room byte cap.
  `awareness.Awareness` now supports `SetMaxClients(n)`, a cap on the number of
  distinct tracked client entries (live presence plus removal tombstones); once
  reached, previously-unseen client IDs are dropped while existing clients keep
  updating. The websocket `Server` exposes this as `MaxAwarenessClientsPerRoom`.

### Added

- **Server-side awareness expiry.** `Server.AwarenessExpiry` (when > 0) starts a
  per-room background sweep that reclaims a remote client's presence after the
  configured idle duration — clearing "ghost" presence left by peers that died
  silently (mobile sleep, NAT timeout) without a clean disconnect. The sweep
  goroutine is stopped when the room is evicted.
- **`cmd/ygo-server` flags** `-max-awareness-clients` (default 10000) and
  `-awareness-expiry` (default 30s) wire the two protections on by default for
  the turnkey server.

## [1.24.0] — 2026-06-09

### Added

- **`mobile/` — gomobile bindings for native iOS/Android** (#101). A gomobile-safe
  façade (string/int64/[]byte/error only) over `crdt` + `awareness`: `Doc`
  (apply/encode/diff + read text/map/array JSON) and `Awareness`
  (set/clear/encode/apply/states), each with a `Close()` lifecycle. Pure-Go /
  CGo-free; `golang.org/x/mobile` is a build-time tool, not a dependency. v1 is
  sync + render (on-device editing is a planned follow-up).

## [1.23.1] — 2026-06-09

### Fixed

- **Concurrent `YMap`/attribute writes no longer lose a key by apply order.**
  Last-writer-wins decided the winner from the immediate linked-list right
  neighbour, so an unrelated-key write landing between two same-key writes made
  an item falsely consider itself rightmost; receivers diverged and a cross-sync
  then deleted the key outright. The winner is now the rightmost same-key item in
  YATA order (itself order-independent), with an `itemMap` fast path that keeps
  distinct-key population O(N).
- **Out-of-order updates with a missing `rightOrigin` now park instead of
  diverging.** An item whose right origin referenced a not-yet-integrated client
  was integrated at the wrong position (permanent text divergence) because the
  future-clock check was skipped for root types. It now defers and retries once
  the missing client arrives, matching Yjs `getMissing`.
- **A document no longer fails to decode its own full-state encode.** When a
  lower-clientID peer wrote into a higher-clientID peer's nested type (e.g. an
  XML attribute), the child's parent-by-ID reference decoded before its parent
  and hard-failed `ApplyUpdate` (breaking persistence reload and initial sync).
  Such references are now deferred and resolved once the container integrates,
  mirroring Yjs `pendingStructs`.
- **`RelativePosition` is now wire-compatible with Yjs.** The encoding used the
  wrong type tags (item/tname were `1`/`2` instead of Yjs's `0`/`1`), so every
  shared cursor exchanged with a JS peer mis-decoded or crashed lib0. Tags now
  match Yjs (`0`=item, `1`=tname, `2`=type), the type-anchored variant
  round-trips, and `assoc` is optional on decode. Verified by encoding in Go and
  resolving in `yjs@13.6.30`.
- **`Snapshot` encoding is now wire-compatible with Yjs.** ygo wrote the state
  vector first with per-block length prefixes; Yjs writes the delete set first,
  then the state vector, with none. The layout now matches `Y.encodeSnapshot` /
  `Y.decodeSnapshot`.

Found by an internal architecture review; each is covered by a new
order-independence / convergence regression test (`crdt/convergence_p0_test.go`),
verified against `yjs@13.6.30`.

## [1.23.0] — 2026-06-09

### Added

- **`persistence/sqlite` — pure-Go SQLite `VersionedPersistence` backend** (#98).
  CGo-free (`modernc.org/sqlite`), WAL-mode, with crash-safe two-phase prune and
  full `RunConformance` coverage. Drop-in durable store: `sqlite.Open("data.db")`.
- **`cmd/ygo-server` — ready-to-run WebSocket collaboration server** (#100).
  Flags for address, allowed origins, connection/room limits, max message size,
  optional Redis cluster relay (`-redis`), and SQLite persistence (`-store`),
  with graceful shutdown.

## [1.22.0] — 2026-06-06

Yjs wire-format conformance. Fixes a cluster of cross-language interop bugs in
which ygo decoded — and encoded — certain YMap entries and content types in a
way that round-tripped ygo↔ygo but diverged from genuine `yjs` bytes. Found by
diffing ygo's wire codec against the canonical Yjs source and reproducing each
with genuine `yjs@13.6.30` bytes; verified in **both** directions (ygo decodes
real Yjs output; real Yjs decodes ygo output).

> Released on top of v1.21.0 (`cluster/redis`). The two are independent —
> v1.22.0 touches only `crdt`.

### Fixed

- **Duplicate map keys (last-write-wins) corrupted updates** (#YMap-wire).
  Setting the same key more than once — i.e. overwriting any value, the most
  common map operation — produces a second item that carries an *origin* and so
  no `parentSub` on the wire (Yjs sets the BIT6 "has key" flag but writes no
  string in that case). ygo's decoder read a `parentSub` string on the BIT6
  flag regardless of origin, consuming content bytes and misaligning the stream:
  - **V1**: aborted with `unknown Any tag` / `unexpected end of input` and
    **rejected the whole update** (total data loss).
  - **V2**: silently dropped the overwritten key.
  The decoder now reads `parentSub` only when no origin is present, and inherits
  the key from the origin/left item during integration (first-pass decode *and*
  the within-update pending retry) so the item lands in the parent's key map.
  The encoder is fixed symmetrically: it writes the `parentSub` string only in
  the no-origin case, matching Yjs `Item.write`.
- **Empty-string map keys were dropped** (#YMap-wire). `m.Set("", v)` is valid
  in Yjs but ygo used `""` to mean "no key" (a sequence element). `ParentSub`
  is now `*string` (`nil` = sequence element, `&""` = genuine empty key), so
  empty-keyed entries survive encode/decode in both wire versions.

A follow-on source-level diff of the whole wire encode/decode surface against
the canonical Yjs reference (the same method used to find the YMap bugs) turned
up three more cross-library breaks, all reproduced with genuine `yjs@13.6.30`
bytes and fixed:

- **`YText` embeds didn't interop** (#wire-conformance). Yjs's `writeJSON`
  differs by wire version — V1 writes a JSON-text varstring, V2 writes a
  structured `writeAny`. ygo used `WriteAny` for both, so a Yjs **V1** embed
  (`InsertEmbed`) failed to decode (`unknown Any tag`) and ygo-encoded V1
  embeds were unreadable by Yjs. V1 now uses JSON text (V2 was already correct).
- **Subdocument (`ContentDoc`) `opts` field** (#wire-conformance). Yjs writes
  `guid` then `writeAny(opts)` (always an object). ygo's V1 omitted `opts`
  entirely (decode desynced the struct stream); its V2 wrote `null`, which
  makes genuine Yjs crash on `opts.shouldLoad`. V1 now reads/writes `opts`; V2
  writes `{}`.
- **`YXmlHook` (typeRef 5) desynced the V1 decoder** (#wire-conformance). ygo
  has no hook type, but Yjs writes a `hookName` string after the ref; the V1
  decoder left it unconsumed, corrupting the rest of the update. It now consumes
  the name and degrades to a placeholder (as the V2 decoder already did).
- **Splitting `YText` inside a surrogate pair diverged from Yjs**
  (#wire-conformance). When an index/length lands in the middle of a
  supplementary character (e.g. an emoji, which occupies 2 UTF-16 code units),
  Yjs slices the surrogate pair and replaces each lone half with U+FFFD
  (`"a😀c"`, insert `"X"` @2 → `"a�X�c"`). ygo instead rounded the boundary
  forward to the next whole rune, producing different content and item-clock
  boundaries than a JS peer. A shared `splitUTF16` helper now emits U+FFFD on
  both halves for the split and both encoder tail-slice paths (V1 + V2),
  matching Yjs (verified against `yjs@13.6.30`). Clean (between-character) splits
  are unchanged. Reachable only by indices interior to a surrogate pair, which
  conformant editors never emit — but now exact for fuzzers and hand-built indices.

The audit confirmed **no** divergence in the V1 struct header/framing, info-byte
layout, GC/Skip structs, delete-set body, content ref numbers,
String/Binary/Deleted/Format content, the shared-type ref table (0–6), or the
V2 multi-stream RLE format. Intentionally left as-is (decode-tolerant /
non-issues): ascending-vs-descending client ordering, the `ContentMove` (tag
11) ygo extension, the large-integer float32-vs-float64 `Any` tag (numerically
lossless), and the legacy `ContentJSON` (ref 2) per-value format that modern
Yjs never emits.

### Tests

- `crdt/testdata/ymap_yjs_fixtures.json` — 10 YMap scenarios captured from
  `yjs@13.6.30`, decoded as genuine reference bytes (JS→Go) with ygo→ygo
  re-encode stability checks (30 subtests).
- Go→JS interop (`testutil/verify_go_fixtures.js`) gains `ymap_lww` and
  `ymap_empty_key` fixtures, proving ygo's encoder output decodes correctly in
  real Yjs.
- Two `TestYjsCompat_GCdYMapOrigin` fixtures that had hand-crafted
  *non-conformant* bytes (a `parentSub` string written next to an origin —
  which real Yjs never emits) were rewritten to conformant byte shapes.

### ⚠️ Wire-format / persisted-data note (no code change required)

The public API is unchanged — no recompile or code change is needed. However,
the on-wire encoding of overwritten and empty-keyed map entries changed to match
Yjs. **V1/V2 snapshots persisted by ygo ≤ v1.20.0 that contain an overwritten or
empty map key will not decode correctly on this version.** Live-sync deployments
(peers upgrade together) are unaffected; only stored snapshots with those
specific patterns are. Such data was never readable by real Yjs anyway. If you
have affected snapshots, re-encode them once from a running ≤ v1.20.0 instance
(or simply re-sync). No opt-in legacy decoder is shipped given ygo's small
install base; one can be added later if needed.

## [1.21.0] — 2026-06-06

Production-ready Redis transport for the `cluster.Relay` abstraction shipped in v1.20.0. With this release a multi-process ygo deployment behind a load balancer can share one logical document per room via Redis pub/sub — the canonical Hocuspocus `extension-redis` / y-hub topology, in pure Go.

### Added

- **`cluster/redis` subpackage — Redis-backed `cluster.Relay`** (#62).
  - `redis.New(client *goredis.Client, redis.Config)` returns a relay that satisfies the `cluster.Relay` contract.
  - Per-room pub/sub: `RoomActivated` SUBSCRIBES, `RoomDeactivated` UNSUBSCRIBES — a node only receives traffic for rooms it actually hosts. Calls are reference-counted at the relay layer.
  - **Wire format**: `VarBytes(nodeID) + VarUint(kind) + VarString(room) + VarBytes(data)`. The nodeID is a per-relay 16-byte identifier used to suppress self-delivery (Redis pub/sub mirrors every publish back to the publisher's own subscription; the subscriber drops payloads whose nodeID matches its own). Origin is observer-local and intentionally never serialised, per the `cluster.Relay` package contract.
  - Bounded back-pressure: a configurable `OutboundBuffer` (default 256) decouples `Publish` from the actual Redis `PUBLISH` RPC so the CRDT transaction path never blocks on the network round trip. Publish surfaces a clean `ErrRelayClosed` if the bound start context is cancelled (e.g. `Server.Shutdown`), never hangs.
  - Configurable inbound channel size (`Config.ChannelSize`, default 1024) — go-redis silently drops messages when its inbound channel fills; for CRDT updates this would manifest as silent inter-node divergence, so size for the busiest expected room.
  - Single dispatcher goroutine pattern; subscriber + publisher goroutines exit cleanly on `Close`. Lifecycle (Start/Close) and room-membership (RoomActivated/RoomDeactivated) ops are serialised under one mutex so concurrent calls can never reorder the underlying Redis SUBSCRIBE/UNSUBSCRIBE RPCs.
  - **Delivery contract: fire-and-forget** — Redis pub/sub is at-most-once; a node that subscribes *after* a publish does not receive that publish. The intended deployment pattern pairs the relay with `VersionedPersistence` for catch-up state. Documented explicitly in `docs/CLUSTERING.md`.
  - Echo prevention remains entirely on the provider side (the sentinel pointer-identity guard in `provider/websocket/cluster.go`) — the Redis adapter additionally drops self-deliveries at the transport, so the local node never pays the decode + Inject + observer round trip for its own writes.
  - **Test coverage**: 20+ unit and integration tests against `miniredis` (no docker dependency in CI), exercising nil-client / nil-sink / start-after-close / sink-mismatch error contracts, idempotent Close, cross-node round-trip for both `KindSync` and `KindAwareness`, self-delivery suppression, per-room subscription isolation, RoomDeactivated stops delivery, reference-counted room activation, wire-format encode/decode round-trip with truncated-input safety, deterministic `Publish` back-pressure under buffer-full + ctx-deadline + done-close + startCtx-cancel arms, concurrent-publisher stress, concurrent Activate/Deactivate convergence, and Start/Close/Publish lifecycle stress.
  - **Two-server integration tests** (the issue's acceptance criterion): peer-A connected to `srvA` and peer-B connected to `srvB`, both servers sharing one Redis. Edits on A propagate to B (and vice versa) for both document sync and awareness.

### Dependencies

- `github.com/redis/go-redis/v9` — first-party Redis client.
- `github.com/alicebob/miniredis/v2` (test-only) — in-process Redis for `cluster/redis` tests so CI doesn't need a docker side-car.

### Documentation

- `docs/CLUSTERING.md` gains a dedicated "Redis adapter" section covering setup, config, the fire-and-forget delivery contract, the catch-up-via-persistence pattern for late joiners, and what is intentionally NOT in this adapter (distributed locking / writer election, Redis Streams).

### What's not in this release (tracked separately)

- **Redlock / distributed writer election** for persistence write coordination. Belongs in the persistence layer, not the relay.
- **Redis Streams** as an at-least-once alternative to pub/sub. Worth its own design pass given the consumer-group + last-read-id model is a meaningful architectural shift.
- **Redis cluster mode** (multi-shard pub/sub). go-redis supports it but pub/sub semantics differ; this adapter targets single-node / Sentinel deployments.

## [1.20.0] — 2026-06-01

Horizontal-scale release. Adds two independent building blocks for running ygo
across multiple processes: a **cluster relay** that mirrors document updates
*and* awareness between server nodes, and a **versioned persistence** layer with
history, snapshots, and crash-safe pruning on top of the existing
`PersistenceAdapter` primitive. Both ship with reference implementations and are
purely additive — no breaking changes.

### Added

- **`cluster` package — cross-node relay**. A first-class abstraction for
  sharing one logical document across multiple `websocket.Server` instances,
  carrying **both CRDT document updates and awareness (presence)** — superseding
  the doc-sample clustered-adapter pattern that relayed documents only and
  punted on awareness.
  - `cluster.Relay` interface (`Publish`, `Start`, `RoomActivated`,
    `RoomDeactivated`, `Close`) and `cluster.Sink` interface (`Inject`, `Rooms`,
    `GetAwareness`, `GetDoc`). `*websocket.Server` satisfies `cluster.Sink`
    directly (compile-time asserted).
  - `cluster.Outbound` / `cluster.Inbound` events tagged `KindSync` /
    `KindAwareness`.
  - `cluster.MemRelay` — channel-backed in-process reference implementation
    (`NewMemRelay`, `WithBufferSize`), ideal for tests and single-process
    multi-server simulations.
  - **`(*websocket.Server).AttachRelay(cluster.Relay) error`** — wires
    `doc.OnUpdate` + `awareness.OnChange` per room to `Publish` local changes,
    and injects remote changes via `Inject` (sync → `ApplyUpdateV1` +
    `BroadcastUpdate`; awareness → `ApplyUpdate` + peer fan-out). Started with a
    context cancelled on `Server.Shutdown`, which also closes the relay.
  - **Echo guard**: relay-injected changes are applied with a process-local
    origin sentinel; the per-room observers drop sentinel-origin changes by
    pointer identity (the same trick `Server.Apply` uses), so a change crosses
    the cluster exactly once and never loops. The sentinel never crosses the
    wire.
  - New `Server` accessors backing the `Sink` contract:
    **`GetAwareness(room) (*awareness.Awareness, bool)`** and
    **`Rooms() []string`** (both thread-safe over the room map).
  - See [docs/CLUSTERING.md](docs/CLUSTERING.md).

- **`persistence` package — versioned persistence**. An append-only,
  versioned store keyed by room, layered on the low-level `PersistenceAdapter`
  primitive.
  - `persistence.VersionedPersistence` interface: `Load`, `AppendUpdate`,
    `ListVersions` (newest-first, non-cumulative), `GetUpdate`, `MaterializeAt`
    (point-in-time rebuild via `MergeUpdatesV1`), `CaptureSnapshot` /
    `RestoreSnapshot` (named V1 head blobs), `PruneAfter`, `Compact`, `Delete`.
    Standardised on lib0 **V1** internally.
  - **Crash-safe `PruneAfter`** (snapshot-before-delete): writes a checkpoint
    (`target` ceiling + rolled-back head) *before* deleting newer updates, and
    clamps every read to the checkpoint — a crash mid-prune can never resurrect
    a "future" version on reopen.
  - Reference implementations: `NewMemoryPersistence()` (in-process) and
    `NewFilePersistence(dir)` (directory-backed, atomic temp+rename writes,
    `Reopen()` restart modelling).
  - **Exported conformance suite** `persistence.RunConformance(t, factory)` so
    external adapters (e.g. a GCS store) verify themselves with one call. Covers
    append/list/get, materialise, prune (incl. the **mid-prune crash**
    regression), compact, and snapshot round-trip. Optional
    `CrashInjector` / `Reopener` interfaces unlock the crash-safety subtest;
    both reference impls implement them.
  - **`persistence.LegacyAdapter`** (`NewLegacyAdapter` /
    `NewLegacyAdapterContext`) maps `Load`/`AppendUpdate` onto the provider's
    `LoadDoc`/`StoreUpdate` (and the optional `StoreUpdateContext`), so a
    `VersionedPersistence` plugs straight into
    `websocket.NewServerWithPersistence` — every committed transaction becomes
    one version.
  - See [docs/PERSISTENCE.md](docs/PERSISTENCE.md#versioned-persistence-the-persistence-package).

### Documentation

- New [docs/CLUSTERING.md](docs/CLUSTERING.md) documenting the relay, `MemRelay`,
  `AttachRelay`, the origin-sentinel echo guard, and implementing a custom
  broker-backed `Relay`.
- [docs/PERSISTENCE.md](docs/PERSISTENCE.md) gains a versioned-persistence
  section and now frames `PersistenceAdapter` as the low-level primitive the
  versioned layer builds on; the multi-node section cross-links to the relay for
  cluster-wide awareness.

## [1.19.0] — 2026-05-28

Second Hocuspocus-compatibility release. Adds the application-level extension points that production deployments need on top of v1.18.0's wire-protocol message types: per-room lifecycle hooks on the WebSocket server, and a new optional `provider/webhook` subpackage for forwarding events to external HTTP endpoints.

### Added

- **`provider/websocket` lifecycle hooks** (#60). Four new optional hook fields on `Server`:
  - `OnLoadDocument func(ctx context.Context, room string, doc *crdt.Doc) error` — fires once per room after the persistence adapter has bootstrapped the doc, before any peer interacts. Returning a non-nil error fails room creation and propagates to the caller. **Runs while the server room-map lock is held**, so implementations must return promptly; defer heavy I/O to a goroutine if needed. This mirrors `PersistenceAdapter.LoadDoc` which also runs under the same lock.
  - `OnUnloadDocument func(ctx context.Context, room string)` — fires when a room is evicted from the server map (last-peer-leaves or `CloseRoom`). Runs after all server locks are released; safe to block on I/O.
  - `OnFirstPeer func(ctx context.Context, room string)` — fires on the 0→1 peer transition; useful for warm-up tasks. Runs after locks released. `ctx` is the WebSocket request context.
  - `OnLastPeer func(ctx context.Context, room string)` — fires on the 1→0 peer transition; useful for cool-down tasks. Runs after locks released. Fires before `OnUnloadDocument` when both apply.

  All four hooks are panic-safe: a `recover()` wraps each invocation and logs the panic + stack at `Error` level via the server logger — a misbehaving hook can no longer crash the connection-handling or disposal goroutine.

- **`provider/webhook` subpackage** (#61). New optional package that POSTs ygo events to a configurable HTTP endpoint:
  - `webhook.Config` with `URL`, `Secret`, `Debounce`, `MaxRetries`, `BackoffBase`, `MaxBackoff`, `MaxBodyBytes`, `MaxConcurrentDeliveries`, `HTTPClient`, `Logger`.
  - `webhook.New` / `webhook.Webhook.Enqueue` / `webhook.Webhook.Close`.
  - **`webhook.AttachTo(srv, wh) func()`** convenience that wires every relevant `Server` hook (`OnLoadDocument` → `EventLoad` + per-doc `OnUpdate` → `EventUpdate`; `OnUnloadDocument` → `EventUnload`; `OnFirstPeer` → `EventConnect`; `OnLastPeer` → `EventDisconnect`) in a single call. Returns an idempotent detach func that restores the previous hook values. Composes with any hooks the caller has already set.
  - HMAC-SHA256 request signing on every body, emitted as `X-YGo-Signature-256: sha256=<hex>`. `webhook.VerifySignature` for receivers; constant-time comparison.
  - Debounce / coalescing window (default 1s, capped at 10s) — rapid same-`(Room, Type)` events collapse into a single POST. Different event types for the same room never collapse into each other.
  - Retry with exponential backoff (default 5 attempts, 250ms base, **capped at `MaxBackoff` (default 30s)**) on transport errors and 5xx responses. **±20% jitter** added to each retry sleep to defeat thundering-herd retry alignment when many concurrent webhooks fail against the same receiver. 4xx drops immediately.
  - **Bounded delivery concurrency** via `MaxConcurrentDeliveries` (default 8) — a slow / dead receiver no longer accumulates unbounded delivery goroutines under burst load.
  - **Single dispatcher goroutine** owns the debounce timer (replaces the previous `time.AfterFunc` + `Timer.Reset` pattern that allowed a queued firing to escape `Close`). Both `Close` and the dispatcher cooperate on a single `closed` channel for clean teardown.
  - `webhook.Event` shape with type / room / update bytes (base64 on the wire) / timestamp.
  - `webhook.Close` drains pending events before returning; events enqueued after Close are silently dropped.

### Internal

- `Server.getOrCreateRoom` now takes a `context.Context` so `OnLoadDocument` receives a request-scoped ctx. Internal API change; no public callers affected.

## [1.18.0] — 2026-05-28

First Hocuspocus compatibility release. `provider/websocket` now accepts the seven additional message types Hocuspocus extends y-protocols with, so Hocuspocus-aware clients (Tiptap stateless extensions, custom liveness pings, application close signals) no longer have their frames silently dropped.

### Added

- **Hocuspocus message types 4-10 in `provider/websocket`** (#55):
  - **`SyncReply`** (tag 4) — applied to the local doc and broadcast to other peers, but never echoed back to the sender (breaks the SyncStep1 ping-pong loop on noisy links).
  - **`Stateless`** (tag 5) — surfaced to the application via the new `Server.OnStateless` hook with `IsBroadcast: false`. Not broadcast to other peers.
  - **`BroadcastStateless`** (tag 6) — fanned out to all other peers in the room as plain `Stateless` (tag 5) frames; `OnStateless` fires on the server with `IsBroadcast: true`.
  - **`CLOSE`** (tag 7) — closes the underlying WebSocket connection; logs the optional reason if present.
  - **`SyncStatus`** (tag 8) — server→client ack; silently consumed if a client sends it.
  - **`Ping`** (tag 9) — replied to with a single-byte `Pong` (tag 10) frame.
  - **`Pong`** (tag 10) — silently consumed.

- **`Server.OnStateless StatelessHook`** and **`StatelessInfo` struct** — new public types in `provider/websocket`. The hook is invoked on the peer's read goroutine after any broadcast fan-out has already happened; long-running work should be dispatched to a separate goroutine.

### Framing limitation

Hocuspocus's full client framing prepends a `VarString(docName)` to every frame so a single connection can multiplex multiple documents. ygo's framing remains the y-websocket layout (tag + payload), one document per WebSocket. This release adds the Hocuspocus message **types** on the existing y-websocket framing — so Hocuspocus-aware **handlers** can be used by clients that speak y-websocket, but Hocuspocus's multi-doc multiplex is a separate architectural change not in scope here.

### Tests

- 7 new integration tests in `provider/websocket/hocuspocus_test.go` exercise each new tag end-to-end (real WebSocket peers via `httptest`): `SyncReply` apply+broadcast+no-echo, `Stateless` hook fires + no broadcast, `BroadcastStateless` fan-out as tag 5 + hook fires with `IsBroadcast: true`, `Ping` → `Pong`, `Pong` silently consumed, `CLOSE` closes the connection, `SyncStatus` silently consumed.

## [1.17.0] — 2026-05-27

Wire-framing performance pass. Focused on the encoder allocation churn on the WebSocket send path and the redundant copies on the awareness JSON decode path. No public API breaks; one new helper and one decoder-method rename.

### Added

- **`encoding.GetEncoder` / `encoding.PutEncoder` / `encoding.EncodeBytes`** (#52). A package-level `sync.Pool` for `*Encoder`. `EncodeBytes(fn)` is the recommended wrapper for wire-framing call sites: it gets an encoder from the pool, runs `fn`, copies the resulting bytes into an independent allocation, and returns the encoder to the pool. The returned slice is safe to hand to write channels or other long-lived consumers.

- **`encoding.Decoder.RemainingBytesCopy`** (#53 A). Returns an independently-allocated copy of the unread buffer portion — the previous behaviour of `RemainingBytes`. Use when callers need to retain the bytes across decoder buffer mutations.

### Performance

- **`Decoder.RemainingBytes` is now zero-copy** (#53 A). Returns a sub-slice of the underlying buffer instead of allocating a fresh copy. The documented contract is now: callers must treat the result as read-only and copy if they need a slice with an independent lifetime. The only non-test caller in this repo (`provider/websocket/peer.go:47`) hands the bytes straight to `ApplySyncMessage` and `broadcastSync`, both of which only read or copy.

- **`Awareness.ApplyUpdate` zero-copy JSON decode** (#53 B). The per-entry JSON payload is now held as `[]byte` end-to-end (decoded via `ReadVarBytes`, which already returns a sub-slice of the decoder buffer) and passed directly to `json.Unmarshal`. Pre-fix, the bytes were converted to `string` by `ReadVarString` (one copy) and back to `[]byte` by `json.Unmarshal([]byte(s), ...)` (a second copy). On `BenchmarkApplyUpdate_Many` (100 entries): **-15.97% allocs/op (626 → 526), -9.93% sec/op on `_Single`**.

- **WebSocket send/broadcast paths use the pooled encoder** (#52). All six `encoding.NewEncoder()` call sites in `provider/websocket/peer.go` (`sendSync`, `sendAwareness`, `broadcastSync`, `broadcastAwareness`, `broadcastAwarenessFromRoom`, `encodeAwarenessRemoval`) now go through `EncodeBytes`. `crdt/update.go`'s `encodeV1Locked` and `EncodeStateVectorV1` also switched. The pool keeps the underlying buffer warm across calls, eliminating the growth allocations that occurred on each `WriteVarUint`/`WriteRaw` past the 64-byte initial capacity.

Benchstat n=5 (awareness package geomean): **-7.97% sec/op, -3.58% allocs/op**. Encoding package geomean: -1.81% sec/op, neutral allocs.

### Internal refactor

- `awareness.checkJSONDepth` signature changed from `string` to `[]byte` so it can scan the decoder sub-slice without an intermediate string conversion. Private — no external impact.

## [1.16.0] — 2026-05-26

First post-audit release. Focused exclusively on `crdt/` internal performance — no public API changes.

### Performance

- **`YText.Delete` O(N²) → O(N) for sequential head-deletes** (#86). Two complementary fixes drive the win, both inspired by a cross-reference comparison against Yjs JS and yrs:
  1. **`hasFormatting` gating** (mirrors Yjs's `_hasFormatting` flag). `abstractType` now flips a `hasFormatting` bit the first time a `ContentFormat` item is integrated. `YText.Delete` skips the `cleanupDanglingFormatsInRegion` walk entirely on YText types that have never had `Format()` called — the dominant cost on plain-text head-delete workloads.
  2. **`firstLiveCache` extended to `deleteRange`**. `abstractType` memoises the first live (non-deleted) item from `t.start`; both `deleteRange` and `cleanupDanglingFormatsInRegion` now resume from that pointer instead of re-walking accumulated leading tombstones on every call. The cache advances lazily (tombstoning is monotonic) and is invalidated only when a new item is integrated as the new `t.start`.

  Benchstat n=5 on `BenchmarkYText_Delete`: **-46.77% (2.87ms → 1.53ms per 1000-char delete loop)**. Geomean across the hot-path suite: **-8.09% sec/op**, **0.00% B/op**, **0.00% allocs/op**.

- **`Transaction.changed` pre-sized to 4** (#54 A). Most transactions touch 1-3 types; the zero-hint allocation forced immediate rehashing on the first append.

Two follow-ups from #54 were measured and reverted because they net-regressed other benchmarks:
- Pre-sizing `Transaction.newItems` added one allocation per transaction even when no `ContentString` was inserted, hurting array/map-only workloads more than it helped text.
- Reusing the YATA conflict-scan maps via `clear()` slowed `TwoPeerConvergence` (small maps make `clear()` walk slower than a fresh allocation). Conflict-scan map pooling remains a candidate for a future PR once the cost model justifies it.

### Internal refactor

- `abstractType` gains `firstLiveCache *Item` and `hasFormatting bool`, plus helpers `firstLiveFromStart` and `invalidateFirstLiveCache`. All private — no public API surface change.
- `item.integrate` flips `Parent.hasFormatting = true` whenever the integrated item carries a `ContentFormat`, matching Yjs's `_hasFormatting` once-true-always-true semantics.

### Why not a full Yjs structural port

A cross-reference comparison against Yjs JS revealed that the Yjs `cleanupContextlessFormattingGap` model has different cleanup semantics — it only removes duplicate-key markers in a contiguous gap, not orphan opener/closer pairs whose effect zone has no live content. ygo's existing `cleanupDanglingFormatsInRegion` is intentionally more aggressive and is what closes #71 vector A4. We kept ygo's richer cleanup logic and adopted only Yjs's `_hasFormatting` gating + the `firstLiveCache` optimisation, which together give the YText_Delete win without weakening cleanup semantics.

## [1.15.0] — 2026-05-26

Closes the cross-reference audit (issues #71-#79). Final correctness-focused minor release of the audit cycle.

### Added

- **`YMapEvent.Keys`** (#74 vector D2, MEDIUM). New `map[string]KeyChange` field on `YMapEvent` surfaces per-key change actions (`KeyAdded` / `KeyUpdated` / `KeyDeleted`) plus `OldValue` for updates and deletes. The legacy `KeysChanged` set is still populated for backwards compatibility, but new code should prefer `Keys` for richer event metadata. Mirrors Yjs JS's `YMapEvent.keys`.

- **`YArrayEvent.Delta`** (#74 vector D1, MEDIUM). New `[]Delta` field on `YArrayEvent` carries Quill-style insert / retain / delete operations with values, matching the existing `YTextEvent.Delta` shape. Trailing retains are elided per Quill convention. Pre-fix, array observers received only the `Target` and `Txn` and had to recompute the diff themselves.

### Fixed

- **Auto-GC at transaction commit** (#78 vector H1, MEDIUM). When `WithGC(true)` (the default), the content of items tombstoned during a transaction is now replaced with a length-only `ContentDeleted` placeholder at commit time, rather than waiting for a manual `RunGC` call. Long-running collaborative sessions no longer retain full content for items that have been deleted and will never be observable again. The replacement happens *after* the observer-delta computation, so subscribers still see the original content in the Delete delta. Auto-GC is suppressed while an `UndoManager` is attached so undo / redo can still restore deleted items by flipping the `Deleted` flag.

- **Transient-split re-merge at transaction commit** (#78 vector H2, MEDIUM). When `splitItem` produces a right half and no item is integrated between the two halves before the transaction commits, the halves are reunited. This prevents linked-list fragmentation in long edit sessions where item boundaries get split (e.g. during partial deletions or `ContentMove` resolution) but no foreign insertion ever needed the boundary. Mirrors Yjs JS's `_mergeStructs` / `tryToMergeWithLeft`.

### Internal refactor

- `Transaction` gains a `mergeStructs []*Item` field (private) that `splitItem` appends to and `tryMergeWithLefts` walks at commit. Adds one slice header per transaction; allocation is amortised across splits.
- `Doc` gains a private `undoManagerCount` field, incremented by `NewUndoManager` and decremented by `UndoManager.Destroy`. Used to gate transaction-commit auto-GC.

## [1.14.0] — 2026-05-25

### Fixed

- **`YArray.ToSlice` / `YArray.ToJSON` / `YMap.Entries` / `YMap.ToJSON` recursively unwrap nested shared types** (#75, HIGH). Pre-fix, items wrapping a nested `*YArray`, `*YMap`, `*YText`, or `*YXml*` via `ContentType` were silently dropped from the output — `json.Marshal` of a YArray containing a nested YMap produced an array with the nested map missing entirely. Now: nested YArray → `[]any`, nested YMap → `map[string]any`, nested YText → `string`, nested YXml* → XML string serialisation. Arbitrarily-deep nesting (array → map → array → …) recurses cleanly. Matches Yjs JS's `toJSON` convention.

- **`YTextEvent.Delta` emits insert/delete/retain ops for `ContentEmbed` and `ContentType` items** (#74 vector D3, MEDIUM). Pre-fix, `computeDelta` only handled `ContentString` and `ContentFormat`, so observers received delta events that silently omitted embeds (images, formulas, custom inline objects). Now: embed inserts surface as `Delta{Op: Insert, Insert: embedValue}`, embed deletes as `Delta{Op: Delete, Delete: 1}`, and retains across embeds advance by 1 (matching Yjs's UTF-16 length convention).

### Internal refactor

- Factored `toSliceLocked` / `entriesLocked` / `toStringLocked` helpers in YArray / YMap / YText so the recursive `toJSONValue` (used by #75) can traverse nested types from within a held doc lock without re-entering. No public API change.

### Documentation

- **README refresh.** Bumped the version reference from v1.7.0 to v1.14.0 (five months stale). Extended the post-v1.0 hardening section through v1.14.0: security hardening (v1.8.x), lib0 wire-format parity (v1.8.0/v1.10.0), cross-reference audit (v1.9.0–v1.14.0), sync read-loop resilience (v1.9.0), awareness heartbeat (v1.11.0). Added a callout for the `gaps` label tracking the audit work.

## [1.13.0] — 2026-05-21

### Fixed

- **`YText.Insert` with `currentAttributes` diff** (#71 vectors A2 + A3, HIGH). Closes #71 entirely. Companion to v1.12.0's A1 + A4 fixes.
  - **A2 — inheritance**: when caller passes `nil`/empty attrs, the new text inherits whatever `ContentFormat` markers are in effect at the cursor. `Insert` now computes `currentAttributes` by walking from `txt.start` to the insertion anchor, then uses it to decide whether any new markers are needed (none, in the inheritance case).
  - **A3 — no rightward bleed**: when caller passes explicit attrs, a diff against `currentAttributes` drives marker emission: opening markers for keys that need to change, and negating closing markers after the text to revert to the pre-insert state. Pre-fix, only openers were emitted, so formatting bled rightward through subsequent retained text. Matches Yjs JS `insertText` byte-for-byte.
  - **Incidental fix**: the closer's `Origin` was being set to the first clock of the wrapped text item, not the last. On a fresh peer applying the update via `ApplyUpdateV1`, YATA integration placed the closer mid-text instead of after the full text. Now uses `item.ID.Clock + item.Content.Len() - 1`.

## [1.12.0] — 2026-05-20

### Added

- **`YText.InsertEmbed(txn, index, embed, attrs)`** (#76, HIGH): public API for inserting embedded objects (images, formulas, videos, any inline non-text payload) into the rich-text stream. Each embed counts as one UTF-16 code unit in document length, matching Yjs JS. Optional `attrs` argument wraps the embed in opening + closing ContentFormat markers so attributes apply only to the embed itself, not to subsequent content. The wire format (`ContentEmbed`, tag 5) already supported embeds — this closes the missing public-API gap.
- **`ToDelta` now emits embeds** as their own Delta entries with the embed value carried in `Insert` (rather than a string). Pre-fix, `ContentEmbed` items in the linked list were silently dropped from `ToDelta` output.

### Fixed

- **`YText.Format` cleans up overlapping same-key markers in the target range** (#71 vector A1, HIGH): pre-fix, every call to `Format` inserted opening + closing markers without checking for existing markers in the range. Repeated formatting toggles (bold on/off, applied multiple times to the same range) left dead pairs in the linked list that accumulated without bound. `Format` now walks the range and tombstones any pre-existing `ContentFormat` items whose key is being set or cleared before inserting the new markers. Matches Yjs JS `YText.formatText`.

- **`YText.Delete` cleans up dangling format markers** (#71 vector A4, MEDIUM): after deleting a range, `ContentFormat` markers whose effect zone now contains no live countable content are tombstoned. Two redundancy categories handled: openers with no live content in scope (until the next same-key marker), and closers with no live opener for the same key preceding them. Matches Yjs JS `cleanupFormattingGap`. **Perf note:** the cleanup adds a bounded local walk after each `Delete` call — `BenchmarkYText_Delete` (1000 single-char deletes from position 0) shows a ~53% increase from 1.55µs to 2.39µs per delete, all within sub-µs absolute latency. Tracked for future optimisation; correctness takes priority.

- **`computeDelta` correctly handles markers deleted in the current transaction** (incidental fix surfaced by #71/A1): a pre-existing format marker tombstoned during the transaction updated `oldAttrs` mid-walk, producing a phantom attribute diff on the preceding retain. `flushRetain` is now called before the `oldAttrs` update so the diff is computed against the correct pre-transaction state.

### Deferred to follow-up

- **YText.Insert with attribute inheritance / negation** (#71 vectors A2 + A3): the structural rewrite of `Insert` to compute `currentAttributes` at the cursor and diff against caller-supplied attrs is scoped to a separate PR (#71 stays open with a follow-up note).

## [1.11.1] — 2026-05-20

### Fixed

- **`crdt`: `Item.delete` now cascades into `ContentType` children (#72 vector B1, HIGH)**. Deleting a container item (e.g. a `YArray` entry holding a nested `YMap`) previously tombstoned only the outer item; the nested children stayed live in the store and the delete-set on the wire omitted their clocks. Peers that held the same nested type saw inconsistent state — inner items appeared live after the outer container was deleted. `Item.delete` now walks `ContentType.Type` head-to-tail and recursively tombstones each child, matching Yjs JS `Item.delete` and yrs `Block::delete`. Cascade depth is unbounded (arbitrarily-nested structures fully clean up).

- **`crdt`: `DeleteSet.applyToPartial` splits items at range boundaries before tombstoning (#72 vector B2, HIGH)**. A delete-set entry that only partially overlapped a locally-squashed run previously tombstoned the entire item, wiping content outside the declared range. Cross-peer trigger: one side squashes runs of text the sender saw as multiple items, then receives a partial-range delete-set entry from the sender. `applyToPartial` now calls `getItemCleanStart` at both range boundaries so each affected item lies entirely inside `[r.Clock, r.Clock+r.Len)` before being deleted, matching Yjs JS `iterateDeletedStructs` and yrs `Update::integrate`.

## [1.11.0] — 2026-05-20

### Added

- **`Awareness.Heartbeat()`** (#73 vector C5): re-emits the local client's current state with an incremented clock so peers learn we're still alive even when the state hasn't changed. Designed to pair with `StartAutoExpiry` on the peer side — they expire clients that go quiet; we keep ourselves visible by heartbeating periodically. Observers are not fired (state itself didn't change, only the clock advanced). Matches Yjs JS's constructor interval which re-emits local state every `outdatedTimeout/2`.

### Fixed

- **Awareness: remote peers can no longer wipe local state (#73 vector C1, HIGH)**. A remote `(self.clientID, ?, "null")` entry previously cleared the local awareness state — meaning any peer could deauthenticate any other peer by broadcasting a null for their clientID. `ApplyUpdate` now detects this case, bumps the local clock past the incoming, and re-emits the current local state so peers learn the new clock. Matches yrs `apply_update_internal` (`awareness.rs:414-419`) and Yjs JS `applyAwarenessUpdate`.

- **Awareness: equal-clock null removals are honored for active clients (#73 vector C2, HIGH)**. The strict `e.clock <= current.Clock` gate dropped legitimate "client X has gone offline at the clock you already know" messages, leaving phantom presence indicators. The gate now uses `e.clock < current.Clock` for the stale-drop path, and additionally accepts `e.clock == current.Clock` when the entry is null AND the client is currently active. Strictly-older clocks and equal-clock non-null updates are still dropped (no new information).

- **Awareness: local clock now reconciles with remote echoes (#73 vector C3, MEDIUM)**. `SetLocalState` previously did a plain `a.clock++`, which could regress if a remote peer had echoed our clientID at a higher clock (e.g. another browser tab also acting as this clientID). It now does `a.clock = max(a.clock, states[a.clientID].Clock) + 1` so the emitted clock is always greater than anything peers have already observed for us.

- **Awareness: `RemoveExpired` exempts the local client (#73 vector C4, MEDIUM)**. Previously the sweep walked every entry in `meta`, including our own — meaning the local client could self-expire in a quiet room. Now skipped. Matches y-protocols / yrs: the local peer can't tell whether *it* has gone silent, so it's responsible for refreshing presence via `SetLocalState` or `Heartbeat`.

## [1.10.0] — 2026-05-19

### Added

- **`WriteAny` now accepts Go unsigned integer types and the narrower signed types** (#77): `uint`, `uint8`, `uint16`, `uint32`, `uint64`, `int8`, `int16`, `int32` previously panicked. They are now promoted to `int64` and dispatched through the same magnitude-based tag logic as `int` / `int64`. `uint64` values exceeding `math.MaxInt64` fall back to tag 123 (float64) with documented precision loss, matching lib0 JS's behavior for very-large `Number`s.
- **`encoding.ErrInvalidUTF8`** (#77): returned by `ReadVarString` when the byte payload is not valid UTF-8.

### Fixed

- **`WriteAny` integer dispatch now matches lib0 byte-for-byte** (#77): ygo previously emitted tag 125 (int + VarInt) for any `int`/`int64` up to 2^55-1, regardless of magnitude. lib0 only uses tag 125 for int32-range values; larger integers go to tag 123 (float64) or tag 122 (BigInt). ygo now uses the same dispatch:

  | Range | Tag | Wire format |
  |-------|-----|-------------|
  | `[-2^31, 2^31)` | 125 | VarInt |
  | `[-2^53, 2^53)` (outside int32) | 123 | float64 |
  | beyond float64 safe-int | 122 | BigInt |

  **Compatibility note:** ygo-encoded updates produced before this fix used tag 125 for ints in the 2^31..2^54 range; Yjs JS still decodes those correctly (tag 125 → VarInt → JS Number). After the fix, ygo's emitted bytes for these values match Yjs JS byte-for-byte. **Round-trip type change for Go callers:** a Go `int64(2^35)` previously round-tripped as `int64`; it now round-trips as `float64` (tag 123). A Go `int64(2^55)` previously panicked in `WriteVarInt`; it now round-trips as `encoding.BigInt`. Callers who depend on int64 type fidelity for values outside int32 range should use `encoding.BigInt` explicitly.

- **`WriteAny(float64)` narrows to float32 when lossless** (#77): lib0 emits tag 124 (4 bytes) when `float32(v) == v`; ygo previously always emitted tag 123 (8 bytes). Now matches lib0. Halves the wire size for values like `1.5`, `-0`, and small integer-valued floats.

- **`ReadVarString` rejects invalid UTF-8** (#77): previously `string(b)` silently accepted any byte sequence, producing strings that downstream consumers (JSON serializers, JS clients, persistence) couldn't handle correctly. Now returns `ErrInvalidUTF8`, matching lib0's `TextDecoder('utf-8', { fatal: true })`. **Perf note:** `ReadAny` of a string is ~4ns slower per call (utf8.Valid scan). Negligible at typical workloads; correctness is the priority.

## [1.9.0] — 2026-05-19

### Added

- **`sync.WithErrorHandler(fn func(error))` option for `ApplySyncMessage` (#79)**: when set, the dispatcher routes `ApplyUpdateV1` errors to the caller-supplied handler and returns `(nil, nil)` instead of propagating the error out. Lets a transport read loop continue across a single malformed update from a peer rather than tearing down the connection. Without the option, the existing return-the-error behavior is preserved (back-compat). Decoding errors on the message header itself (truncated frames, unknown message types) are still returned regardless. Matches y-protocols `readSyncMessage(..., errorHandler)`.

## [1.8.1] — 2026-05-18

### Added

- **`awareness.Awareness.SetMaxBytes(n int64)`** (#48): caps the cumulative byte size of awareness state held in one Awareness instance across all remote clients merged via `ApplyUpdate`. A value of 0 (the default) is unlimited. Incoming entries that would push the total past the cap are silently dropped (treated as null), matching the existing pattern for oversized-state handling.
- **`provider/websocket.Server.MaxAwarenessBytesPerRoom int64`** (#48): server-level config that forwards `SetMaxBytes` to each room's `Awareness` at room creation. Caps total awareness state per room.

### Fixed

- **`crdt`: `Item.integrate` now resolves `Right` from `OriginRight` (#65, #68)**: the YATA conflict-scan loop in `Item.integrate` terminates on `o != item.Right`, but `item.Right` was never populated from `item.OriginRight` before the loop ran. When an incoming item declared a right boundary via `OriginRight`, the scan had no upper bound and placed the item past concurrent items that share the same `Origin`. This caused divergence with Yjs JS and yrs on any update whose items used `OriginRight` — including local inserts in the middle of same-client runs and remote inserts that should respect a known right neighbour. Mirrors Yjs JS's `getItemCleanStart(this.rightOrigin)` call at the top of `Item.integrate`.
  - Adds a new `StructStore.getItemCleanStart(txn, id)` helper that mirrors the existing `getItemCleanEnd`, splitting an existing item so the returned item starts exactly at the given clock.
  - Regression coverage: 5 new tests in `crdt/yata_origin_right_test.go` covering basic right-boundary placement, conflicting right-origins, split-boundary right-origins, three-replica convergence, and the deleted-right-neighbour case. No measurable perf regression on `BenchmarkApplyUpdateV1`, `BenchmarkYText_Insert`, or `BenchmarkTwoPeerConvergence` (benchstat over n=5; differences within noise).
- **`awareness`: cap on per-state key count (#48 vector A)**: a state JSON object with thousands of small keys (e.g. `{"k1":1,...,"k65535":1}`) passed the existing 1 MiB byte cap (~10 bytes per entry × 65k entries ≈ 650 KiB) but materialised into a multi-MB `map[string]any`. After `json.Unmarshal`, states with more than 1,000 top-level keys are now dropped silently (treated as null).

## [1.8.0] — 2026-05-15

### Added

- **`encoding.BigInt` type + `Any` tag 122 support.** lib0's BigInt tag (used by Yjs JS to encode int64 values that don't fit in JS `Number.MAX_SAFE_INTEGER`) is now decoded into a new `encoding.BigInt` named type, and `WriteAny` can encode that type with tag 122. Previously, ygo failed to decode updates containing JS BigInt values. Adds `Encoder.WriteBigInt64` and `Decoder.ReadBigInt64` helpers.
- **`crdt.WithMaxPendingItems(n int)`** (#46): doc option to configure the pending-items cap.
- **`provider/websocket.Server.MaxPendingItems`** and **`provider/http.Server.MaxPendingItems`** (#46): server-level config that forwards the cap to `crdt.New(...)` for all rooms.
- **`provider/websocket.Server.HandshakeTimeout`** (#47, default 30s): caps how long a peer may stay connected without sending any message after handshake.

### Fixed

- **Float byte order now matches lib0 and yrs (big-endian).** ygo previously encoded float32 and float64 in little-endian, which silently broke binary compatibility with Yjs JS and yrs for any document containing float values. The README has always claimed binary compatibility; this fixes the gap. The wire format for float `Any` values (tags 123 and 124) is now big-endian, matching [lib0's `writeFloat32`/`writeFloat64`](https://github.com/dmonad/lib0/blob/main/src/encoding.js).

  **Compatibility note**: previously persisted ygo updates containing float values will read different float values after upgrading. Cross-implementation use was already broken before this fix; the breakage was in the previous behavior, not this one. If your deployment stores ygo update bytes long-term and uses raw float values (rather than integers encoded via VarInt), plan for a re-encode pass.
- **`crdt`: cap on pending-items queue depth (#46)**: items whose dependencies have not yet arrived are parked in `StructStore.pending.items`. Previously this queue was unbounded — a malicious peer could craft a single max-size update full of items referencing far-future clocks and park multi-GB of items, OOM'ing the server. Now capped at 100,000 by default (configurable via the new `crdt.WithMaxPendingItems` option or `provider/websocket.Server.MaxPendingItems` / `provider/http.Server.MaxPendingItems`). Updates that would exceed the cap return `ErrInvalidUpdate`.
- **`provider/websocket`: initial read deadline on connections (#47)**: the WebSocket read loop had no read deadline before the first message. With `MaxConnections == 0` (the default), an attacker could complete handshakes on many connections and then send nothing, holding goroutines + buffers indefinitely (slow-loris). Now an initial `HandshakeTimeout` (default 30s, configurable via `Server.HandshakeTimeout`) closes any connection that doesn't send a first message in time. The deadline is cleared after the first successful read.

### Documentation

- **CSWSH warning on `Server.AllowedOrigins` (#49)**: godoc on the `AllowedOrigins` field now explicitly warns about Cross-Site WebSocket Hijacking when set to `"*"`. `SECURITY.md` adds a CSWSH entry to the threat model with mitigation guidance.

## [1.7.1] — 2026-05-14

### Documentation

- **Documentation refresh.** README updated to reflect the v1.7.0 reality: extended Features list covering panic safety, cooperative cancellation, error-returning variants, out-of-order delta convergence, WebSocket hardening, observability, semaphore-backed resource limits, `crypto/rand` ClientID, and context-aware persistence. New top-level sections: Persistence, Running in production. Security section rewritten to cover the threat model alongside vulnerability-reporting.
- **`docs/ROADMAP.md` retired.** Replaced with `docs/HISTORY.md`, which covers what was built, the post-1.0 arc, and the upstream-alignment design value. The pre-1.0 phased plan no longer applied.
- **`docs/PERSISTENCE.md` documents `PersistenceAdapterContext`** (added in v1.7.0) with a Postgres-style example using `db.ExecContext`.
- **`docs/ARCHITECTURE.md` and `docs/INTERNALS.md`** signpost v1.x additions and link to CHANGELOG. ARCHITECTURE adds a paragraph on the pending-structs queue.
- **`CONTRIBUTING.md` documents PR conventions** that we settled in practice: Conventional Commits prefixes, the auto-close keyword convention (one `Closes #N` per issue), branch naming, and benchstat discipline for hot-path changes.
- **`.github/PULL_REQUEST_TEMPLATE.md` aligned** with actual practice — CHANGELOG entries go into the next version's heading (no `[Unreleased]` section).

## [1.7.0] — 2026-05-14

### Added

- **`encoding.Encoder.WriteVarIntE(v int64) error` (#26)**: error-returning sibling for `WriteVarInt`. Returns `ErrVarIntOutOfRange` when v's magnitude exceeds the lib0 55-bit limit instead of panicking. Preferred over `WriteVarInt` for callers that wrap user input or untrusted data. Successful output is byte-identical to `WriteVarInt`. Pattern matches v1.3.0's `TransactE`. Existing `WriteVarInt` unchanged (now a thin wrapper).
- **`provider/websocket.PersistenceAdapterContext` (#35)**: optional extension interface that lets persistence adapters receive a context cancelled when `Server.Shutdown` begins. The persistence worker type-asserts at runtime and prefers `StoreUpdateContext` when available, falling back to `StoreUpdate` for existing adapters. Pattern matches `io.WriterTo` / `database/sql/driver.QueryerContext`. Existing adapters work unchanged.

## [1.6.1] — 2026-05-12

### Changed

- **`crdt`: `applyV1Txn` refactored into three helpers (#29)**: the V1 update decoder grew to 277 lines across three releases (#11 pending-structs, #10 cooperative cancellation, v1.4.1 panic-safety). Extracted into `decodeAndPark`, `resolveWithinUpdatePending`, and `drainPending`. Pure refactor — zero behavior change, all existing tests pass without modification.

## [1.6.0] — 2026-05-12

### Added

- **Context-aware sibling methods for Awareness and UndoManager (#27)**: four new methods mirroring the v1.1.2/v1.3.0 TransactContext pattern.
  - `Awareness.SetLocalStateContext(ctx, state) error`
  - `Awareness.ApplyUpdateContext(ctx, update, origin) error`
  - `UndoManager.UndoContext(ctx) (bool, error)`
  - `UndoManager.RedoContext(ctx) (bool, error)`

  Pre-cancelled ctx returns `ctx.Err()` without invoking the operation. Mid-call cancellation is cooperative (matches the existing TransactContext contract and upstream Yjs JS / yrs semantics). Existing methods unchanged.

### Documentation

- **Runnable Examples + quick-start snippets + stability statement (#39)**: 8 new `Example*` functions across `crdt`, `awareness`, `provider/websocket`, `provider/http` test files. Each renders as a runnable, copy-pasteable code block on pkg.go.dev. Each public package's `doc.go` now leads with a `Quick start` snippet and includes a `Stability` section documenting the v1.x compatibility promise.

### Changed

- **`provider/websocket`: split `server.go` into focused files (#21)**: the 956-line `server.go` mixed five concerns (HTTP upgrade, peer lifecycle, sync dispatch, awareness broadcast, persistence). Now organized as `server.go` (Server lifecycle), `peer.go` (peer connection lifecycle), and `persistence.go` (persistence worker). Pure refactor — zero behavior change, no API change.

## [1.5.0] — 2026-04-24

### Added

- **`Doc.PendingStats()` for pending-queue observability (#24)**: returns a snapshot of the pending-structs machinery shipped in v1.2.0 — how many items are parked, how many delete-set ranges are queued, which clients we're blocked on. Cheap (one RLock + small copy). Intended for operational monitoring of out-of-order delta convergence: detecting adversarial peers or persistent convergence gaps from misbehaving clients.
- **`crdt.NewClientID()` public helper**: exposes the same ClientID generator used internally so callers can produce reproducible test setups or coordinate IDs externally.

### Changed

- **`provider/websocket`: hard-cap connections via `semaphore.Weighted` (#23)**: replaces the previous optimistic atomic-counter + rollback for `MaxConnections` and `MaxPeersPerRoom`. The atomic pattern had a race window where N+ε simultaneous connections could briefly exist past the cap before any were rejected. Semaphores provide a hard guarantee under any burst pattern. Adds `golang.org/x/sync` as a direct dependency.
- **`crdt`, `provider/http`: ClientID generation now uses `crypto/rand` (#28)**: replaces `math/rand` at both sites. ClientIDs aren't authentication tokens, but predictable IDs in multi-tenant deployments are a footgun. `SECURITY.md` updated with explicit ClientID semantics.

### Documentation

- **godoc and invariant comment polish (#30)** — contributed by @Jah-yee. Adds an `Origin Tags` section to the `crdt` package doc explaining the `Origin any` convention, struct-level godoc for `provider/websocket.InjectInfo`, godoc for `YArray.prepareFire`, and an invariant comment on `DeleteSet.applyToPartial` documenting the per-client clock-contiguity assumption.

## [1.4.1] — 2026-04-24

### Fixed

- **`provider/websocket`: runWriter goroutine leak on room-membership TOCTOU loss (#33)**: regression introduced in v1.4.0. When the room was deleted between `getOrCreateRoom` and peer registration (rare but reachable during peer churn), the per-peer `runWriter` goroutine was spawned before the TOCTOU check and never cleaned up. Moved the spawn to after the check passes and after the peer is registered with the room.
- **`awareness`: `StartAutoExpiry` leaked goroutine on double-call (#34)**: calling `StartAutoExpiry` more than once on the same `Awareness` orphaned the first goroutine because `a.stopExpiry` was overwritten without calling the previous stop. Now the previous goroutine is stopped before spawning the new one. Returned `stop` is also `sync.Once`-protected against double-close panics.

### Changed

- **`provider/websocket`: dropped stale per-peer goroutine spawn in inject paths**. Three `go p.write(data)` call sites in `BroadcastUpdate` and `Apply` were leftover from before v1.4.0 when `peer.write()` was synchronous. After v1.4.0, `peer.write()` is non-blocking; the `go` prefix added churn and scrambled write ordering. Now direct calls.

## [1.4.0] — 2026-04-24

### Added

- **`provider/websocket.Server.MaxMessageBytes` (#20)**: per-message size cap on the read path is now configurable. Default is 64 MiB (matching Rust yrs-warp's underlying warp default; conservative relative to Yjs y-websocket's implicit 100 MiB inheritance from `ws`). Lower this for stricter limits in untrusted deployments.
- **`provider/websocket.Server.Logger` (#18)**: structured logging via `*slog.Logger`. Defaults to `slog.Default()`. Surfaces previously-silent failures (slow-peer write errors, malformed sync messages, awareness update errors) at `Warn` level with `room` and `peer` context.
- **`provider/websocket.Server.PeerWriteQueueSize` (#19)**: bounded per-peer broadcast queue. Default 256. When a peer's queue fills (slow peer / dead connection / lagged receiver), the peer is disconnected. The CRDT pending-structs machinery (v1.2.0) handles reconnect-and-resync cleanly.

### Changed

- **`provider/websocket` broadcast model (#19)**: replaced "spawn one goroutine per peer per broadcast" with a persistent per-peer writer goroutine draining a buffered channel. Matches `yrs-warp`'s bounded-broadcast pattern. Eliminates unbounded goroutine churn under high broadcast cardinality. Slow peers are disconnected (forcing reconnect-and-resync) rather than silently accumulating un-delivered messages.

## [1.3.0] — 2026-04-24

### Added

- **`Doc.TransactE` and `Doc.TransactContextE` (#14)**: error-returning sibling methods for `Transact` and `TransactContext`. Callers can now signal logical errors from inside a transaction body without resorting to panic (too heavy) or out-of-band channels (clumsy). `fn`'s returned error becomes the method return value. For `TransactContextE`, `ctx.Err()` wins when both a ctx cancellation and an fn error fire. Mutations commit regardless of error (no rollback — matches Yjs JS's `doc.transact(f)` and yrs' RAII semantics); observers fire BEFORE the error returns, matching Yjs JS's `cleanupTransactions`-in-`finally` pattern.

### Changed

- **`transactInternal` refactored** to take `func(*Transaction) error` and return `error`. The existing `Transact` and `TransactContext` are thin wrappers and keep their original signatures — strictly additive for public callers.

## [1.2.0] — 2026-04-23

### Fixed

- **Cross-update Origin dependencies on out-of-order delivery (#11)**: when a peer received independent delta updates from concurrent producers out of dependency order (e.g. delta B arrived before delta A, and B's items referenced A's items via `Origin` / `OriginRight`), B's items were silently orphaned in the struct store and never integrated into the linked list, producing permanent convergence gaps that only a fresh sync step 1/2 exchange could repair. Items whose dependencies have not yet been integrated are now parked in a doc-level pending queue and retried automatically on each subsequent `ApplyUpdateV1` / `ApplyUpdateV2`.
- **Same-client clock gaps silently mis-integrated (#11, adjacent)**: if a peer received clocks 4 and 5 from client X without first receiving clock 3, the items were inserted at the head of the parent list with a `nil` origin lookup. These now park in the same pending queue and drain when the missing predecessor arrives.
- **Delete-set entries targeting not-yet-integrated items** were silently dropped. Unresolvable entries now accumulate in a `pendingDs` and retry each time pending items make progress, mirroring Yjs JS's `pendingDs` and yrs' `pending_ds`.

### Changed

- **Convergence semantics match Yjs JS and yrs.** The pending-structs machinery is semantically equivalent to the upstream implementations (`StructStore.pendingStructs` in Yjs JS, `Store.pending` in yrs). One mechanical deviation: retry is inline rather than recursive, because Go's `sync.Mutex` is not reentrant.

## [1.1.2] — 2026-04-22

### Added

- **`Transaction.Ctx()` accessor (#10)**: fn running inside `Transact` or `TransactContext` can now call `txn.Ctx().Err()` or `<-txn.Ctx().Done()` to cooperatively detect cancellation and return early. Mutations made before the early return commit; those that would have happened after do not. `Transact` populates the ctx with `context.Background()` so bare callers see a non-cancellable context.

### Changed

- **`TransactContext` godoc rewritten** to document the cooperative-polling contract explicitly. Behavior is unchanged for existing callers: the entry-guard check still runs, fn still executes to completion if it does not poll, and ctx.Err() is still returned as a "cancellation happened" signal. The new godoc clarifies that Go cannot safely interrupt arbitrary fn code (same constraint as Yjs JS and yrs).

## [1.1.1] — 2026-04-21

### Fixed

- **`Doc.Transact` lock leak on panic (#9)**: if `fn` (or any Phase 1 work) panicked, `d.mu` remained held forever, wedging the document. Any subsequent operation that needed the lock — `GetMap`, `GetText`, `ApplyUpdateV1`, a further `Transact`, an `OnUpdate` subscribe/unsubscribe — deadlocked. Transact now wraps its body in a deferred `recover()` that releases `d.mu` on every exit path.

### Changed

- **`Doc.Transact` panic semantics are now explicit.** On panic: observers fire with whatever partial state `fn` committed (matching Yjs JS and `yrs`), then the original panic is re-raised. Rollback is not provided — callers needing atomicity should recover and reconcile via sync or recreate the doc from persistence. Previously behavior was undefined (the caller deadlocked before any observer could run).
- **`websocket.Server.Apply` godoc** updated: a panicking `fn` no longer wedges the room. The caveat is softened accordingly; partial-state broadcasts are now the documented behavior.

## [1.1.0] — 2026-04-20

### Added

- **Server-side document injection** for AI agents and backend APIs. Three new methods on `*websocket.Server` let server-side Go code push changes into a live room without simulating a WebSocket peer (issue #8):
  - `BroadcastUpdate(ctx, room, update)` — fan a pre-encoded V1 update out to all connected peers. Does not mutate the server's doc; callers pair it with `crdt.ApplyUpdateV1` (or use `Apply`) to keep server state in sync. Validates ctx, room name, update size, and bytes before dispatch.
  - `Apply(ctx, room, fn)` — run a callback that mutates the doc via a bound `transact` helper, capture the delta with an origin-scoped `OnUpdate` subscription, and broadcast it. Auto-creates the room if needed; persistence flows through the existing `OnUpdate` hook.
  - `CloseRoom(name, force)` — explicit teardown for rooms that have no peers (typically ones created by `Apply`).
- **Access-control hook:** `Server.OnInject func(ctx context.Context, info InjectInfo) error` gates both `BroadcastUpdate` and `Apply`. `InjectInfo.Op` (`OpBroadcastUpdate` | `OpApply`) and `InjectInfo.UpdateSize` let policy differ per path and per size. Refusals are wrapped with the new `ErrInjectRefused` sentinel.
- **Resource caps:** `Server.MaxUpdateBytes` (per-update; default 64 MiB matching peer frame limit) and `Server.MaxRooms` (total rooms; default unlimited). `MaxRooms` applies uniformly to peer upgrades (HTTP 503) and `Apply` (`ErrTooManyRooms`).
- **Error sentinels:** `ErrServerShutdown`, `ErrInvalidRoomName`, `ErrRoomNotFound`, `ErrRoomHasPeers`, `ErrInvalidUpdate`, `ErrUpdateTooLarge`, `ErrTooManyRooms`, `ErrNoChanges`, `ErrInjectRefused` — all comparable with `errors.Is`.

### Changed

- Peer upgrades past `MaxRooms` now return HTTP 503 (previously, unbounded room creation was only capped indirectly by `MaxConnections`).
- Persistence goroutines now exit cleanly on `Server.Shutdown` even when their room has never had a connected peer. Previously this combination (reachable via `Apply` + persistence with no peers) hung `Shutdown`.

### Security

- Every server-side write path validates the room name via `isValidRoomName` — primary defense against path traversal in persistence adapters that key on room name.
- `BroadcastUpdate` validates update bytes at the server boundary via a throwaway `ApplyUpdateV1`, rejecting malformed input with `ErrInvalidUpdate` before any peer sees it.
- `MaxUpdateBytes` and `MaxRooms` close two DoS vectors enabled by the new API (oversized updates fanned out to all peers; unbounded room creation exhausting memory and persistence-backend connections).

## [1.0.5] — 2026-04-13

### Added

- **CRDT-safe array Move**: `YArray.Move()` now creates a `ContentMove` marker item instead of deleting and reinserting. The moved element preserves causal history; concurrent moves of different elements both apply; concurrent moves of the same element converge to the lower-ClientID winner. `ContentMove` is included in V1 and V2 wire encoding (`wireMove = 11`).
- **XML insert API**: `YXmlFragment.InsertElement`, `YXmlFragment.InsertText`, `YXmlElement.InsertElement`, and `YXmlElement.InsertText` are now exported, allowing external packages to build XML documents programmatically without reflection.

### Fixed

- **YText Format observer delta**: `YText.Format()` now emits an accurate `retain N + attributes` delta to observers. Previously the delta was missing or malformed, causing collaborative editors to show stale formatting to connected peers.

## [1.0.4] — 2026-04-10

### Fixed

- **Nil panic on reconnect with GC'd YMap items**: `delete()` on orphaned GC placeholder items (Parent==nil) dereferenced `item.Parent` for length adjustment and `addChanged()`, adding nil to `txn.changed` and causing a panic in Transact's observer loop. Also fixed nil check in YATA conflict scanning when `store.Find()` returns nil for GC'd origins.
- **Cross-browser sync corruption with emoji/supplementary characters**: ContentString encoding with offset used `[]rune` indexing (Unicode code points) but the offset is in UTF-16 code units. For emoji and supplementary characters (2 UTF-16 units each), the encoder produced corrupt binary that Yjs clients couldn't decode. Fixed in both V1 and V2 encoders to use `utf16ByteOffset()`.

## [1.0.3] — 2026-04-09

### Fixed

- **GC'd YMap origins crash `StoreUpdate` and break real-time sync**: When a Yjs client sends updates containing GC structs from repeated `YMap.Set` on the same key, the decoder errored with "N items with unresolvable parents" and rejected the entire update — crashing persistence and dropping broadcasts for the whole room. Fixed: the decoder now stores orphaned items gracefully (matching y-websocket JS server behavior), and the encoder re-encodes them as GC structs for valid clock accounting. Multi-client documents resolve the parent from other clients' items when available.
- **Encoder wrote corrupt parent info for items with GC'd origins**: `EncodeStateAsUpdateV1`/V2 wrote origin references pointing to parentless GC placeholders, which receivers couldn't decode. Fixed: the encoder detects GC'd origins and falls back to explicit parent info (named root type or container item ID).

## [1.0.2] — 2026-04-09

### Added
- `Doc.GUID()` accessor and `WithGUID(string)` option for subdocument identity.

### Fixed

- **V1 GC struct decoding (tag 0)**: Yjs encodes garbage-collected items as `{info=0, VarUint(length)}`. The V1 decoder didn't recognize tag 0, misaligning the decoder for all subsequent items. Fixed: tag 0 returns a `ContentDeleted` placeholder added directly to the store.
- **V1 skip struct decoding (tag 10)**: Yjs uses skip structs for clock-range placeholders in partial updates. The V1 decoder rejected them as "unknown content tag: 10". Fixed: tag 10 is decoded and the clock advances without storing anything, matching V2 behavior.
- **Cross-client parent resolution (V1 and V2)**: When items from a lower-client-ID group reference items from a higher-client-ID group via `Origin`, the parent resolution failed because the higher group hadn't been decoded yet. Fixed: unresolvable items are collected in a pending queue and retried in a loop after all client groups are decoded.
- **ContentDoc discarded subdocument GUID**: Both V1 and V2 decoders read the subdocument GUID from the wire but discarded it, creating an empty Doc. Fixed: GUID is preserved via `WithGUID` and correctly round-trips through V1 and V2 encoding.
- **Room name validation too restrictive**: `isValidRoomName` only allowed `[A-Za-z0-9._-]`, rejecting room names with spaces or Unicode that the y-websocket JS client permits. Fixed: now allows all printable characters (rejects only control chars, empty string, `"."`, `".."`, and names > 255 bytes).
- **y-websocket auth message (type 2) unhandled**: Message type 2 (auth) is defined by y-websocket but was not explicitly handled. Fixed: silently ignored with a documented `case msgAuth`.

### Changed
- `YArray.Move` godoc now warns that it is not CRDT-safe for concurrent multi-client use (delete-then-insert loses causal history).

## [1.0.1] — 2026-04-09

### Fixed

- **Room-splitting race in WebSocket server**: `handleDisconnect` checked room emptiness without holding the room lock under the server map lock, allowing a concurrent join to slip in between the check and room deletion. This could fork one logical document into two independent rooms for the same name. Fixed: peer removal and room deletion are now atomic under both `server.rmu` and `room.mu` (consistent lock ordering); peer addition in `ServeHTTP` holds `server.rmu.RLock` to prevent concurrent room deletion.
- **Invalid awareness updates broadcast to all peers**: The `msgAwareness` handler ignored the return value of `Awareness.ApplyUpdate` and broadcast the raw payload unconditionally. A malicious peer could fan out rejected payloads to every client in the room. Fixed: updates that fail server-side validation are now dropped silently.
- **Persistence failures silently converted to success**: `LoadDoc` and `ApplyUpdateV1` errors during room bootstrap were ignored, and `StoreUpdate` ran in fire-and-forget goroutines that swallowed both panics and errors. After a restart, accepted edits could vanish. Fixed: `getOrCreateRoom` propagates persistence errors (returns HTTP 500); `StoreUpdate` writes are serialised through a per-room buffered channel with error/panic logging; `Shutdown` waits for all persistence goroutines to drain.

## [1.0.0] — 2026-04-01

### Added
- `YArray.ToJSON()`, `YMap.ToJSON()`, `YText.ToJSON()` — convenience JSON serialisation methods.
- `YArray.Move(txn, fromIndex, toIndex)` — moves an element to a new logical position within the array.
- `UndoManager.WithTrackedOrigins(...any)` — restricts capture to transactions whose `Origin` matches one of the supplied values; enables per-user undo in multi-author documents.
- `YTextEvent.Delta` is now populated on every observer callback with a Quill-compatible insert/delete/retain changeset for the transaction.
- `crdt.RelativePosition` / `AbsolutePosition` — stable cursor positions that survive concurrent insertions and deletions. `CreateRelativePositionFromIndex`, `ToAbsolutePosition`, `EncodeRelativePosition`, `DecodeRelativePosition`. Wire format compatible with the Yjs JS reference implementation.
- `crdt.UndoManager` — tracks local transactions on one or more shared types and supports `Undo()` / `Redo()`. Consecutive transactions within a configurable capture timeout (default 500 ms) are merged into a single undo stack item. `OnStackItemAdded` callback hook for attaching cursor metadata. `StopCapturing()` forces an explicit undo boundary.
- `crdt.Doc.OnAfterTransaction` — lower-level observer that fires with the full `*Transaction` (beforeState, afterState, deleteSet, Local flag) after each committed transaction. Used internally by UndoManager; also useful for application code that needs richer change metadata.
- `provider/websocket.Server.AuthFunc` — optional `func(*http.Request) bool` hook called before upgrading each WebSocket connection. Return false to reject with 401 Unauthorized.
- `provider/websocket.Server.MaxConnections` and `MaxPeersPerRoom` — server-wide and per-room peer caps; requests that would exceed either limit receive 503 before the WebSocket upgrade.
- Initial repository structure and CI/CD pipeline.
- `sync.ReadSyncMessage` — parses incoming y-protocol messages into type + payload.
- `awareness.StartAutoExpiry` — background goroutine that removes stale peer states after a configurable timeout.
- `provider/websocket`: `PersistenceAdapter` interface, `MemoryPersistence` in-memory implementation, and `NewServerWithPersistence` constructor for pluggable document storage.
- B4 editing-trace benchmark suite (`BenchmarkB4_Apply/Encode/EncodeV2/Decode/Size`) with baseline results in `benchmarks/README.md`.
- LRU position cache (80 entries) in `abstractType` for O(1) average-case index lookups.

### Changed
- `Doc.OnUpdate` callback signature changed from `func(origin any)` to `func(update []byte, origin any)` — the incremental binary update is now passed directly to observers.
- `ClientID` generation changed from `rand.Uint64()` to `rand.Uint32()` to stay within the Yjs wire protocol's 53-bit VarUint limit.
- `Doc.ClientID` and `Doc.GC` are now unexported (`clientID`, `gc`). Use `WithClientID` and `WithGC` options at construction time; a read-only `ClientID() ClientID` getter is provided.

### Fixed

- **V2 XML type-class mismatch**: `typeClassOf` encoded `YXmlText` as type-ref 5, but the V2 decoder reserved 5 for `YXmlHook` (which reads an extra key field) and used 6 for `YXmlText`. This caused `ApplyUpdateV2` to fail with "unexpected end of input" for any document containing `YXmlText` nodes. Both the V1 and V2 decoders now use type-ref 6 for `YXmlText`, matching the Yjs wire protocol.

**Security — Critical:**
- **C1 — Observer registration/fire data race**: `Observe()` and `ObserveDeep()` mutated per-type observer slices without holding the document lock while `Transact` read those slices outside the lock. Fixed: `prepareFire()` snapshots the observer slice inside the write lock and returns a pre-built closure; `Observe()`, `ObserveDeep()`, and their unsubscribe functions now acquire `doc.mu.Lock()`.
- **C2 — ReadAny array/map allocation OOM bypass**: The `n > d.Remaining()` guard was insufficient — `make([]any, 1_000_000)` allocates ~8 MiB before any element is decoded even if each element is 1 byte. Fixed: `const maxAnyElements = 100_000`; both array and map allocation return `ErrDepthExceeded` when exceeded.
- **C3 — checkJSONDepth miscounts brackets inside JSON strings**: `{"key": "[[[["}` was incorrectly counted as depth 5 (4 false-positive brackets). Fixed: tracks `inString` and escape context.
- **C4 — WriteVarInt(math.MinInt64) integer overflow**: `uint64(-math.MinInt64)` overflows in Go's two's complement. Fixed: special-cased to `mag = 1 << 63`.
- **C5 — Observer unsubscribe index-capture bug**: All type-level `Observe` / `ObserveDeep` methods captured the slice index at subscription time; out-of-order unsubscription removed the wrong handler. Fixed: ID-based lookup pattern applied to all CRDT types.
- **C6 — Goroutine-unsafe read methods**: `YArray.Get/ToSlice/ForEach/Slice`, `YText.ToString/ToDelta`, `YMap.Get/Has/Keys/Entries` walked the item linked list without holding the document lock. Fixed: `doc.mu` changed to `sync.RWMutex`; all read methods acquire `RLock` on entry.
- **C7 — Observer deadlock**: `Doc.Transact` previously fired all observer callbacks while holding the document mutex. Any callback that called back into `Transact`, `ApplyUpdate`, or any locked `Doc` method would deadlock. Observers are now snapshotted under the lock and fired after releasing it.
- **C8 — ReadAny stack overflow DoS**: `encoding.Decoder.ReadAny` recursed without a depth limit. Fixed: recursion capped at `maxAnyDepth = 100` levels.
- **C9 — V2 readLen integer overflow**: `v2Decoder.readLen()` cast `uint64 → int` without bounds checking. Fixed: values exceeding `math.MaxInt32` return `ErrInvalidUpdate`.
- **C10 — YText UTF-16 indexing**: `ContentString.Len()` and `Splice()` previously operated on Unicode rune counts. Fixed: all `ContentString` length arithmetic now uses UTF-16 code units.
- **C11 — Unbounded WebSocket / HTTP body**: Fixed: WebSocket frames capped at 64 MiB via `conn.SetReadLimit`; HTTP POST bodies via `http.MaxBytesReader`.
- **C12 — Awareness OOM**: `Awareness.ApplyUpdate` allocated a slice sized by the attacker-controlled `numClients` field. Fixed: inputs rejected if `numClients > maxAwarenessClients (100,000)` or any single state JSON exceeds `maxAwarenessStateBytes (1 MiB)`.
- **C13 — V1 struct count unbounded**: V1 decoding could loop indefinitely allocating items. Fixed: same `totalStructs ≤ maxV2Items` check applied.
- **C14 — Panic on unsplittable content**: A crafted update could force a split on non-splittable content types. Fixed: `applyV1Txn` and `applyV2Txn` recover such panics and return `ErrInvalidUpdate`.
- **C15 — CORS bypass (WebSocket)**: `CheckOrigin` always returned `true`. Fixed: new `AllowedOrigins []string` field; same-origin fallback when empty; `"*"` to explicitly allow all.
- **C16 — Room memory leak (WebSocket)**: Rooms were never removed from `s.rooms` when all peers disconnected. Fixed: `handleDisconnect` deletes the room when the last peer leaves.
- **C17 — Unbounded VarBytes/VarString allocation**: `ReadVarBytes` allocated before verifying buffer size. Fixed: length fields exceeding `maxStringBytes` (16 MiB) return `ErrOverflow`.

**Security — High:**
- **H1 — O(n²) in DeleteSet.applyTo**: Triple loop scaled as O(n²) for large stores. Fixed: binary search to the first item in each range; break when past the range end.
- **H2 — Integer underflow in store.getItemCleanEnd**: `clock - item.ID.Clock + 1` would wrap for malformed updates. Fixed: guard before arithmetic.
- **H3 — CreateRelativePositionFromIndex missing doc lock**: Walked the item list without a read lock. Fixed: acquires `doc.mu.RLock()` for the walk.
- **H4 — Unbounded awareness clients per peer**: `trackAwarenessClients` map grew unboundedly. Fixed: `const maxAwarenessClientsPerPeer = 10_000`.
- **H5 — Sequential broadcast stalls all peers**: Writing to N slow peers sequentially with 10s deadline each could stall updates. Fixed: each peer write runs in its own goroutine.
- **H6 — Persistence StoreUpdate blocks broadcast loop**: `StoreUpdate` called synchronously in the `OnUpdate` callback. Fixed: runs in a separate goroutine.
- **H7 — Goroutine leak per peer (WebSocket)**: The context-watcher goroutine had no guaranteed exit path. Fixed: `peer.done chan struct{}` closed by the read loop.
- **H8 — Broadcast-to-closed-peer race (WebSocket)**: `broadcast` could write to a peer after `handleDisconnect` closed its connection. Fixed: `peer.closed bool` (guarded by `wmu`) checked before every write.
- **H9 — Awareness JSON depth unbounded**: `json.Unmarshal` on state strings had no depth limit. Fixed: `checkJSONDepth` rejects inputs exceeding 20 nesting levels.
- **H10 — Unknown ReadAny tag silent nil**: The default case of `readAny` returned `(nil, nil)`, silently injecting nil into documents. Fixed: returns `(nil, ErrUnknownTag)`.
- **H11 — POST accepts any Content-Type (HTTP)**: Fixed: requests with a Content-Type other than `application/octet-stream` are rejected with 415.
- **H12 — Room name not validated (WebSocket)**: Fixed: `isValidRoomName` enforces max 255 bytes and allows only letters, digits, hyphen, underscore, and dot.

**Security — Medium:**
- **M1 — HTTP ClientID used rand.Uint64()**: IDs > 2^53 break JS interop. Fixed: changed to `rand.Uint32()`.
- **M2 — WriteAny silently encoded unsupported types as null**: Channels, funcs, and other unsupported types caused data loss. Fixed: panics with a descriptive message including the type name.
- **M3 — Non-deterministic map key encoding in WriteAny**: Fixed: keys sorted before encoding.
- **M4 — HTTP error messages leaked internal decoder details**: Fixed: generic message returned.
- **M5 — Awareness clock uint64 overflow**: `a.clock++` wrapped to 0 after 2^64 increments. Fixed: saturates at `math.MaxUint64`.

**Correctness:**
- `OnUpdate` unsubscribe closure captured the slice index at subscription time; subscriptions now use a unique uint64 ID and search by ID on unsubscribe.
- `ClientID` values ≥ 2^53 caused encode/decode round-trip failures (~1 in 256 documents). Fixed via `rand.Uint32()` default.
- Sequential insertions into large documents degraded to O(n²); LRU position cache now only invalidated on middle insertions.
- Crafted binary inputs could trigger multi-GB allocations in V1/V2 decoder loops; OOM guards added throughout.
- `RunGC` rewritten with a correct two-pass algorithm.
- `YArray.Move` had two bugs: (1) the `toIndex > fromIndex` adjustment caused adjacent forward moves to be no-ops; (2) calling `Get()` (which acquires `doc.mu.RLock()`) from inside a Transact callback (which holds `doc.mu.Lock()`) caused a deadlock. Both fixed.
- `Doc.TransactContext` added for context-aware transaction entry.
- WebSocket `Server.Shutdown(ctx)` closes all peer connections and waits for goroutines to exit.

[1.8.0]: https://github.com/reearth/ygo/releases/tag/v1.8.0
[1.7.1]: https://github.com/reearth/ygo/releases/tag/v1.7.1
[1.7.0]: https://github.com/reearth/ygo/releases/tag/v1.7.0
[1.6.1]: https://github.com/reearth/ygo/releases/tag/v1.6.1
[1.6.0]: https://github.com/reearth/ygo/releases/tag/v1.6.0
[1.5.0]: https://github.com/reearth/ygo/releases/tag/v1.5.0
[1.4.1]: https://github.com/reearth/ygo/releases/tag/v1.4.1
[1.4.0]: https://github.com/reearth/ygo/releases/tag/v1.4.0
[1.3.0]: https://github.com/reearth/ygo/releases/tag/v1.3.0
[1.2.0]: https://github.com/reearth/ygo/releases/tag/v1.2.0
[1.1.2]: https://github.com/reearth/ygo/releases/tag/v1.1.2
[1.1.1]: https://github.com/reearth/ygo/releases/tag/v1.1.1
[1.1.0]: https://github.com/reearth/ygo/releases/tag/v1.1.0
[1.0.5]: https://github.com/reearth/ygo/releases/tag/v1.0.5
[1.0.4]: https://github.com/reearth/ygo/releases/tag/v1.0.4
[1.0.3]: https://github.com/reearth/ygo/releases/tag/v1.0.3
[1.0.2]: https://github.com/reearth/ygo/releases/tag/v1.0.2
[1.0.1]: https://github.com/reearth/ygo/releases/tag/v1.0.1
[1.0.0]: https://github.com/reearth/ygo/releases/tag/v1.0.0
