package websocket_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/awareness"
	"github.com/reearth/ygo/cluster"
	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/encoding"
	ygws "github.com/reearth/ygo/provider/websocket"
	ygsync "github.com/reearth/ygo/sync"
)

// sendGate stands in for an embedder's Server.OnPeerSend. While it holds, it
// holds every document message (a SyncStep2 or an Update), and with statuses
// set every SyncStatus too, each on a wait of its own; once it stops, such a
// message for a peer that still holds messages is queued behind them on an
// already closed wait, so it cannot overtake them. Every other message goes
// now. It records what it was asked, and what it held.
type sendGate struct {
	mu       sync.Mutex
	holding  bool
	statuses bool
	panics   bool
	waits    []chan struct{}
	closed   []bool
	heldInfo []ygws.PeerSendInfo
	infos    []ygws.PeerSendInfo
}

func isDocumentKind(k ygws.PeerSendKind) bool {
	return k == ygws.PeerSendSyncStep2 || k == ygws.PeerSendUpdate
}

func (g *sendGate) hook(info ygws.PeerSendInfo) <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.infos = append(g.infos, info)
	if !isDocumentKind(info.Kind) && (!g.statuses || info.Kind != ygws.PeerSendSyncStatus) {
		return nil
	}
	if g.panics {
		panic("send gate fault")
	}
	if !g.holding && info.Held == 0 {
		return nil
	}
	w := make(chan struct{})
	g.waits = append(g.waits, w)
	g.closed = append(g.closed, false)
	g.heldInfo = append(g.heldInfo, info)
	if !g.holding {
		close(w)
		g.closed[len(g.closed)-1] = true
	}
	return w
}

// heldIndex is the index of the first message held for the connection named
// who (sendHookWho) with kind k, or -1.
func (g *sendGate) heldIndex(who string, k ygws.PeerSendKind) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, info := range g.heldInfo {
		if info.Kind == k && sendHookWho(info) == who {
			return i
		}
	}
	return -1
}

func (g *sendGate) set(holding, panics bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.holding, g.panics = holding, panics
}

// release closes the wait of the i-th held message.
func (g *sendGate) release(i int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.closed[i] {
		close(g.waits[i])
		g.closed[i] = true
	}
}

// releaseAll stops holding and closes every wait.
func (g *sendGate) releaseAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.holding = false
	for i, w := range g.waits {
		if !g.closed[i] {
			close(w)
			g.closed[i] = true
		}
	}
}

func (g *sendGate) held() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.waits)
}

func (g *sendGate) seen() []ygws.PeerSendInfo {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]ygws.PeerSendInfo(nil), g.infos...)
}

// sendHookServer serves a y-websocket-framed server whose OnPeerSend is
// gate's hook. configure, when non-nil, runs before it serves.
func sendHookServer(t *testing.T, gate *sendGate, configure func(*ygws.Server)) (*ygws.Server, *httptest.Server) {
	t.Helper()
	srv := ygws.NewServer()
	srv.OnPeerSend = gate.hook
	if configure != nil {
		configure(srv)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return srv, ts
}

// frameSeen is one frame a client read: its outer tag, its sync sub-type for
// a sync frame (-1 otherwise), and its body after the tag.
type frameSeen struct {
	tag  uint64
	sub  int
	body []byte
}

func (f frameSeen) document() bool {
	return f.tag == tagSync && (f.sub == ygsync.MsgSyncStep2 || f.sub == ygsync.MsgUpdate)
}

// readFrameSeen reads one y-websocket-framed frame within d.
func readFrameSeen(conn *gws.Conn, d time.Duration) (frameSeen, error) {
	_ = conn.SetReadDeadline(time.Now().Add(d))
	_, data, err := conn.ReadMessage()
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		return frameSeen{}, err
	}
	dec := encoding.NewDecoder(data)
	tag, err := dec.ReadVarUint()
	if err != nil {
		return frameSeen{}, err
	}
	f := frameSeen{tag: tag, sub: -1, body: dec.RemainingBytes()}
	if tag == tagSync {
		sub, _, err := ygsync.ReadSyncMessage(f.body)
		if err != nil {
			return frameSeen{}, err
		}
		f.sub = sub
	}
	return f, nil
}

// framesBeforePong sends a Ping and returns every frame the server sent
// before the Pong. The Pong is queued after every frame queued for the peer
// before its read loop took the Ping, so a frame missing here was not queued.
func framesBeforePong(t *testing.T, conn *gws.Conn) []frameSeen {
	t.Helper()
	require.NoError(t, conn.WriteMessage(gws.BinaryMessage, joinFrame(false, "room", tagPing, nil)))
	var seen []frameSeen
	for {
		f, err := readFrameSeen(conn, 3*time.Second)
		require.NoError(t, err, "the Pong arrives")
		if f.tag == tagPong {
			return seen
		}
		seen = append(seen, f)
	}
}

func documentFrames(seen []frameSeen) []frameSeen {
	var out []frameSeen
	for _, f := range seen {
		if f.document() {
			out = append(out, f)
		}
	}
	return out
}

// joinRoom dials room and syncs doc with it: its SyncStep1, then every frame
// up to the SyncStep2 that answers it.
func joinRoom(t *testing.T, ts *httptest.Server, doc *crdt.Doc) *gws.Conn {
	t.Helper()
	conn := dial(t, ts, "room")
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.WriteMessage(gws.BinaryMessage, joinFrame(false, "room", tagSync, ygsync.EncodeSyncStep1(doc))))
	for {
		f, err := readFrameSeen(conn, 3*time.Second)
		require.NoError(t, err)
		if f.tag != tagSync {
			continue
		}
		_, err = ygsync.ApplySyncMessage(doc, f.body, nil)
		require.NoError(t, err)
		if f.sub == ygsync.MsgSyncStep2 {
			return conn
		}
	}
}

// readTextUntil reads frames, applying each sync frame to doc, until doc's
// text "t" is want.
func readTextUntil(t *testing.T, conn *gws.Conn, doc *crdt.Doc, want string) {
	t.Helper()
	for doc.GetText("t").ToString() != want {
		f, err := readFrameSeen(conn, 3*time.Second)
		require.NoError(t, err, "text %q arrives (has %q)", want, doc.GetText("t").ToString())
		if f.tag == tagSync {
			_, err = ygsync.ApplySyncMessage(doc, f.body, nil)
			require.NoError(t, err)
		}
	}
}

// textEdit appends s to doc's text "t" and returns the update it made.
func textEdit(doc *crdt.Doc, s string) []byte {
	sv := doc.StateVector()
	txt := doc.GetText("t")
	n := txt.Len()
	doc.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, n, s, nil) })
	return crdt.EncodeStateAsUpdateV1(doc, sv)
}

// returnsAtOnce fails t unless fn returns within two seconds.
func returnsAtOnce(t *testing.T, what string, fn func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		require.NoError(t, err, what)
	case <-time.After(2 * time.Second):
		t.Fatalf("%s waited for the held message", what)
	}
}

// readerClosedBeforePong sends a Ping on conn and fails t unless the server
// closes conn before it answers.
func readerClosedBeforePong(t *testing.T, conn *gws.Conn, why string) {
	t.Helper()
	require.NoError(t, conn.WriteMessage(gws.BinaryMessage, joinFrame(false, "room", tagPing, nil)))
	for {
		f, err := readFrameSeen(conn, 3*time.Second)
		if err != nil {
			var netErr interface{ Timeout() bool }
			if errors.As(err, &netErr) && netErr.Timeout() {
				t.Fatal("the reader is still open")
			}
			return // closed by the server
		}
		require.NotEqual(t, tagPong, f.tag, why)
	}
}

// Every path that queues document content for a peer asks OnPeerSend, and
// a held message reaches the peer only once its wait is closed: the relay of
// a peer's update, the answer to a SyncStep1, BroadcastUpdate, Apply's
// fan-out and an injected update. No caller waits for the hold, and the read
// loop of the peer whose update is relayed keeps reading.
func TestUnit_Server_OnPeerSend_HoldsEveryPathThatSendsDocumentContent(t *testing.T) {
	update := textEdit(crdt.New(crdt.WithClientID(7)), "x")
	paths := []struct {
		name string
		held int // the messages held: the relay skips its sender, the rest reach every peer
		send func(t *testing.T, srv *ygws.Server, writer *gws.Conn)
	}{
		{"relay", 1, func(t *testing.T, _ *ygws.Server, writer *gws.Conn) {
			sendUpdate(t, writer, update)
			// The writer's Pong follows its read loop's relay of the update,
			// and shows that loop is not waiting for the hold.
			framesBeforePong(t, writer)
		}},
		{"BroadcastUpdate", 2, func(t *testing.T, srv *ygws.Server, _ *gws.Conn) {
			returnsAtOnce(t, "BroadcastUpdate", func() error {
				return srv.BroadcastUpdate(context.Background(), "room", update)
			})
		}},
		{"Apply", 2, func(t *testing.T, srv *ygws.Server, _ *gws.Conn) {
			returnsAtOnce(t, "Apply", func() error {
				return srv.Apply(context.Background(), "room", func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
					txt := doc.GetText("t")
					transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "x", nil) })
				})
			})
		}},
		{"Inject", 2, func(t *testing.T, srv *ygws.Server, _ *gws.Conn) {
			returnsAtOnce(t, "Inject", func() error {
				return srv.Inject(context.Background(), cluster.Inbound{Room: "room", Kind: cluster.KindSync, Data: update})
			})
		}},
	}
	for _, path := range paths {
		t.Run(path.name, func(t *testing.T) {
			gate := &sendGate{}
			srv, ts := sendHookServer(t, gate, nil)
			writer := joinRoom(t, ts, crdt.New())
			readerDoc := crdt.New()
			reader := joinRoom(t, ts, readerDoc)
			gate.set(true, false)

			path.send(t, srv, writer)
			assert.Empty(t, documentFrames(framesBeforePong(t, reader)),
				"no document message reaches the reader while it is held")
			require.Equal(t, path.held, gate.held(), "the hook held the message")

			gate.releaseAll()
			readTextUntil(t, reader, readerDoc, "x")
		})
	}

	t.Run("answer to a SyncStep1", func(t *testing.T) {
		gate := &sendGate{}
		_, ts := sendHookServer(t, gate, func(s *ygws.Server) { s.OnLoadDocument = seedText("seeded") })
		gate.set(true, false)
		joinerDoc := crdt.New()
		joiner := dial(t, ts, "room")
		t.Cleanup(func() { _ = joiner.Close() })
		require.NoError(t, joiner.WriteMessage(gws.BinaryMessage, joinFrame(false, "room", tagSync, ygsync.EncodeSyncStep1(joinerDoc))))
		// The joiner's Pong follows its read loop's answer to the SyncStep1.
		assert.Empty(t, documentFrames(framesBeforePong(t, joiner)),
			"no part of the answer reaches the joiner while it is held")
		require.Equal(t, 1, gate.held(), "the hook held the answer")

		gate.releaseAll()
		readTextUntil(t, joiner, joinerDoc, "seeded")
	})
}

// Held messages reach the peer in the order they were held, each once every
// message held before it may go: a wait closed early does not let its message
// overtake one still held. Held counts the messages the peer holds.
func TestUnit_Server_OnPeerSend_HeldMessagesKeepTheirOrder(t *testing.T) {
	gate := &sendGate{}
	_, ts := sendHookServer(t, gate, nil)
	writerDoc := crdt.New(crdt.WithClientID(7))
	writer := joinRoom(t, ts, crdt.New())
	readerDoc := crdt.New()
	reader := joinRoom(t, ts, readerDoc)
	gate.set(true, false)

	updates := [][]byte{textEdit(writerDoc, "a"), textEdit(writerDoc, "b"), textEdit(writerDoc, "c")}
	for _, u := range updates {
		sendUpdate(t, writer, u)
	}
	framesBeforePong(t, writer)
	require.Equal(t, 3, gate.held())
	var helds []int
	for _, info := range gate.seen() {
		if info.Kind == ygws.PeerSendUpdate {
			helds = append(helds, info.Held)
		}
	}
	assert.Equal(t, []int{0, 1, 2}, helds, "Held counts the messages held before each")

	gate.release(2)
	assert.Empty(t, documentFrames(framesBeforePong(t, reader)), "the last message waits for the two before it")
	gate.release(1)
	assert.Empty(t, documentFrames(framesBeforePong(t, reader)), "the second message waits for the first")
	gate.release(0)

	var got [][]byte
	for len(got) < len(updates) {
		f, err := readFrameSeen(reader, 3*time.Second)
		require.NoError(t, err)
		if f.document() {
			_, u, err := ygsync.ReadSyncMessage(f.body)
			require.NoError(t, err)
			got = append(got, u)
		}
	}
	for i := range updates {
		assert.True(t, bytes.Equal(updates[i], got[i]), "update %d arrives in place", i)
	}
}

// A message the hook lets go now overtakes held ones: awareness and the Pong
// reach the peer while a document message waits.
func TestUnit_Server_OnPeerSend_AwarenessAndThePongPassAHeldMessage(t *testing.T) {
	gate := &sendGate{}
	_, ts := sendHookServer(t, gate, nil)
	writer := joinRoom(t, ts, crdt.New())
	readerDoc := crdt.New()
	reader := joinRoom(t, ts, readerDoc)
	gate.set(true, false)

	sendUpdate(t, writer, textEdit(crdt.New(crdt.WithClientID(7)), "x"))
	present := awareness.New(42)
	present.SetLocalState(map[string]any{"name": "w"})
	require.NoError(t, writer.WriteMessage(gws.BinaryMessage, joinFrame(false, "room", tagAwareness,
		encoding.EncodeBytes(func(enc *encoding.Encoder) { enc.WriteVarBytes(present.EncodeUpdate(nil)) }))))
	framesBeforePong(t, writer) // the writer's read loop relayed both

	seen := framesBeforePong(t, reader)
	assert.Empty(t, documentFrames(seen), "the update is held")
	assert.Contains(t, tagsOf(seen), tagAwareness, "the awareness update passed the held update")

	gate.releaseAll()
	readTextUntil(t, reader, readerDoc, "x")
}

// A hook that panics closes the peer it was asked about with 4205 and lets
// nothing it was asked about through: the peer's write lock is not left
// held, the server keeps serving its other peers, and Shutdown completes.
func TestUnit_Server_OnPeerSend_APanickingHookClosesThePeerAndShutdownCompletes(t *testing.T) {
	gate := &sendGate{}
	srv, ts := sendHookServer(t, gate, nil)
	writer := joinRoom(t, ts, crdt.New())
	reader := joinRoom(t, ts, crdt.New())
	gate.set(false, true)

	sendUpdate(t, writer, textEdit(crdt.New(crdt.WithClientID(7)), "x"))
	framesBeforePong(t, writer) // the writer's read loop goes on reading

	var documents int
	for {
		f, err := readFrameSeen(reader, 3*time.Second)
		if err != nil {
			var closed *gws.CloseError
			require.ErrorAs(t, err, &closed, "the reader is closed")
			assert.Equal(t, 4205, closed.Code)
			break
		}
		if f.document() {
			documents++
		}
	}
	assert.Zero(t, documents, "no document message reached the reader")

	gate.set(false, false)
	joinerDoc := crdt.New()
	joinRoom(t, ts, joinerDoc)
	assert.Equal(t, "x", joinerDoc.GetText("t").ToString(), "the server still serves its room")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	assert.NoError(t, srv.Shutdown(ctx), "Shutdown completes")
}

// A hook that does not return holds Shutdown only until Shutdown's ctx
// expires, as any other hook does: closing the connections takes no peer's
// write lock, which the hook runs under.
func TestUnit_Server_OnPeerSend_AHookThatDoesNotReturnHoldsShutdownOnlyUntilItsCtx(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	entered := make(chan struct{}, 1)
	srv := ygws.NewServer()
	srv.OnPeerSend = func(info ygws.PeerSendInfo) <-chan struct{} {
		if info.Kind == ygws.PeerSendPong {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-block
		}
		return nil
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	conn := joinRoom(t, ts, crdt.New())
	require.NoError(t, conn.WriteMessage(gws.BinaryMessage, joinFrame(false, "room", tagPing, nil)))
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the hook was not asked about the Pong")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Shutdown(ctx) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded, "Shutdown gives up when its ctx expires")
	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown outlived its ctx while the hook ran")
	}
}

// A peer closed while it holds messages is closed at once, with the code the
// embedder named, and its held messages never reach it, also when their wait
// closes after the close: releasing them then sends nothing and does not
// fault. Shutdown with messages held completes.
func TestUnit_Server_OnPeerSend_AClosedPeerDropsItsHeldMessages(t *testing.T) {
	gate := &sendGate{}
	srv := ygws.NewServer()
	srv.OnPeerSend = gate.hook
	cancels := make(chan context.CancelCauseFunc, 4)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancelCause(r.Context())
		defer cancel(nil)
		cancels <- cancel
		srv.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(ts.Close)
	writer := joinRoom(t, ts, crdt.New())
	<-cancels
	reader := joinRoom(t, ts, crdt.New())
	cancelReader := <-cancels
	gate.set(true, false)

	sendUpdate(t, writer, textEdit(crdt.New(crdt.WithClientID(7)), "x"))
	framesBeforePong(t, writer)
	require.Equal(t, 1, gate.held())

	cancelReader(closeCodeCause{code: 4412, reason: "not stored"})
	var documents int
	for {
		f, err := readFrameSeen(reader, 3*time.Second)
		if err != nil {
			var closed *gws.CloseError
			require.ErrorAs(t, err, &closed, "the reader is closed")
			assert.Equal(t, 4412, closed.Code, "the close does not wait for the held message")
			break
		}
		if f.document() {
			documents++
		}
	}
	assert.Zero(t, documents, "the held message never reached the reader")

	gate.releaseAll() // after the close: nothing to send, nothing to fault
	framesBeforePong(t, writer)

	second := joinRoom(t, ts, crdt.New())
	<-cancels
	gate.set(true, false)
	sendUpdate(t, writer, textEdit(crdt.New(crdt.WithClientID(9)), "z"))
	framesBeforePong(t, writer)
	// The closed reader may not have left the room yet; what the hook holds
	// for it is dropped, so count only what reaches the new reader.
	assert.Empty(t, documentFrames(framesBeforePong(t, second)), "the new reader holds the update")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	assert.NoError(t, srv.Shutdown(ctx), "Shutdown completes with messages held")
}

// Held messages count against PeerWriteQueueBytes as queued ones do: a peer
// whose held bytes reach its budget is closed on the next message offered,
// which the hook is then not asked about.
func TestUnit_Server_OnPeerSend_HeldBytesCountAgainstPeerWriteQueueBytes(t *testing.T) {
	gate := &sendGate{}
	_, ts := sendHookServer(t, gate, func(s *ygws.Server) { s.PeerWriteQueueBytes = 256 })
	writer := joinRoom(t, ts, crdt.New())
	reader := joinRoom(t, ts, crdt.New())
	gate.set(true, false)

	writerDoc := crdt.New(crdt.WithClientID(7))
	sendUpdate(t, writer, textEdit(writerDoc, strings.Repeat("a", 300)))
	sendUpdate(t, writer, textEdit(writerDoc, "b"))
	framesBeforePong(t, writer)
	require.Equal(t, 1, gate.held(), "the hook held the first update; the second found the reader over its budget")

	readerClosedBeforePong(t, reader, "the reader over its budget is closed before its Ping is answered")
}

// Held messages count against PeerWriteQueueSize as queued ones do: a peer
// whose held and queued messages fill its write queue is closed on the next
// message offered, so a hook that holds without end cannot grow a peer's
// memory past the queue's bound. One message short of it, the peer is served.
func TestUnit_Server_OnPeerSend_HeldMessagesCountAgainstPeerWriteQueueSize(t *testing.T) {
	const queueSize = 4
	gate := &sendGate{}
	_, ts := sendHookServer(t, gate, func(s *ygws.Server) { s.PeerWriteQueueSize = queueSize })
	writer := joinRoom(t, ts, crdt.New())
	reader := joinRoom(t, ts, crdt.New())
	gate.set(true, false)

	writerDoc := crdt.New(crdt.WithClientID(7))
	for range queueSize - 1 {
		sendUpdate(t, writer, textEdit(writerDoc, "a"))
	}
	framesBeforePong(t, writer)
	require.Equal(t, queueSize-1, gate.held())
	assert.Empty(t, documentFrames(framesBeforePong(t, reader)), "one short of the queue's size, the Pong passes the held messages")

	sendUpdate(t, writer, textEdit(writerDoc, "b"))
	framesBeforePong(t, writer)
	require.Equal(t, queueSize, gate.held())
	readerClosedBeforePong(t, reader, "the reader whose held messages fill its write queue is closed before its Ping is answered")
}

// OnPeerSend and SlowPeerResync together are refused: SlowPeerResync writes
// the room's whole state to a slow peer past its write queue, so past the hook.
func TestUnit_Server_OnPeerSend_RefusesSlowPeerResync(t *testing.T) {
	gate := &sendGate{}
	_, ts := sendHookServer(t, gate, func(s *ygws.Server) { s.SlowPeerPolicy = ygws.SlowPeerResync })
	conn, resp, err := gws.DefaultDialer.Dial(wsURL(ts, "room"), nil)
	if conn != nil {
		_ = conn.Close()
	}
	require.ErrorIs(t, err, gws.ErrBadHandshake)
	require.NotNil(t, resp)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

type sendHookContextKey struct{}

// sendHookWho is the name the connection a message is for was dialled with
// (whoServer), read from the hook's Context.
func sendHookWho(info ygws.PeerSendInfo) string {
	if info.Context == nil {
		return ""
	}
	who, _ := info.Context.Value(sendHookContextKey{}).(string)
	return who
}

// whoServer serves a Hocuspocus-framed server whose OnPeerSend is gate's
// hook, naming each connection on its request context by the who it dials
// with, and keeping each connection's cancel by that name.
type whoServer struct {
	srv     *ygws.Server
	ts      *httptest.Server
	mu      sync.Mutex
	cancels map[string]context.CancelCauseFunc
}

func newWhoServer(t *testing.T, hook ygws.PeerSendHook) *whoServer {
	t.Helper()
	ws := &whoServer{srv: ygws.NewServer(), cancels: map[string]context.CancelCauseFunc{}}
	ws.srv.HocuspocusFraming = true
	ws.srv.OnPeerSend = hook
	ws.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who := r.URL.Query().Get("who")
		ctx, cancel := context.WithCancelCause(context.WithValue(r.Context(), sendHookContextKey{}, who))
		defer cancel(nil)
		ws.mu.Lock()
		ws.cancels[who] = cancel
		ws.mu.Unlock()
		ws.srv.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(ws.ts.Close)
	return ws
}

// join dials the room as who and drains its handshake.
func (ws *whoServer) join(t *testing.T, who string) *gws.Conn {
	t.Helper()
	conn, _, err := gws.DefaultDialer.Dial(wsURL(ws.ts, "room")+"?who="+who, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	hpDrainHandshake(t, conn, "room", crdt.New())
	return conn
}

func (ws *whoServer) cancel(who string, cause error) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.cancels[who](cause)
}

// hpSendUpdate sends update as a Hocuspocus Sync Update.
func hpSendUpdate(t *testing.T, conn *gws.Conn, update []byte) {
	t.Helper()
	hpSend(t, conn, "room", tagSync, encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(ygsync.MsgUpdate)
		enc.WriteVarBytes(update)
	}))
}

// hpFramesBeforePong sends a Hocuspocus Ping and returns every frame the
// server sent before the Pong.
func hpFramesBeforePong(t *testing.T, conn *gws.Conn) []frameSeen {
	t.Helper()
	hpSend(t, conn, "room", tagPing, nil)
	var seen []frameSeen
	for {
		f, err := hpReadSeen(conn, 3*time.Second)
		require.NoError(t, err, "the Pong arrives")
		if f.tag == tagPong {
			return seen
		}
		seen = append(seen, f)
	}
}

// hpReadSeen reads one Hocuspocus frame for "room" within d.
func hpReadSeen(conn *gws.Conn, d time.Duration) (frameSeen, error) {
	tag, body, err := hpRead(conn, "room", d)
	if err != nil {
		return frameSeen{}, err
	}
	f := frameSeen{tag: tag, sub: -1, body: body}
	if tag == tagSync {
		sub, _, err := ygsync.ReadSyncMessage(body)
		if err != nil {
			return frameSeen{}, err
		}
		f.sub = sub
	}
	return f, nil
}

// The hook is told each message's room, document, peer, connection context,
// kind and length. The connect frames are not offered, and the answer to a
// SyncStep1 is offered once.
func TestUnit_Server_OnPeerSend_TellsTheHookWhatEachMessageIs(t *testing.T) {
	gate := &sendGate{}
	ws := newWhoServer(t, gate.hook)
	writer := ws.join(t, "writer")
	ws.join(t, "reader")

	hpSendUpdate(t, writer, textEdit(crdt.New(crdt.WithClientID(7)), "x"))
	hpFramesBeforePong(t, writer)

	byWho := map[string][]ygws.PeerSendKind{}
	origins := map[string]any{}
	var doc *crdt.Doc
	for _, info := range gate.seen() {
		who := sendHookWho(info)
		require.NotEmpty(t, who, "the hook gets the connection's context")
		assert.Equal(t, "room", info.Room)
		require.NotNil(t, info.Doc)
		if doc == nil {
			doc = info.Doc
		}
		assert.Same(t, doc, info.Doc, "the room's one document")
		assert.Positive(t, info.Bytes)
		assert.Zero(t, info.Held)
		if o, ok := origins[who]; ok {
			// By identity (Same): a deep comparison would read the live peer.
			assert.Same(t, o, info.Origin, "one origin per peer")
		}
		origins[who] = info.Origin
		byWho[who] = append(byWho[who], info.Kind)
	}
	assert.NotSame(t, origins["writer"], origins["reader"], "each peer is its own origin")
	assert.Equal(t, []ygws.PeerSendKind{ygws.PeerSendSyncStep2, ygws.PeerSendSyncStatus, ygws.PeerSendPong}, byWho["writer"],
		"the writer: its SyncStep1's answer, its update's SyncStatus, its Pong; not the connect SyncStep1")
	assert.Equal(t, []ygws.PeerSendKind{ygws.PeerSendSyncStep2, ygws.PeerSendUpdate}, byWho["reader"],
		"the reader: its SyncStep1's answer, the relayed update")
}

// A SyncStatus is offered to the hook like a document message, and a held
// one keeps its place among the messages held for its peer: a document
// message held after it waits for it, and it reaches the peer first. The
// peer's Ping is answered while both are held.
func TestUnit_Server_OnPeerSend_ASyncStatusIsHeldInOrderWithDocumentMessages(t *testing.T) {
	gate := &sendGate{statuses: true}
	ws := newWhoServer(t, gate.hook)
	a := ws.join(t, "a")
	b := ws.join(t, "b")
	gate.set(true, false)

	hpSendUpdate(t, a, textEdit(crdt.New(crdt.WithClientID(7)), "a"))
	hpFramesBeforePong(t, a) // a's SyncStatus is offered before its Pong
	update := textEdit(crdt.New(crdt.WithClientID(8)), "b")
	hpSendUpdate(t, b, update)
	hpFramesBeforePong(t, b) // b's update is relayed to a before b's Pong

	status, relayed := gate.heldIndex("a", ygws.PeerSendSyncStatus), gate.heldIndex("a", ygws.PeerSendUpdate)
	require.GreaterOrEqual(t, status, 0, "a's SyncStatus is held")
	require.Greater(t, relayed, status, "b's update is held for a after it")
	assert.Empty(t, hpFramesBeforePong(t, a), "a gets its Pong and nothing held")

	gate.release(relayed)
	assert.Empty(t, hpFramesBeforePong(t, a), "the update waits for the SyncStatus held before it")

	gate.release(status)
	var got []frameSeen
	for len(got) < 2 {
		f, err := hpReadSeen(a, 3*time.Second)
		require.NoError(t, err)
		got = append(got, f)
	}
	assert.Equal(t, tagSyncStatus, got[0].tag, "the SyncStatus first")
	assert.Equal(t, []byte{1}, got[0].body, "applied")
	require.True(t, got[1].document(), "then the update")
	_, u, err := ygsync.ReadSyncMessage(got[1].body)
	require.NoError(t, err)
	assert.Equal(t, update, u)
}

// A peer closed while its SyncStatus is held gets the close and never the
// SyncStatus, also when the hold is released after the close.
func TestUnit_Server_OnPeerSend_ACloseDropsAHeldSyncStatus(t *testing.T) {
	gate := &sendGate{statuses: true}
	ws := newWhoServer(t, gate.hook)
	a := ws.join(t, "a")
	gate.set(true, false)

	hpSendUpdate(t, a, textEdit(crdt.New(crdt.WithClientID(7)), "a"))
	assert.Empty(t, hpFramesBeforePong(t, a))
	require.GreaterOrEqual(t, gate.heldIndex("a", ygws.PeerSendSyncStatus), 0, "a's SyncStatus is held")

	ws.cancel("a", closeCodeCause{code: 4412, reason: "not stored"})
	var statuses int
	for {
		f, err := hpReadSeen(a, 3*time.Second)
		if err != nil {
			var closed *gws.CloseError
			require.ErrorAs(t, err, &closed, "a is closed")
			assert.Equal(t, 4412, closed.Code)
			break
		}
		if f.tag == tagSyncStatus {
			statuses++
		}
	}
	assert.Zero(t, statuses, "the held SyncStatus never reached a")
	gate.releaseAll() // after the close: nothing to send, nothing to fault

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	assert.NoError(t, ws.srv.Shutdown(ctx))
}

// holdFirst is an OnPeerSend that holds the first message of kind k for the
// connection named who, on release, and lets every other message go now.
func holdFirst(who string, k ygws.PeerSendKind, release <-chan struct{}) ygws.PeerSendHook {
	var mu sync.Mutex
	held := false
	return func(info ygws.PeerSendInfo) <-chan struct{} {
		mu.Lock()
		defer mu.Unlock()
		if held || info.Kind != k || sendHookWho(info) != who {
			return nil
		}
		held = true
		return release
	}
}

// sendAwarenessAs sends an awareness update for a client of its own on conn.
func sendAwarenessAs(t *testing.T, conn *gws.Conn, clientID uint64) {
	t.Helper()
	present := awareness.New(clientID)
	present.SetLocalState(map[string]any{"name": "b"})
	hpSend(t, conn, "room", tagAwareness, encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarBytes(present.EncodeUpdate(nil))
	}))
}

func tagsOf(seen []frameSeen) []uint64 {
	tags := make([]uint64, 0, len(seen))
	for _, f := range seen {
		tags = append(tags, f.tag)
	}
	return tags
}

// A message the hook lets go now does not overtake the peer's held messages
// unless it is awareness, a Pong or an Auth answer: a SyncStatus keeps its
// place behind a held SyncStatus or a held document message, so a client
// still reads the answers in the order of the frames they answer. Awareness
// and the Pong pass.
func TestUnit_Server_OnPeerSend_ALetGoMessageKeepsItsPlaceBehindHeldOnes(t *testing.T) {
	t.Run("behind a held SyncStatus", func(t *testing.T) {
		release := make(chan struct{})
		ws := newWhoServer(t, holdFirst("a", ygws.PeerSendSyncStatus, release))
		a := ws.join(t, "a")
		b := ws.join(t, "b")

		hpSendUpdate(t, a, textEdit(crdt.New(crdt.WithClientID(7)), "a")) // answered 1, held
		hpSendUpdate(t, a, []byte{1})                                     // does not decode: answered 0, let go
		sendAwarenessAs(t, b, 42)
		hpFramesBeforePong(t, b) // b's awareness is relayed to a before b's Pong
		seen := hpFramesBeforePong(t, a)
		assert.NotContains(t, tagsOf(seen), tagSyncStatus, "the second SyncStatus waits for the first")
		assert.Contains(t, tagsOf(seen), tagAwareness, "awareness passes")

		close(release)
		var statuses [][]byte
		for len(statuses) < 2 {
			f, err := hpReadSeen(a, 3*time.Second)
			require.NoError(t, err)
			if f.tag == tagSyncStatus {
				statuses = append(statuses, f.body)
			}
		}
		assert.Equal(t, [][]byte{{1}, {0}}, statuses, "the answers in the order of their frames")
	})

	t.Run("behind a held document message", func(t *testing.T) {
		release := make(chan struct{})
		ws := newWhoServer(t, holdFirst("a", ygws.PeerSendUpdate, release))
		a := ws.join(t, "a")
		b := ws.join(t, "b")

		update := textEdit(crdt.New(crdt.WithClientID(8)), "b")
		hpSendUpdate(t, b, update)
		hpFramesBeforePong(t, b) // b's update is relayed to a, and held, before b's Pong
		hpSendUpdate(t, a, textEdit(crdt.New(crdt.WithClientID(7)), "a"))
		seen := hpFramesBeforePong(t, a)
		assert.Empty(t, seen, "a's SyncStatus waits behind the held update; the Pong passes")

		close(release)
		var got []frameSeen
		for len(got) < 2 {
			f, err := hpReadSeen(a, 3*time.Second)
			require.NoError(t, err)
			got = append(got, f)
		}
		require.True(t, got[0].document(), "the held update first")
		_, u, err := ygsync.ReadSyncMessage(got[0].body)
		require.NoError(t, err)
		assert.Equal(t, update, u)
		assert.Equal(t, tagSyncStatus, got[1].tag, "then a's SyncStatus")
	})
}

// A relayed frame is the sender's bytes, and an overlong sub-type still names a
// document message.
func TestUnit_Server_OnPeerSend_HoldsAnOverlongDocumentMessage(t *testing.T) {
	for _, tc := range []struct {
		name string
		tag  uint64
		sub  byte
	}{
		{"Update", tagSync, 2},
		{"SyncStep2", tagSync, 1},
		{"SyncReply SyncStep2", 4, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := &sendGate{}
			_, ts := sendHookServer(t, gate, nil)
			w := joinRoom(t, ts, crdt.New())
			r := joinRoom(t, ts, crdt.New())
			framesBeforePong(t, r)
			gate.set(true, false)
			msg := ygsync.EncodeUpdate(textEdit(crdt.New(crdt.WithClientID(7)), "x"))
			msg = append([]byte{tc.sub | 0x80, 0x00}, msg[1:]...)
			require.NoError(t, w.WriteMessage(gws.BinaryMessage, joinFrame(false, "room", tc.tag, msg)))
			framesBeforePong(t, w)
			require.Empty(t, documentFrames(framesBeforePong(t, r)))
			require.Positive(t, gate.held())
		})
	}
}
