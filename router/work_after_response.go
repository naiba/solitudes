package router

import "sync"

// workAfterResponse counts the work requests leave running once they have
// answered: notifications, feedback to Akismet, a cache cleanup. Tests wait
// for it (see testHTTPRouter): it ran on while a test put the previous site
// settings back and read them at the same time, a data race that failed
// unrelated tests now and then.
var workAfterResponse = &backgroundWork{}

// backgroundWork counts running goroutines and lets a caller wait until
// none is left. A sync.WaitGroup does not allow new work to start while
// another request is waiting, which concurrent requests do.
type backgroundWork struct {
	mu      sync.Mutex
	running int
	idle    *sync.Cond
}

// start runs work in a goroutine of its own.
func (b *backgroundWork) start(work func()) {
	b.mu.Lock()
	b.running++
	b.mu.Unlock()
	go func() {
		defer b.finish()
		work()
	}()
}

func (b *backgroundWork) finish() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.running--
	if b.running == 0 && b.idle != nil {
		b.idle.Broadcast()
	}
}

// wait returns once no work is running.
func (b *backgroundWork) wait() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.idle == nil {
		b.idle = sync.NewCond(&b.mu)
	}
	for b.running > 0 {
		b.idle.Wait()
	}
}
