// Package awake keeps the worker from sleeping while it runs jobs.
//
// A job can run for hours with nobody at the keyboard, and an idle timer
// that puts the machine to sleep cuts it off from the controller. Hold asks
// the operating system to stay awake until every hold is released. It only
// blocks idle sleep: the display may still turn off, and a person can still
// put the machine to sleep on purpose.
package awake

import "sync"

var (
	mu    sync.Mutex
	holds int
)

// Hold keeps the machine awake until the returned release is called.
// Release is safe to call more than once.
func Hold() (release func()) {
	mu.Lock()
	holds++
	if holds == 1 {
		set(true)
	}
	mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			mu.Lock()
			holds--
			if holds == 0 {
				set(false)
			}
			mu.Unlock()
		})
	}
}
