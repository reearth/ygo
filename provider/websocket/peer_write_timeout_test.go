package websocket_test

import (
	"context"
	"fmt"
	"net"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/reearth/ygo/crdt"
	"github.com/reearth/ygo/encoding"
	ygws "github.com/reearth/ygo/provider/websocket"
	ygsync "github.com/reearth/ygo/sync"
)

// TestInteg_PeerWriteTimeout_DropsASlowReaderAtTheConfiguredDeadline checks
// that a peer that reads nothing is dropped at the deadline set, neither before
// it nor at the 10 s default.
func TestInteg_PeerWriteTimeout_DropsASlowReaderAtTheConfiguredDeadline(t *testing.T) {
	t.Parallel()
	// The margin covers scheduling: the peer is torn down once the write
	// has failed and the read loop has seen the closed connection.
	const margin = 3 * time.Second

	for _, c := range []struct {
		name    string
		timeout time.Duration
	}{
		{name: "500ms", timeout: 500 * time.Millisecond},
		{name: "2.5s", timeout: 2500 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if c.timeout+margin >= ygws.DefaultPeerWriteTimeout {
				t.Fatalf("a bound of %s does not separate the configured deadline from the %s default",
					c.timeout+margin, ygws.DefaultPeerWriteTimeout)
			}

			srv := ygws.NewServer()
			srv.PeerWriteTimeout = c.timeout
			lastPeer := make(chan struct{}, 1)
			srv.OnLastPeer = func(_ context.Context, _ string) {
				select {
				case lastPeer <- struct{}{}:
				default:
				}
			}

			ln := newPipeListener()
			ts := httptest.NewUnstartedServer(srv)
			ts.Listener = ln
			ts.Start()
			defer ts.Close()

			start := time.Now()
			conn, _, err := pipeDialer(ln).Dial("ws://pipe/write-deadline-room", nil)
			require.NoError(t, err)
			defer conn.Close()

			// The client never reads, so the server's first write blocks
			// until its deadline, while these frames keep the read side
			// busy without overflowing the write queue.
			step1 := encoding.EncodeBytes(func(enc *encoding.Encoder) {
				enc.WriteVarUint(0) // outer msgSync
				enc.WriteRaw(ygsync.EncodeSyncStep1(crdt.New()))
			})
			stop := make(chan struct{})
			defer close(stop)
			go func() {
				tick := time.NewTicker(250 * time.Millisecond)
				defer tick.Stop()
				for {
					if err := conn.WriteMessage(gws.BinaryMessage, step1); err != nil {
						return
					}
					select {
					case <-stop:
						return
					case <-tick.C:
					}
				}
			}()

			select {
			case <-lastPeer:
				took := time.Since(start)
				if took < c.timeout {
					t.Fatalf("the peer was dropped %s after connect, before its %s deadline",
						took.Round(time.Millisecond), c.timeout)
				}
				t.Logf("peer dropped %s after connect, deadline %s",
					took.Round(time.Millisecond), c.timeout)
			case <-time.After(c.timeout + margin):
				t.Fatalf("a reader that took no frame was not dropped within %s of its %s deadline (the default is %s)",
					margin, c.timeout, ygws.DefaultPeerWriteTimeout)
			}
		})
	}
}

// pacedConn is a client connection that takes at most 32 KiB every 100 ms.
type pacedConn struct{ net.Conn }

func (c pacedConn) Read(b []byte) (int, error) {
	time.Sleep(100 * time.Millisecond)
	return c.Conn.Read(b[:min(len(b), 32<<10)])
}

// deadlineConn records the longest write deadline set on a server connection.
type deadlineConn struct {
	net.Conn
	longest *atomic.Int64
}

func (c deadlineConn) SetWriteDeadline(t time.Time) error {
	if left := int64(time.Until(t)); left > c.longest.Load() {
		c.longest.Store(left)
	}
	return c.Conn.SetWriteDeadline(t)
}

// TestInteg_PeerWriteTimeout_LetsASteadySlowReaderTakeTheRoomState checks that
// a reader that never stops, but needs longer than a short deadline for the
// room's state, gets it under one past the 10 s default.
func TestInteg_PeerWriteTimeout_LetsASteadySlowReaderTakeTheRoomState(t *testing.T) {
	t.Parallel()
	const stateBytes = 512 << 10 // 1.6 s at the reader's pace
	for _, c := range []struct {
		name    string
		timeout time.Duration
		served  bool
	}{
		{name: "500ms", timeout: 500 * time.Millisecond},
		{name: "60s", timeout: time.Minute, served: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			srv := ygws.NewServer()
			srv.PeerWriteTimeout = c.timeout
			srv.OnLoadDocument = func(_ context.Context, _ string, doc *crdt.Doc) error {
				text := doc.GetText("t")
				doc.Transact(func(txn *crdt.Transaction) {
					text.Insert(txn, 0, strings.Repeat("x", stateBytes), nil)
				})
				return nil
			}

			ln := newPipeListener()
			ts := httptest.NewUnstartedServer(srv)
			ts.Listener = ln
			ts.Start()
			defer ts.Close()

			var longest atomic.Int64
			dialer := pipeDialer(ln)
			dialer.NetDial = func(_, _ string) (net.Conn, error) {
				server, client := net.Pipe()
				ln.ch <- deadlineConn{server, &longest}
				return pacedConn{client}, nil
			}
			conn, _, err := dialer.Dial("ws://pipe/slow-link-room", nil)
			require.NoError(t, err)
			defer conn.Close()

			go func() {
				_ = conn.WriteMessage(gws.BinaryMessage, encoding.EncodeBytes(func(enc *encoding.Encoder) {
					enc.WriteVarUint(0) // outer msgSync
					enc.WriteRaw(ygsync.EncodeSyncStep1(crdt.New()))
				}))
			}()

			served := false
			for !served {
				var msg []byte
				if _, msg, err = conn.ReadMessage(); err != nil {
					break
				}
				served = len(msg) >= stateBytes
			}
			require.Equal(t, c.served, served, "read ended with %v", err)
			require.InDelta(t, c.timeout, longest.Load(), float64(c.timeout)/10, "the deadline set on the connection")
		})
	}
}

// servePipe serves srv over unbuffered pipes, so a server write blocks until
// the client reads, and returns a connection and a channel told of OnLastPeer.
func servePipe(t *testing.T, srv *ygws.Server) (*gws.Conn, <-chan struct{}) {
	t.Helper()
	lastPeer := make(chan struct{}, 1)
	srv.OnLastPeer = func(context.Context, string) { lastPeer <- struct{}{} }
	ln := newPipeListener()
	ts := httptest.NewUnstartedServer(srv)
	ts.Listener = ln
	ts.Start()
	t.Cleanup(ts.Close)
	conn, _, err := pipeDialer(ln).Dial("ws://pipe/room", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn, lastPeer
}

// refuseUpdates is an OnPeerUpdate hook that refuses every update.
func refuseUpdates(ygws.PeerUpdateInfo, func() error) error {
	return &ygws.PeerClose{Code: 4401, Reason: "refused"}
}

// TestInteg_PeerWriteTimeout_DepartedPeerLeavesAtOnce checks that a peer that
// closes while a write to it is stuck does not stay until the write times out,
// even with a close frame of the server's queued behind that write.
func TestInteg_PeerWriteTimeout_DepartedPeerLeavesAtOnce(t *testing.T) {
	t.Parallel()
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused %t", refused), func(t *testing.T) {
			t.Parallel()
			srv := ygws.NewServer()
			srv.PeerWriteTimeout = time.Minute
			srv.OnPeerUpdate = refuseUpdates
			conn, lastPeer := servePipe(t, srv)

			// One byte of the server's first write, which is stuck from here on.
			_, err := conn.NetConn().Read(make([]byte, 1))
			require.NoError(t, err)
			if refused {
				sendUpdate(t, conn, textUpdate(crdt.New(), "x"))
			}
			require.NoError(t, conn.WriteControl(gws.CloseMessage,
				gws.FormatCloseMessage(gws.CloseNormalClosure, ""), time.Now().Add(time.Second)))
			select {
			case <-lastPeer:
			case <-time.After(5 * time.Second): // the reply to the close frame waits 1 s
				t.Fatal("a peer that closed its connection is still in the room")
			}
		})
	}
}

// TestInteg_PeerWriteTimeout_LimitsTheCloseFrame checks that a refused peer that
// does not read its close frame is dropped at the deadline set.
func TestInteg_PeerWriteTimeout_LimitsTheCloseFrame(t *testing.T) {
	t.Parallel()
	const timeout, margin = 500 * time.Millisecond, 3 * time.Second
	srv := ygws.NewServer()
	srv.PeerWriteTimeout = timeout
	srv.OnPeerUpdate = refuseUpdates
	conn, lastPeer := servePipe(t, srv)

	_, _, err := conn.ReadMessage() // the handshake, so that only the close frame is left to write
	require.NoError(t, err)
	start := time.Now()
	sendUpdate(t, conn, textUpdate(crdt.New(), "x"))
	select {
	case <-lastPeer:
		require.GreaterOrEqual(t, time.Since(start), timeout)
	case <-time.After(timeout + margin):
		t.Fatalf("a peer that did not read its close frame is still in the room %s after the refusal", timeout+margin)
	}
}
