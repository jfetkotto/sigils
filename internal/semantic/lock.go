package semantic

import "time"

// queryPatience is how long a request made at the cursor waits for the model
// before it goes without. The server answers one request at a time and a
// diagnostics pass holds the model for seconds on a large design, so waiting it
// out would stall every request behind this one, and the edits too.
const queryPatience = 100 * time.Millisecond

// lock is a mutex that can be given up on.
type lock chan struct{}

func newLock() lock { return make(lock, 1) }

func (l lock) Lock()   { l <- struct{}{} }
func (l lock) Unlock() { <-l }

// lockWithin locks l if it can be had within d, and reports whether it did.
func (l lock) lockWithin(d time.Duration) bool {
	select {
	case l <- struct{}{}:
		return true
	default:
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case l <- struct{}{}:
		return true
	case <-t.C:
		return false
	}
}
