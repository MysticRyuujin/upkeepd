package domain

import (
	"sync"
	"time"
)

// Clock supplies the current time. Every scheduling decision reads it rather
// than calling time.Now, so recurrence behavior around DST boundaries and
// leap days is testable without waiting for the calendar to cooperate.
type Clock interface {
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now().UTC() }

// SystemClock reads the host clock. Production uses it.
func SystemClock() Clock { return systemClock{} }

// FixedClock reports a time the test controls.
type FixedClock struct {
	mu  sync.RWMutex
	now time.Time
}

// NewFixedClock returns a clock stopped at t.
func NewFixedClock(t time.Time) *FixedClock {
	return &FixedClock{now: t.UTC()}
}

// MustFixedClock parses an RFC 3339 timestamp and stops a clock there. It
// panics on a malformed literal, which in a test is the desired outcome.
func MustFixedClock(rfc3339 string) *FixedClock {
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		panic("domain: bad clock literal " + rfc3339 + ": " + err.Error())
	}
	return NewFixedClock(t)
}

func (c *FixedClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

// Advance moves the clock forward by d.
func (c *FixedClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// Set moves the clock to t.
func (c *FixedClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t.UTC()
}
