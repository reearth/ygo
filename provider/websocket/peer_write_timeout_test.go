package websocket_test

import (
	"context"
	"net"
	"net/http/httptest"
	"strings"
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
// that a peer whose write passes Server.PeerWriteTimeout is dropped at that
// deadline: not before it, and not at the 10 s default. Each deadline plus the
// margin stays under the default, and the 2.5 s one is past the one-second
// bound on the close frame for a cancelled request context, so a drop at
// either of those fails a case.
//
// As in TestInteg_WriterExit_TimedOutWriteTearsDownPeer, the client never
// reads the unbuffered net.Pipe, so the server's first write blocks until its
// deadline, and the client keeps sending, so only a closed connection ends the
// peer's read loop.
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

// TestInteg_PeerWriteTimeout_LetsASteadySlowReaderTakeTheRoomState checks that
// a reader that never stops, but needs longer than the deadline for the room's
// state, is cut off under a short deadline and served under a long one.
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

			dialer := pipeDialer(ln)
			pipe := dialer.NetDial
			dialer.NetDial = func(network, addr string) (net.Conn, error) {
				conn, err := pipe(network, addr)
				return pacedConn{conn}, err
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
		})
	}
}
