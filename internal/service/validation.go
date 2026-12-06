package service

import (
	"errors"
	"fmt"
	"strings"
)

var ErrInvalidInput = errors.New("invalid input")

// ErrMeterWentBackwards is a cumulative meter reading lower than the last one.
//
// Refused rather than recorded, because a typo is far more likely than a
// replaced odometer, and recording it silently rewrites the usage baseline
// every meter-driven schedule is forecast from. The caller confirms the
// unusual case explicitly.
var ErrMeterWentBackwards = errors.New("that reading is lower than the last one")

func badInput(message string) error {
	return fmt.Errorf("%w: %s", ErrInvalidInput, message)
}

func requiredText(value, field string, maxLength int) (string, error) {
	value = strings.TrimSpace(value)
	length := len([]rune(value))
	if length == 0 {
		return "", badInput(field + " is required")
	}
	if length > maxLength {
		return "", badInput(fmt.Sprintf("%s must not exceed %d characters", field, maxLength))
	}
	return value, nil
}

// NormalizeEmail trims an address and checks it is one.
//
// Nothing else validates it: users.email carries no constraint, so an empty
// value reached the display_name CHECK instead and surfaced as a server error,
// and a value with no "@" registered happily and then made every password
// reset and verification mail fail silently.
func NormalizeEmail(raw string) (string, error) {
	email := strings.TrimSpace(raw)
	if email == "" {
		return "", badInput("email is required")
	}
	if len(email) > 254 {
		return "", badInput("email is too long")
	}
	// A deliberately loose check. Anything stricter rejects addresses that are
	// perfectly valid, and the only real proof an address works is a message
	// arriving at it.
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || domain == "" ||
		!strings.Contains(domain, ".") || strings.ContainsAny(email, " \t\r\n,;") {
		return "", badInput("enter a valid email address")
	}
	return email, nil
}
