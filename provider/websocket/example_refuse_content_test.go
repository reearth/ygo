package websocket_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"time"

	gws "github.com/gorilla/websocket"

	"github.com/reearth/ygo/crdt"
	ygws "github.com/reearth/ygo/provider/websocket"
	ygsync "github.com/reearth/ygo/sync"
)

// refuseContent returns a hook that refuses an update bringing in content that
// allowed rejects, before the room, its store or another peer sees any of it.
func refuseContent(allowed func(crdt.Content) bool) ygws.PeerUpdateHook {
	return func(info ygws.PeerUpdateInfo, apply func() error) error {
		if err := checkContent(info.Doc, info.Update, allowed); err != nil {
			// 4401 stops @hocuspocus/provider 2.x reconnecting, which would send
			// the refused edit again.
			return &ygws.PeerClose{Code: 4401, Reason: err.Error()}
		}
		return apply()
	}
}

func checkContent(doc *crdt.Doc, update []byte, allowed func(crdt.Content) bool) error {
	held := doc.StateVector()
	items, _, err := doc.ItemsFromUpdateV1(update)
	if err != nil {
		// The room can keep what precedes the malformed part, so it must not see it.
		return fmt.Errorf("malformed update")
	}
	for _, it := range items {
		if it.ID.Clock+it.Length <= held[it.ID.Client] {
			continue // the room has it, and skips it
		}
		// Deleted items too: an apply that stops partway leaves them undeleted.
		if !allowed(it.Content) {
			return fmt.Errorf("content %T", it.Content)
		}
	}
	return nil
}

// textOnly allows what a plain-text editor with formatting inserts.
func textOnly(content crdt.Content) bool {
	switch content.(type) {
	case *crdt.ContentString, *crdt.ContentFormat, *crdt.ContentDeleted:
		return true
	}
	return false
}

// ExampleServer_refuseByContent lets peers insert only formatted text. It reads
// each update before the room applies it, so it needs no copy of the document.
func ExampleServer_refuseByContent() {
	srv := ygws.NewServer()
	srv.OnPeerUpdate = refuseContent(textOnly)
	srv.RoomIdleTimeout = time.Minute // keeps the room for the last line below

	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx) // also stops the sweeper RoomIdleTimeout starts
	}()
	conn, _, err := gws.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/doc", nil)
	if err != nil {
		panic(err)
	}
	defer conn.Close() //nolint:errcheck

	editor := crdt.New()
	editor.OnUpdate(func(update []byte, _ any) {
		msg := append([]byte{0}, ygsync.EncodeUpdate(update)...) // 0: sync message
		_ = conn.WriteMessage(gws.BinaryMessage, msg)
	})
	body := editor.GetText("body")
	editor.Transact(func(txn *crdt.Transaction) { body.Insert(txn, 0, "hello", nil) })
	editor.Transact(func(txn *crdt.Transaction) {
		body.InsertEmbed(txn, 5, map[string]any{"image": "x.png"}, nil)
	})

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for err == nil {
		_, _, err = conn.ReadMessage()
	}
	fmt.Println(err)
	fmt.Println(srv.GetDoc("doc").GetText("body").ToString())
	// Output:
	// websocket: close 4401: content *crdt.ContentEmbed
	// hello
}
