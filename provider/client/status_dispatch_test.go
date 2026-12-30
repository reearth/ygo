package client

import (
	"sync"
	"testing"
)

// A status callback may unsubscribe itself or another: the status under way
// still reaches each callback once, and the next one those that stayed.
func TestUnit_OnStatus_UnsubscribeInsideACallback(t *testing.T) {
	for target := range 3 {
		c := &Client{}
		var calls [3]int
		var off [3]func()
		for i := range off {
			off[i] = c.OnStatus(func(Status) {
				calls[i]++
				if i == 1 {
					off[target]()
				}
			})
		}
		c.emitStatus(Status{})
		if calls != [3]int{1, 1, 1} {
			t.Fatalf("unsubscribing %d: calls %v, want one each", target, calls)
		}
		c.emitStatus(Status{})
		want := [3]int{2, 2, 2}
		want[target] = 1
		if calls != want {
			t.Errorf("unsubscribing %d: calls %v, want %v", target, calls, want)
		}
	}
}

func TestUnit_OnStatus_UnsubscribeWhileEmitting(t *testing.T) {
	c := &Client{}
	first := c.OnStatus(func(Status) {})
	kept := 0
	c.OnStatus(func(Status) { kept++ })
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		first()
		for range 500 {
			c.OnStatus(func(Status) {})()
		}
	}()
	for range 500 {
		c.emitStatus(Status{})
	}
	wg.Wait()
	if kept != 500 {
		t.Errorf("the callback that stays ran %d times, want 500", kept)
	}
}
