package websocket

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/reearth/ygo/crdt"
)

// backgroundLoader is a PersistenceAdapterLoadContext that loads nothing and
// keeps the context of its last load.
type backgroundLoader struct{ ctx context.Context }

func (a *backgroundLoader) LoadDoc(string) ([]byte, error)   { return nil, nil }
func (a *backgroundLoader) StoreUpdate(string, []byte) error { return nil }

func (a *backgroundLoader) LoadDocContext(ctx context.Context, _ string) ([]byte, error) {
	a.ctx = ctx
	return nil, nil
}

// A caller that passes no context loads the room with context.Background().
func TestUnit_GetOrCreateRoom_ANilContextLoadsWithBackground(t *testing.T) {
	adapter := &backgroundLoader{}
	s := NewServerWithPersistence(adapter)
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	var none context.Context
	r, _, err := s.getOrCreateRoom(none, "room")
	if err != nil {
		t.Fatalf("the room did not load: %v", err)
	}
	s.releaseInflight(r)
	if adapter.ctx != context.Background() {
		t.Fatalf("LoadDocContext got context %v, want context.Background()", adapter.ctx)
	}
}

// residentLoader implements both load extensions.
type residentLoader struct {
	backgroundLoader
	resident int
}

func (a *residentLoader) LoadResident(context.Context, string, *crdt.Doc) ([]byte, error) {
	a.resident++
	return nil, nil
}

func (a *residentLoader) StoreResident(context.Context, string, *crdt.Doc, []byte) error { return nil }
func (a *residentLoader) CompactResident(context.Context, string, *crdt.Doc) error       { return nil }

func TestUnit_LoadRoom_ResidentAdapterTakesPrecedenceOverLoadDocContext(t *testing.T) {
	adapter := &residentLoader{}
	s := NewServerWithPersistence(adapter)
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	r, _, err := s.getOrCreateRoom(context.Background(), "room")
	if err != nil {
		t.Fatalf("the room did not load: %v", err)
	}
	s.releaseInflight(r)
	if adapter.resident != 1 || adapter.ctx != nil {
		t.Fatalf("LoadResident ran %d times, LoadDocContext ctx %v; want 1 and nil", adapter.resident, adapter.ctx)
	}
}

type cancelledLoader struct{ backgroundLoader }

func (a *cancelledLoader) LoadDocContext(ctx context.Context, _ string) ([]byte, error) {
	if a.ctx == nil {
		a.ctx = ctx
		return nil, ctx.Err()
	}
	return nil, nil
}

func TestUnit_LoadRoom_ACancelledLoadLeavesTheRoomLoadable(t *testing.T) {
	s := NewServerWithPersistence(&cancelledLoader{})
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := s.getOrCreateRoom(ctx, "room"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a load ended by its context returned %v, want context.Canceled", err)
	}
	r, _, err := s.getOrCreateRoom(context.Background(), "room")
	if err != nil {
		t.Fatalf("the next call did not load the room again: %v", err)
	}
	s.releaseInflight(r)
}

type panickingLoader struct{ backgroundLoader }

func (*panickingLoader) LoadDocContext(context.Context, string) ([]byte, error) { panic("boom") }

func TestUnit_LoadRoom_ALoadDocContextPanicIsALoadError(t *testing.T) {
	s := NewServerWithPersistence(&panickingLoader{})
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	_, _, err := s.getOrCreateRoom(context.Background(), "room")
	if err == nil || !strings.Contains(err.Error(), "LoadDocContext panic") {
		t.Fatalf("got %v, want a load error naming LoadDocContext", err)
	}
}
