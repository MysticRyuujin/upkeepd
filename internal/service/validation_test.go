package service

import (
	"errors"
	"testing"
)

func TestNormalizeEmail(t *testing.T) {
	for _, raw := range []string{"", "   ", "no-at-sign", "@example.com", "who@",
		"who@nodot", "a b@example.com", "a,b@example.com"} {
		if got, err := NormalizeEmail(raw); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("NormalizeEmail(%q) = %q, %v; want an invalid-input error", raw, got, err)
		}
	}
	for _, raw := range []string{"a@b.co", "  Someone@Example.COM  ", "x+tag@sub.example.org"} {
		if _, err := NormalizeEmail(raw); err != nil {
			t.Errorf("NormalizeEmail(%q) = %v, want it accepted", raw, err)
		}
	}
	if got, _ := NormalizeEmail("  Someone@Example.COM  "); got != "Someone@Example.COM" {
		t.Errorf("NormalizeEmail trimmed to %q, want the address as typed", got)
	}
}
