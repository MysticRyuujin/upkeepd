package auth

import (
	"errors"
	"time"
)

// ErrThrottled reports a login refused because too many attempts failed.
var ErrThrottled = errors.New("too many failed attempts, try again later")

// Throttle bounds password guessing.
//
// Two counters, deliberately. Limiting by account alone lets anyone lock out a
// user whose email address they know, which turns a defense into a denial of
// service. Limiting by address alone lets a botnet spread guesses thinly
// across many hosts. Neither is sufficient on its own.
type Throttle struct {
	// MaxPerAccount is the failure budget for one account in Window.
	MaxPerAccount int64
	// MaxPerAddress is the failure budget for one source address in Window,
	// set higher because a household shares one public address and several
	// people may fumble a password on the same evening.
	MaxPerAddress int64
	Window        time.Duration
}

// DefaultThrottle is tuned for a household instance rather than a public
// service: strict enough to stop online guessing, loose enough that a family
// sharing one address does not lock itself out.
func DefaultThrottle() Throttle {
	return Throttle{
		MaxPerAccount: 10,
		MaxPerAddress: 50,
		Window:        15 * time.Minute,
	}
}

// Allow reports whether another attempt may proceed.
func (t Throttle) Allow(failuresForAccount, failuresForAddress int64) error {
	if failuresForAccount >= t.MaxPerAccount || failuresForAddress >= t.MaxPerAddress {
		return ErrThrottled
	}
	return nil
}

// RetryAfter is the delay to advertise once throttled. It is the whole window
// rather than a computed remainder: reporting exactly when the next attempt
// will be allowed hands an attacker a timing oracle for pacing their guesses.
func (t Throttle) RetryAfter() time.Duration { return t.Window }
