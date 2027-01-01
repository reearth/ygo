package websocket_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"crypto/tls"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/encoding"
	ygws "github.com/reearth/ygo/provider/websocket"
	ygsync "github.com/reearth/ygo/sync"
)

// refused connects a peer that never answers a close, and has it refused.
func refused(t *testing.T, ts *httptest.Server, room string) *gws.Conn {
	t.Helper()
	conn := dial(t, ts, room)
	conn.SetCloseHandler(func(int, string) error { return nil })
	doc := crdt.New(crdt.WithClientID(2))
	drainHandshake(t, conn, doc)
	sendSync(t, conn, ygsync.EncodeUpdate(textUpdate(doc, "refused")))
	readClose(t, conn)
	return conn
}

// CloseRoom and Shutdown do not wait for a peer that does not answer its close.
func TestInteg_CloseHandshake_CloseRoomAndShutdownDoNotWaitForIt(t *testing.T) {
	t.Parallel()
	var srv *ygws.Server
	ts := refusingServer(t, nil, func(s *ygws.Server) { srv = s })

	refused(t, ts, "room")
	start := time.Now()
	require.NoError(t, srv.CloseRoom("room", true))
	assert.Less(t, time.Since(start), ygws.CloseHandshakeTimeout/2, "CloseRoom")

	refused(t, ts, "other")
	// Broken framing ends the wait and leaves the socket lingering.
	lingering := refused(t, ts, "third")
	_, err := lingering.NetConn().Write([]byte{0xff, 0xff})
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	start = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), closeReadWait)
	defer cancel()
	require.NoError(t, srv.Shutdown(ctx))
	assert.Less(t, time.Since(start), ygws.CloseHandshakeTimeout/2, "Shutdown")
}

// A socket that lingers after its peer left the room counts towards
// MaxConnections until it is closed.
func TestInteg_CloseHandshake_ALingeringSocketHoldsItsConnectionSlot(t *testing.T) {
	t.Parallel()
	left := make(chan struct{}, 2)
	ts := refusingServer(t, nil, func(s *ygws.Server) {
		s.MaxConnections = 1
		s.OnPeerLeave = func(context.Context, ygws.PeerInfo) { left <- struct{}{} }
	})
	conn := refused(t, ts, "room")
	_, err := conn.NetConn().Write([]byte{0xff, 0xff})
	require.NoError(t, err)
	<-left
	time.Sleep(50 * time.Millisecond)

	_, resp, err := gws.DefaultDialer.Dial(wsURL(ts, "room"), nil)
	require.Error(t, err, "the lingering socket must hold the only slot")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

	_ = conn.Close()
	require.Eventually(t, func() bool {
		c, _, err := gws.DefaultDialer.Dial(wsURL(ts, "room"), nil)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "the slot must come back")
}

// The wait is the closing handshake's also when the close is decided before the
// read loop sets its first deadline.
func TestInteg_CloseHandshake_ACloseAtConnectIsNotHeldForHandshakeTimeout(t *testing.T) {
	t.Parallel()
	srv := ygws.NewServer()
	srv.HandshakeTimeout = time.Minute
	srv.OnPeerSend = func(ygws.PeerSendInfo) <-chan struct{} { panic("hook") }
	srv.OnPeerJoin = func(context.Context, ygws.PeerInfo) {
		_ = srv.BroadcastUpdate(context.Background(), "room", textUpdate(crdt.New(), "x"))
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	t.Cleanup(func() { shutdownServer(srv) })
	for range 20 {
		conn := dial(t, ts, "room")
		conn.SetCloseHandler(func(int, string) error { return nil })
		go func() {
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
	}
	assert.Eventually(t, func() bool { _, n := ygws.PeerQueuedBytes(srv, "room"); return n == 0 },
		ygws.CloseHandshakeTimeout+5*time.Second, 50*time.Millisecond, "peers held past the closing handshake")
}

// A close for a bound on waiting answers reaches a peer that is still sending.
func TestInteg_CloseHandshake_AckLimitCloseWaitsForTheAnswer(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := ygws.NewServerWithPersistence(blockedStore{release})
	srv.HocuspocusFraming, srv.StoredAck = true, true
	srv.MaxPendingAcks = 1
	srv.AckLimitClose = ygws.PeerClose{Code: refusalCode, Reason: refusalReason}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	t.Cleanup(func() { shutdownServer(srv) })
	t.Cleanup(func() { close(release) })

	conn := dial(t, ts, "room")
	conn.SetCloseHandler(func(int, string) error { return nil })
	doc := crdt.New(crdt.WithClientID(2))
	for _, s := range []string{"a", "b", "c"} {
		hpSend(t, conn, "room", tagSync, ygsync.EncodeUpdate(textUpdate(doc, s)))
	}
	readClose(t, conn)
	requireStillOpen(t, conn)
}

type blockedStore struct{ release chan struct{} }

func (blockedStore) LoadDoc(string) ([]byte, error) { return nil, nil }
func (b blockedStore) StoreUpdate(string, []byte) error {
	<-b.release
	return nil
}

// A frame over MaxMessageBytes is answered with 1009 and the same linger.
func TestInteg_CloseHandshake_AnOversizedFrameDoesNotResetThePeer(t *testing.T) {
	t.Parallel()
	ts := refusingServer(t, nil, func(s *ygws.Server) { s.MaxMessageBytes = 64 << 10 })
	conn := dial(t, ts, "room")
	drainHandshake(t, conn, crdt.New())
	require.NoError(t, conn.WriteMessage(gws.BinaryMessage, make([]byte, 8<<20)), "the server must not reset the peer")
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(closeReadWait)))
	var err error
	for err == nil {
		_, _, err = conn.ReadMessage()
	}
	require.True(t, gws.IsCloseError(err, gws.CloseMessageTooBig), "got %v", err)
}

// requireStillOpen requires the server to keep reading conn after its close.
func requireStillOpen(t *testing.T, conn *gws.Conn) {
	t.Helper()
	require.NoError(t, conn.NetConn().SetReadDeadline(time.Now().Add(300*time.Millisecond)))
	_, err := conn.NetConn().Read(make([]byte, 1))
	require.True(t, err != nil && isTimeout(err), "the server closed the socket without waiting: %v", err)
}

// Over TLS a peer still reading when the wait ends also gets the code.
func TestInteg_CloseHandshake_TLS(t *testing.T) {
	t.Parallel()
	var refusals atomic.Int32
	srv := ygws.NewServerWithPersistence(storedDoc(textState(1 << 20)))
	srv.OnPeerUpdate = func(ygws.PeerUpdateInfo, func() error) error {
		refusals.Add(1)
		return &ygws.PeerClose{Code: refusalCode, Reason: refusalReason}
	}
	ts := httptest.NewUnstartedServer(srv)
	ts.Config.ErrorLog = nil
	ts.StartTLS()
	t.Cleanup(ts.Close)
	t.Cleanup(func() { shutdownServer(srv) })
	d := gws.Dialer{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // test server
	conn, _, err := d.Dial("wss"+strings.TrimPrefix(ts.URL, "https")+"/room", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	doc := crdt.New(crdt.WithClientID(2))
	sendSync(t, conn, ygsync.EncodeSyncStep1(doc))
	sendSync(t, conn, ygsync.EncodeUpdate(textUpdate(doc, "refused")))
	requireCloseWhileSendingAfter(t, conn, ygws.CloseHandshakeTimeout+time.Second)
	_, err = conn.NetConn().Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
	require.EqualValues(t, 1, refusals.Load())
}

// A peer whose read loop is blocked in a hook is still closed.
func TestInteg_CloseHandshake_ABlockedHookDoesNotKeepTheSocketOpen(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	srv := ygws.NewServer()
	srv.OnPeerUpdate = func(ygws.PeerUpdateInfo, func() error) error {
		close(entered)
		<-release
		return nil
	}
	ts, cancels := cancellable(t, srv)
	t.Cleanup(func() { close(release) })

	conn := dial(t, ts, "room")
	doc := crdt.New(crdt.WithClientID(2))
	sendSync(t, conn, ygsync.EncodeUpdate(textUpdate(doc, "x")))
	<-entered
	(<-cancels)(closeCodeCause{code: refusalCode, reason: refusalReason})
	readClose(t, conn)
	requireServerCloses(t, conn)
}

// An ack check that holds the peer's answers for long does not keep the socket
// of a peer that never answers its close open.
func TestInteg_CloseHandshake_ABlockedAckCheckDoesNotKeepTheSocketOpen(t *testing.T) {
	t.Parallel()
	for name, refuse := range map[string]bool{"refused": true, "cancelled": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := ygws.NewServer()
			srv.OnPeerUpdate = func(ygws.PeerUpdateInfo, func() error) error {
				return &ygws.PeerClose{Code: refusalCode, Reason: refusalReason}
			}
			ts, cancels := cancellable(t, srv)
			conn := dial(t, ts, "room")
			conn.SetCloseHandler(func(int, string) error { return nil })
			doc := crdt.New(crdt.WithClientID(2))
			drainHandshake(t, conn, doc)
			t.Cleanup(ygws.HoldPeerAcks(srv, "room"))

			if refuse {
				sendSync(t, conn, ygsync.EncodeUpdate(textUpdate(doc, "x")))
			} else {
				(<-cancels)(closeCodeCause{code: refusalCode, reason: refusalReason})
			}
			readClose(t, conn)
			requireServerCloses(t, conn)
		})
	}
}

// An update whose last bytes arrive after the server closed its peer is dropped.
func TestInteg_CloseHandshake_AFrameHalfReadAtTheCloseIsDropped(t *testing.T) {
	t.Parallel()
	var updates atomic.Int32
	srv := ygws.NewServer()
	srv.OnPeerUpdate = func(_ ygws.PeerUpdateInfo, apply func() error) error {
		updates.Add(1)
		return apply()
	}
	reads := &readWatch{}
	ts, cancels := cancellable(t, srv, reads)
	conn := dial(t, ts, "room")
	conn.SetCloseHandler(func(int, string) error { return nil })
	doc := crdt.New(crdt.WithClientID(2))
	drainHandshake(t, conn, doc)

	payload := encoding.EncodeBytes(func(enc *encoding.Encoder) {
		enc.WriteVarUint(0) // msgSync
		enc.WriteRaw(ygsync.EncodeUpdate(textUpdate(doc, "late")))
	})
	require.Less(t, len(payload), 126)
	const last = 1
	// FIN and binary, masked with a key of zero bytes.
	frame := append([]byte{0x82, 0x80 | byte(len(payload)), 0, 0, 0, 0}, payload...)
	insideFrame := reads.waitAfter(frame[:len(frame)-last])
	_, err := conn.NetConn().Write(frame[:len(frame)-last])
	require.NoError(t, err)
	select {
	case <-insideFrame:
	case <-time.After(closeReadWait):
		t.Fatal("the server did not read the frame")
	}
	(<-cancels)(closeCodeCause{code: refusalCode, reason: refusalReason})
	readClose(t, conn)
	_, err = conn.NetConn().Write(frame[len(frame)-last:])
	require.NoError(t, err)
	require.NoError(t, conn.WriteControl(gws.CloseMessage,
		gws.FormatCloseMessage(gws.CloseNormalClosure, ""), time.Now().Add(closeReadWait)))
	requireServerCloses(t, conn)
	assert.Zero(t, updates.Load(), "an update from a closed peer reached the room")
}

// A peer that never answers its close is cut off on time also when its teardown
// is blocked in a hook.
func TestInteg_CloseHandshake_ABlockedLeaveHookDoesNotKeepTheSocketOpen(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	ts := refusingServer(t, nil, func(s *ygws.Server) {
		s.OnPeerLeave = func(context.Context, ygws.PeerInfo) { <-release }
	})
	t.Cleanup(func() { close(release) })
	requireServerCloses(t, refused(t, ts, "room"))
}

// readWatch is a listener that tells when a connection's owner, having read
// given bytes, comes back for more.
type readWatch struct {
	net.Listener
	mu    sync.Mutex
	want  []byte
	after chan struct{}
}

func (w *readWatch) waitAfter(want []byte) <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.want, w.after = want, make(chan struct{})
	return w.after
}

func (w *readWatch) Accept() (net.Conn, error) {
	c, err := w.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &watchedConn{Conn: c, watch: w}, nil
}

type watchedConn struct {
	net.Conn
	watch *readWatch
	read  []byte
}

func (c *watchedConn) Read(p []byte) (int, error) {
	w := c.watch
	w.mu.Lock()
	if w.want != nil && bytes.HasSuffix(c.read, w.want) {
		w.want = nil
		close(w.after)
	}
	w.mu.Unlock()
	n, err := c.Conn.Read(p)
	w.mu.Lock()
	c.read = append(c.read, p[:n]...)
	w.mu.Unlock()
	return n, err
}

// cancellable serves srv, through reads when given, and hands over each
// connection's cancel.
func cancellable(t *testing.T, srv *ygws.Server, reads ...*readWatch) (*httptest.Server, <-chan context.CancelCauseFunc) {
	t.Helper()
	cancels := make(chan context.CancelCauseFunc, 1)
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancelCause(r.Context())
		defer cancel(nil)
		cancels <- cancel
		srv.ServeHTTP(w, r.WithContext(ctx))
	}))
	for _, w := range reads {
		w.Listener = ts.Listener
		ts.Listener = w
	}
	ts.Start()
	t.Cleanup(ts.Close)
	t.Cleanup(func() { shutdownServer(srv) })
	return ts, cancels
}
