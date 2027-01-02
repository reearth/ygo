package client

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/reearth/ygo/crdt"
	ygws "github.com/reearth/ygo/provider/websocket"
)

// A room whose stored state has more structs than a small update may claim
// loads, and a client joins it and edits it.
func TestClient_JoinsAStoredRoomOfOverAMillionStructs(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("applies over a million structs; the coverage job runs it")
	}
	const structs = 1<<20 + 1000
	src := crdt.New(crdt.WithClientID(1))
	arr := src.GetArray("a")
	src.Transact(func(txn *crdt.Transaction) {
		for i := range structs {
			arr.Insert(txn, 0, []any{i})
		}
	})
	store := ygws.NewMemoryPersistence()
	if err := store.StoreUpdate("big", crdt.EncodeStateAsUpdateV1(src, nil)); err != nil {
		t.Fatal(err)
	}

	srv := ygws.NewServerWithPersistence(store)
	ts := httptest.NewServer(srv)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), hangDeadline)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})
	_, doc := dialSynced(t, ts, "big", Options{})
	got := doc.GetArray("a")
	if n := len(got.ToSlice()); n != structs {
		t.Fatalf("the client holds %d values, want %d", n, structs)
	}

	doc.Transact(func(txn *crdt.Transaction) { got.Push(txn, []any{"new"}) })
	for deadline := time.Now().Add(hangDeadline); ; time.Sleep(5 * time.Millisecond) {
		if room := srv.GetDoc("big"); room != nil && room.StructCount() == structs+1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the client's edit never reached the room")
		}
	}
}
