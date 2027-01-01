package websocket

import (
	"crypto/tls"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Shutdown ends a linger whose half-close is blocked on a peer that reads
// nothing.
func TestUnit_Linger_ShutdownInterruptsABlockedHalfClose(t *testing.T) {
	ts := httptest.NewUnstartedServer(nil)
	ts.StartTLS() // for its certificate
	defer ts.Close()
	client, server := net.Pipe() // a write blocks until it is read
	defer func() { _ = client.Close() }()
	srv := tls.Server(server, &tls.Config{Certificates: ts.TLS.Certificates, MaxVersion: tls.VersionTLS12}) //nolint:gosec // test server
	peer := tls.Client(client, &tls.Config{InsecureSkipVerify: true})                                       //nolint:gosec // test server
	shaken := make(chan error, 1)
	go func() { shaken <- peer.Handshake() }()
	require.NoError(t, srv.Handshake())
	require.NoError(t, <-shaken)

	shutdown, ended := make(chan struct{}), make(chan struct{})
	go func() { defer close(ended); linger(srv, shutdown) }()
	select {
	case <-ended:
		t.Fatal("the half-close must block")
	case <-time.After(50 * time.Millisecond):
	}
	close(shutdown)
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not end the linger")
	}
}

// Once the read loop has ended, no close with a code begins: the connection's
// slot is released as its teardown found it.
func TestUnit_Peer_NoCloseBeginsOnceReadingEnded(t *testing.T) {
	wait := make(<-chan struct{})
	p := heldTestPeer(t, 4, &wait)
	p.conn = serverConn(t)
	require.False(t, p.endReading())
	assert.False(t, p.writeClose(4000, "late", time.Second))
	assert.False(t, p.closeSent.Load())

	q := heldTestPeer(t, 4, &wait)
	q.conn = serverConn(t)
	require.True(t, q.writeClose(4000, "in time", time.Second))
	assert.True(t, q.endReading())
}
