package awareness

import (
	"sync"
	"testing"
)

// awarenessLists returns, for each observer list, a subscribe and the number
// of entries the list and its backing array still hold.
func awarenessLists(a *Awareness) map[string]struct {
	subscribe func(fn func()) func()
	held      func() int
} {
	type list = struct {
		subscribe func(fn func()) func()
		held      func() int
	}
	return map[string]list{
		"OnChange": {
			func(fn func()) func() { return a.OnChange(func(ChangeEvent) { fn() }) },
			func() int { return countHeld(a.observers) },
		},
		"OnUpdate": {
			func(fn func()) func() { return a.OnUpdate(func(UpdateEvent) { fn() }) },
			func() int { return countHeld(a.updateObservers) },
		},
	}
}

func countHeld[T any](list []*T) (n int) {
	for _, p := range list[:cap(list)] {
		if p != nil {
			n++
		}
	}
	return n
}

// An unsubscribe takes its observer out of the list, so subscriptions that
// come and go on one Awareness do not add up.
func TestUnit_Unsubscribe_DropsTheObserver(t *testing.T) {
	a := New(1)
	for name, l := range awarenessLists(a) {
		l.subscribe(func() {})
		for range 1000 {
			off := l.subscribe(func() {})
			off()
			off() // a second call removes nothing
		}
		if n := l.held(); n != 1 {
			t.Errorf("%s: %d observers held, want the one that stays", name, n)
		}
	}
}

// An observer may unsubscribe itself or another: the event under way still
// reaches each observer once, and the next one those that stayed.
func TestUnit_Unsubscribe_InsideAnObserver(t *testing.T) {
	for _, name := range []string{"OnChange", "OnUpdate"} {
		for target := range 3 {
			a := New(1)
			l := awarenessLists(a)[name]
			var calls [3]int
			var off [3]func()
			for i := range off {
				off[i] = l.subscribe(func() {
					calls[i]++
					if i == 1 {
						off[target]()
					}
				})
			}
			a.SetLocalState(map[string]any{"n": 1})
			if calls != [3]int{1, 1, 1} {
				t.Fatalf("%s, unsubscribing %d: calls %v, want one each", name, target, calls)
			}
			a.SetLocalState(map[string]any{"n": 2})
			want := [3]int{2, 2, 2}
			want[target] = 1
			if calls != want {
				t.Errorf("%s, unsubscribing %d: calls %v, want %v", name, target, calls, want)
			}
		}
	}
}

func TestUnit_Unsubscribe_WhileEventsFire(t *testing.T) {
	for _, name := range []string{"OnChange", "OnUpdate"} {
		a := New(1)
		l := awarenessLists(a)[name]
		first := l.subscribe(func() {})
		kept := 0
		l.subscribe(func() { kept++ })
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			first()
			for range 300 {
				l.subscribe(func() {})()
			}
		}()
		for i := range 300 {
			a.SetLocalState(map[string]any{"n": i})
		}
		wg.Wait()
		if kept != 300 {
			t.Errorf("%s: the observer that stays ran %d times, want 300", name, kept)
		}
	}
}
