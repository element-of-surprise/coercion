package sm

import (
	"github.com/gostdlib/base/concurrency/sync"
	"github.com/gostdlib/base/values/chans"
)

// Cancellation is the stop signal of one run of a Plan. It exists only in the process that runs the Plan: a restart
// loses it, and recovery never rebuilds it from what is stored. Request closes admission once. From then on the run
// admits no new block or sequence (see admit) and cuts short the waits and Plan checks that come before admission. The
// work it admitted finishes, and the run then ends the Plan through its usual cleanup and final write. A nil
// *Cancellation is never requested.
type Cancellation struct {
	// mu is held while Request closes admission and while admit reserves an object, so a reservation is made wholly
	// before a request or not at all.
	mu sync.Mutex
	// stop is closed by the first Request.
	stop chan struct{}
}

// NewCancellation returns a Cancellation that has not been requested.
func NewCancellation() *Cancellation {
	return &Cancellation{stop: make(chan struct{})}
}

// Request closes admission for the run. It does not wait for the run to end. It may be called any number of times,
// from any goroutine and at any point of the run: a call after the first, or one made once the run began finalizing,
// changes nothing. It is safe on a nil c.
func (c *Cancellation) Request() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isRequested() {
		return
	}
	close(c.stop)
}

// Requested returns a channel that is closed once Request is called. A nil c returns nil, which never closes.
func (c *Cancellation) Requested() <-chan struct{} {
	if c == nil {
		return nil
	}
	return c.stop
}

// IsRequested reports whether Request was called. It is safe on a nil c.
func (c *Cancellation) IsRequested() bool {
	if c == nil {
		return false
	}
	return c.isRequested()
}

// isRequested reports whether stop is closed.
func (c *Cancellation) isRequested() bool {
	_, _, closed := chans.TryGet(c.stop)
	return closed
}

// admit admits an object into the run unless Request was called first, and reports whether it did. reserve makes the
// object's in-memory transition out of NotStarted. It is called under the lock Request takes, so it must not block or
// do I/O: the caller writes the transition, and starts the object's work, after admit returns. A nil c always admits.
func (c *Cancellation) admit(reserve func()) bool {
	if c == nil {
		reserve()
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isRequested() {
		return false
	}
	reserve()
	return true
}
