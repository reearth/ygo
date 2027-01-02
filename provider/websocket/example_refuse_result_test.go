package websocket_test

import (
	"context"
	"fmt"
	"math"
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
	srv  *ygws.Server

	mu    sync.Mutex
	rooms map[*crdt.Doc]*shadowRoom
}

func newResultLimit(srv *ygws.Server, size func(*crdt.Doc) int, max int) *resultLimit {
	l := &resultLimit{size: size, max: max, srv: srv, rooms: map[*crdt.Doc]*shadowRoom{}}
	srv.OnPeerUpdate = l.onPeerUpdate
	srv.OnUnloadDocument = func(_ context.Context, room string) { l.forget(room) }
	return l
}

type shadowRoom struct {
	name   string
	doc    *crdt.Doc
	follow sync.Once
	// turn is held from the check to the end of the apply, so that no other
	// peer's update is judged without this one.
	turn sync.Mutex
	// mu guards shadow, nil when it must be cloned again. It is never held
	// across the room's apply, whose observers take it.
	mu     sync.Mutex
	shadow *crdt.Doc
}

// room returns the one shadowRoom of a room's document.
func (l *resultLimit) room(name string, doc *crdt.Doc) *shadowRoom {
	l.mu.Lock()
	r := l.rooms[doc]
	if r == nil {
		r = &shadowRoom{name: name, doc: doc}
		l.rooms[doc] = r
	}
	l.mu.Unlock()
	// Outside l.mu, since OnUpdate waits for the document's lock. Server.Apply
	// and relayed updates skip OnPeerUpdate; this keeps the shadow in step with
	// them. A peer's own update comes back here too, as a no-op.
	r.follow.Do(func() {
		doc.OnUpdate(func(update []byte, _ any) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.shadow != nil && crdt.ApplyUpdateV1(r.shadow, update, nil) != nil {
				r.shadow = nil
			}
		})
	})
	return r
}

// forget drops the shadows of the room's unloaded documents. The room may
// already be loaded again, with a new document, whose shadow stays.
func (l *resultLimit) forget(name string) {
	live := l.srv.GetDoc(name)
	l.mu.Lock()
	defer l.mu.Unlock()
	for doc, r := range l.rooms {
		if r.name == name && doc != live {
			delete(l.rooms, doc)
		}
	}
}

func (l *resultLimit) onPeerUpdate(info ygws.PeerUpdateInfo, apply func() error) error {
	r := l.room(info.Room, info.Doc)
	r.turn.Lock()
	defer r.turn.Unlock()
	if err := l.try(r, info.Update); err != nil {
		return err
	}
	applied := false
	defer func() {
		if !applied {
			r.drop() // the room took none of the update, or a part
		}
	}()
	err := apply()
	applied = err == nil
	return err
}

// try applies update to the shadow and checks what it leaves. An update the
// shadow cannot apply is left to the room, which answers it as it would
// without the hook; what lands of one that MaxIntegrateScan stops partway is
// not checked.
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
		// No cap of its own on parked items: an update it refused and the room
		// took would go unchecked. The room still enforces its cap.
		if r.shadow, err = crdt.CloneDoc(r.doc, crdt.WithMaxPendingItems(math.MaxInt)); err != nil {
			return err
		}
	}
	before := l.size(r.shadow)
	opts := crdt.ApplyOptions{MaxIntegrateScan: l.srv.MaxIntegrateScan}
	if _, _, err := crdt.ApplyUpdateV1With(r.shadow, update, nil, opts); err != nil {
		return nil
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
	var first float64
	switch n := start.(type) {
	case int64:
		first = float64(n)
	case float64: // Yjs sends an integer past 31 bits as a float
		first = n
	}
	size := 0
	for i, item := range doc.GetArray("items").ToSlice() {
		text, _ := item.(string)
		size += len(strconv.FormatFloat(first+float64(i), 'f', -1, 64)) + len(". ") + len(text) + len("\n")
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
	newResultLimit(srv, listSize, 10_000)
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
