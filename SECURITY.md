# Security Policy

## Supported Versions

Only the latest minor release receives security fixes.

| Version | Supported |
|---------|-----------|
| latest  | ✅        |
| older   | ❌        |

## Reporting a Vulnerability

**Please do not open a public GitHub issue for security vulnerabilities.**

Report vulnerabilities by emailing **security@reearth.io**. Include:

- A description of the vulnerability and its potential impact
- Steps to reproduce or a minimal proof-of-concept
- Any suggested mitigations, if known

You can expect an acknowledgement within **48 hours** and a resolution timeline within **90 days** (coordinated disclosure). We will credit reporters in the release notes unless you prefer to remain anonymous.

## Threat Model

- **Wire format**: ygo validates all incoming binary updates (V1 and V2) but does **not** authenticate them. Applying an update from an untrusted peer is safe in the sense that it cannot crash the process or exhaust unbounded memory, but it can modify the document. Authentication and authorisation are the responsibility of the transport layer (e.g. the WebSocket `AuthFunc` hook).
- **Turnkey server (`cmd/ygo-server`)**: the bundled binary wires **no authentication** of its own. As of v1.26.0 it binds `127.0.0.1:1234` (loopback only) by default and logs a prominent `SECURITY` warning if configured (via `-addr`) to bind a non-loopback address. Expose it to a network only behind an authenticating reverse proxy — or embed `provider/websocket.Server` directly and set `AuthFunc`. Before v1.26.0 the binary bound all interfaces (`:1234`) by default; operators that relied on that must now pass `-addr :1234` (or a specific address) explicitly.
- **Cross-Site WebSocket Hijacking (CSWSH)**: setting `Server.AllowedOrigins` to `"*"` disables same-origin protection. A malicious page visited by the user can then open a WebSocket to this server and exercise the user's session if authentication is carried by a cookie. Mitigations: (a) use a specific allow-list of origins rather than `"*"`; (b) use `AuthFunc` with tokens carried explicitly (subprotocol or query parameter), not cookies; (c) deploy behind a reverse proxy that enforces origin checks at the edge. See #49.
- **Denial of service**: the following resource limits are enforced on untrusted input:
  - Binary update: max one item per byte of the update, or 1 048 576 items if that is more (`itemLimit`); max `math.MaxInt32` length per field. The item count no longer bounds memory on its own: a hostile V1 update can allocate about 180 times its size (11 GiB for 64 MiB) and keep most of it in the document, and a V2 update past 1 MiB about 700 times. A V2 update of a few bytes can claim 1 048 576 items and take hundreds of MiB, so no size limit makes V2 updates from untrusted sources cheap; the bundled providers decode V1 only. If untrusted peers can connect, lower the message limits below to what your documents need and set `Server.MaxIntegrateScan`
  - HTTP POST body and WebSocket frame: max 64 MiB (`maxUpdateBytes` / `maxWSMessageBytes`)
  - Awareness update: max 100 000 client entries (`maxAwarenessClients`); max 1 MiB per client state (`maxAwarenessStateBytes`); max 1 000 top-level keys per decoded state (`maxStateKeys`, added v1.8.1 #48 vector A — prevents a small payload like `{"k1":1,...,"k65535":1}` from materialising into a multi-MB map). Per-Awareness cumulative wire-state cap configurable via `awareness.Awareness.SetMaxBytes` (default unlimited); `provider/websocket.Server.MaxAwarenessBytesPerRoom` forwards this to each room (#48 vector B)
  - `ReadAny` recursion: max 100 levels deep (`maxAnyDepth`)
  - Per-document pending-items queue: max 100 000 parked items by default (`defaultMaxPendingItems`; configurable via `crdt.WithMaxPendingItems` or `Server.MaxPendingItems`). Items whose `Origin`/`OriginRight` references a clock not yet integrated are parked in this queue and retried when the dependency arrives — the cap prevents a crafted update full of far-future-clock items from growing the queue without bound. Updates that would exceed the cap return `crdt.ErrPendingCap`, which wraps `ErrInvalidUpdate`. (Added in v1.8.0; see #46.)
  - Conflict scans of one remote apply: unbounded by default; `crdt.ApplyOptions.MaxIntegrateScan` bounds the items they pass, and `provider/websocket.Server.MaxIntegrateScan` sets it for peer updates only. An item naming an early left origin and no right origin scans to the end of the list, so a small update of such items can hold the document lock for seconds. An apply whose own items would pass the bound stops partway and returns `ErrIntegrateScanBudget`, keeping what it integrated; a drain of parked items that passes it parks the rest and the apply still succeeds. The bound sums over every item of one update, so set it well above what an honest update scans: an item whose own scan passes it is refused on every send. Not covered: any apply without the bound, such as a relayed or stored update, drains a peer's parked items without it, whichever update filled their gap. (Added in v1.64.0.)
  - WebSocket idle connections: peers that complete the handshake but don't send a first message are disconnected after `Server.HandshakeTimeout` (default 30s). Without this, an attacker could exhaust goroutines and per-connection buffers via slow-loris-style idle connections. (Added in v1.8.0; see #47.)
  - WebSocket write queue: each peer holds at most `Server.PeerWriteQueueSize` frames (default 512) waiting to be written. That bounds frames, not bytes: a peer that sends SyncStep1 and never reads holds a full-state answer in each slot. `Server.PeerWriteQueueBytes` (default 0, no bound) also bounds the bytes: once a peer's waiting frames reach it, the next frame closes the peer. A peer then holds at most the budget plus the frame that crossed it, besides its connect frames and the frame being written.
### ClientID semantics

`crdt.ClientID` is a 32-bit value generated via `crypto/rand` and used to
distinguish authoring peers during YATA conflict resolution. It is **not** an
authentication token — the protocol does not validate that incoming updates
match a peer's declared ClientID. Authentication and authorization are the
embedder's responsibility (via `Server.AuthFunc`, request-level checks, etc.).

- **Known limitations**:
  - No built-in cryptographic signatures or MACs on updates — add these at the transport layer if needed.
  - Subdocuments (`ContentDoc`) are structurally present in the wire format but not exposed as a user-facing API in this release.
  - `UndoManager` cannot restore items whose content was freed by `RunGC`. Either disable GC (`WithGC(false)`) or avoid calling `RunGC` while an UndoManager is active.
