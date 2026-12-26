package relay

import "sync"

// locks makes the writes that touch the same nodes go one after the other, in the order of the calls to take. The others
// go together.
type locks struct {
	mu   sync.Mutex
	last map[string]chan struct{} // the end of the last one that has the key
	all  chan struct{}            // the end of the last one that has everything
	open map[chan struct{}]bool
}

func newLocks() *locks {
	return &locks{last: map[string]chan struct{}{}, open: map[chan struct{}]bool{}}
}

// take gives a place in the order. wait returns when the previous ones have released theirs.
func (l *locks) take(keys []string, all bool) (wait, release func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	me := make(chan struct{})
	before := map[chan struct{}]bool{}
	if l.all != nil {
		before[l.all] = true
	}
	if all {
		for c := range l.open {
			before[c] = true
		}
		l.all = me
	} else {
		for _, k := range keys {
			if c := l.last[k]; c != nil {
				before[c] = true
			}
			l.last[k] = me
		}
	}
	l.open[me] = true
	wait = func() {
		for c := range before {
			<-c
		}
	}
	return wait, sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		close(me)
		delete(l.open, me)
		for _, k := range keys {
			if l.last[k] == me {
				delete(l.last, k)
			}
		}
		if l.all == me {
			l.all = nil
		}
	})
}
