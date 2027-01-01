package websocket_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	gws "github.com/gorilla/websocket"

	"github.com/reearth/ygo/crdt"
	ygws "github.com/reearth/ygo/provider/websocket"
	ygsync "github.com/reearth/ygo/sync"
)

// resultLimit refuses a peer's update by the size of what the room would
// render with it. It tries each update on a shadow copy of the room's document
// first, so a refused one never reaches the room, its store or another peer.
type resultLimit struct {
	size func(*crdt.Doc) int
	max  int
	scan int // the server's MaxIntegrateScan

	mu    sync.Mutex
	rooms map[string]*shadowRoom
}

type shadowRoom struct {
	doc *crdt.Doc
	// turn is held from the check to the end of the apply, so that no other
	// peer's update is judged without this one.
	turn sync.Mutex
	// mu guards shadow, nil when it must be cloned again. It is never held
	// across the room's apply, whose observers take it.
	mu     sync.Mutex
	shadow *crdt.Doc
}

// room returns the shadow of the room's document, a new one when the room was
// unloaded and loaded again.
func (l *resultLimit) room(name string, doc *crdt.Doc) *shadowRoom {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r := l.rooms[name]; r != nil && r.doc == doc {
		return r
	}
	r := &shadowRoom{doc: doc}
	// Server.Apply and relayed updates skip OnPeerUpdate; this keeps the shadow
	// in step with them. A peer's own update comes back here too, as a no-op.
	doc.OnUpdate(func(update []byte, _ any) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.shadow != nil && crdt.ApplyUpdateV1(r.shadow, update, nil) != nil {
			r.shadow = nil
		}
	})
	l.rooms[name] = r
	return r
}

// forget drops the room's shadow. A room loaded again meanwhile only has its
// shadow cloned once more.
func (l *resultLimit) forget(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.rooms, name)
}

func (l *resultLimit) onPeerUpdate(info ygws.PeerUpdateInfo, apply func() error) error {
	r := l.room(info.Room, info.Doc)
	r.turn.Lock()
	defer r.turn.Unlock()
	if err := l.try(r, info.Update); err != nil {
		return err
	}
	err := apply()
	if err != nil {
		r.drop() // the room took none of the update, or a part
	}
	return err
}

// try applies update to the shadow and checks what it leaves.
func (l *resultLimit) try(r *shadowRoom, update []byte) (err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	kept := false
	defer func() {
		if !kept {
			r.shadow = nil // also when size panics
		}
	}()
	// A relayed update that only parked fired no observer.
	if r.shadow != nil {
		room, shadow := r.doc.PendingStats(), r.shadow.PendingStats()
		if room.Items != shadow.Items || room.DeleteRanges != shadow.DeleteRanges {
			r.shadow = nil
		}
	}
	if r.shadow == nil {
		// Give the clone the server's MaxPendingItems when it sets one.
		if r.shadow, err = crdt.CloneDoc(r.doc); err != nil {
			return err
		}
	}
	before := l.size(r.shadow)
	opts := crdt.ApplyOptions{MaxIntegrateScan: l.scan}
	if _, _, err := crdt.ApplyUpdateV1With(r.shadow, update, nil, opts); err != nil {
		return err
	}
	// An update that shrinks a document already past the limit is let through.
	if after := l.size(r.shadow); after > l.max && after > before {
		// 4401 stops @hocuspocus/provider 2.x reconnecting, which would send the
		// refused edit again.
		return &ygws.PeerClose{Code: 4401, Reason: fmt.Sprintf("renders to %d bytes", after)}
	}
	kept = true
	return nil
}

func (r *shadowRoom) drop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.shadow = nil
}

// listSize is the length of the document's ordered list as Markdown.
func listSize(doc *crdt.Doc) int {
	start, _ := doc.GetMap("list").Get("start")
	first, _ := start.(int64)
	size := 0
	for i, item := range doc.GetArray("items").ToSlice() {
		text, _ := item.(string)
		size += len(strconv.FormatInt(first+int64(i), 10)) + len(". ") + len(text) + len("\n")
	}
	return size
}

// ExampleServer_refuseByResult refuses an update by what it would leave the
// room holding: a few bytes that change an ordered list's start number make
// every line of its Markdown longer. Keeping the shadow costs a second copy of
// each edited document and a second apply of each update; a refusal costs a
// clone of the document before the next update.
func ExampleServer_refuseByResult() {
	srv := ygws.NewServer()
	limit := &resultLimit{size: listSize, max: 10_000, scan: srv.MaxIntegrateScan, rooms: map[string]*shadowRoom{}}
	srv.OnPeerUpdate = limit.onPeerUpdate
	srv.OnUnloadDocument = func(_ context.Context, room string) { limit.forget(room) }
	srv.RoomIdleTimeout = time.Minute // keeps the room for the last lines below

	ts := httptest.NewServer(srv)
	defer ts.Close()
	conn, _, err := gws.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/doc", nil)
	if err != nil {
		panic(err)
	}
	defer conn.Close() //nolint:errcheck

	editor := crdt.New()
	editor.OnUpdate(func(update []byte, _ any) {
		fmt.Println("send", len(update) < 50)
		msg := append([]byte{0}, ygsync.EncodeUpdate(update)...) // 0: sync message
		_ = conn.WriteMessage(gws.BinaryMessage, msg)
	})
	list, items := editor.GetMap("list"), editor.GetArray("items")
	editor.Transact(func(txn *crdt.Transaction) {
		for i := 0; i < 1000; i++ {
			items.Push(txn, []any{"item"})
		}
	})
	editor.Transact(func(txn *crdt.Transaction) { list.Set(txn, "start", 1_000_000_000) })

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for err == nil {
		_, _, err = conn.ReadMessage()
	}
	fmt.Println(err)
	room := srv.GetDoc("doc")
	_, set := room.GetMap("list").Get("start")
	fmt.Println(len(room.GetArray("items").ToSlice()), set)
	// Output:
	// send false
	// send true
	// websocket: close 4401: renders to 17000 bytes
	// 1000 false
}
