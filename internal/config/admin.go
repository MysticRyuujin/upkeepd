package config

import (
	"net/mail"
	"os"
	"strings"
)

// DefaultAdminEmail is the address the bootstrap administrator gets when the
// operator names none.
//
// Deliberately not routable: nothing is emailed to it, and a real-looking
// default would invite somebody to register it elsewhere and expect password
// reset to work. It still needs a dot in the domain, because the address goes
// through service.NormalizeEmail, which requires one. "admin@localhost"
// stopped the server from starting at all.
const DefaultAdminEmail = "admin@upkeepd.local"

// Admin is the account created on an instance that has no administrator.
//
// Without it, the first person to reach an open registration form owns the
// server. That is a race the operator cannot win on a public URL, so the
// account exists before the first request is served.
type Admin struct {
	Email       string
	DisplayName string

	// Password empty means one is generated and logged once. The length is
	// checked in the service, which owns the password rules; config cannot
	// import it.
	Password string
}

func loadAdmin(fail func(string, ...any)) Admin {
	a := Admin{
		Email:       strings.TrimSpace(envOr("UPKEEPD_ADMIN_EMAIL", DefaultAdminEmail)),
		DisplayName: envOr("UPKEEPD_ADMIN_DISPLAY_NAME", "Administrator"),
		Password:    os.Getenv("UPKEEPD_ADMIN_PASSWORD"),
	}
	// The dot is the same rule service.NormalizeEmail applies to the domain,
	// repeated here so a bad address is reported alongside every other
	// configuration error rather than stopping the server later on its own.
	_, domain, hasAt := strings.Cut(a.Email, "@")
	if _, err := mail.ParseAddress(a.Email); err != nil || !hasAt || !strings.Contains(domain, ".") {
		fail("UPKEEPD_ADMIN_EMAIL: %q is not a valid email address", a.Email)
	}
	return a
}
