package auth

import (
	"errors"
	"time"
)

// ErrThrottled reports a login refused because too many attempts failed.
var ErrThrottled = errors.New("too many failed attempts, try again later")

// Throttle bounds password guessing.
//
// Three counters. The small budget is for one account from one source
// address, so a stranger who knows an email address blocks only their own
// address and not the owner. The budget for one source address across all
// accounts stops one host that tries many accounts. The budget for one
// account across all addresses is much larger: it bounds a guess that is
// spread over many hosts, and a stranger needs that many failures to block
// the owner.
//
// An attempt with no known source address counts as one shared address.
type Throttle struct {
	// MaxPerAccountAddress is the failure budget for one account from one
	// source address in Window.
	MaxPerAccountAddress int64
	// MaxPerAccount is the failure budget for one account from all source
	// addresses in Window.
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
		MaxPerAccountAddress: 10,
		MaxPerAccount:        100,
		MaxPerAddress:        50,
		Window:               15 * time.Minute,
	}
}

// Allow reports whether another attempt may proceed.
func (t Throttle) Allow(failuresForAccountAddress, failuresForAccount, failuresForAddress int64) error {
	if failuresForAccountAddress >= t.MaxPerAccountAddress ||
		failuresForAccount >= t.MaxPerAccount ||
		failuresForAddress >= t.MaxPerAddress {
		return ErrThrottled
	}
	return nil
}

// RetryAfter is the delay to advertise once throttled. It is the whole window
// rather than a computed remainder: reporting exactly when the next attempt
// will be allowed hands an attacker a timing oracle for pacing their guesses.
func (t Throttle) RetryAfter() time.Duration { return t.Window }
