package config

import (
	"os"
	"strings"
)

// Registration modes. Who may create an account.
const (
	// RegistrationOpen lets anyone with the URL register.
	RegistrationOpen = "open"
	// RegistrationInvite requires an unconsumed household invitation
	// addressed to the address being registered.
	RegistrationInvite = "invite"
	// RegistrationClosed refuses every self-service path.
	RegistrationClosed = "closed"
)

// Household creation modes. Who may start a new household.
const (
	HouseholdCreationAnyone = "anyone"
	HouseholdCreationAdmins = "admins"
)

// Access is who may join this instance.
//
// Both fields always hold a value, so neither can be read as "unset". Whether
// the environment pinned one is a separate question, answered by AccessEnv:
// mirroring the SMTP and OIDC "Configured()" test here would report the
// defaults as pinned and lock the admin screen permanently.
type Access struct {
	Registration      string
	HouseholdCreation string
}

// DefaultAccess is invite-only registration.
//
// Household creation stays open to any account, which is the behavior that
// preceded this setting. Tightening it is a deliberate act, not a side effect
// of upgrading.
func DefaultAccess() Access {
	return Access{
		Registration:      RegistrationInvite,
		HouseholdCreation: HouseholdCreationAnyone,
	}
}

// AccessEnv is the access policy as the environment gives it, with an empty
// field for each variable that was not set. Kept separate from Access so a
// stored setting can fill the gaps and the admin screen can lock only the
// fields a file actually pins.
type AccessEnv struct {
	Registration      string
	HouseholdCreation string
}

func loadAccessEnv(fail func(string, ...any)) AccessEnv {
	var e AccessEnv

	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("UPKEEPD_REGISTRATION"))); v {
	case "":
	case RegistrationOpen, RegistrationInvite, RegistrationClosed:
		e.Registration = v
	default:
		fail("UPKEEPD_REGISTRATION: want %q, %q, or %q, got %q",
			RegistrationOpen, RegistrationInvite, RegistrationClosed, v)
	}

	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("UPKEEPD_HOUSEHOLD_CREATION"))); v {
	case "":
	case HouseholdCreationAnyone, HouseholdCreationAdmins:
		e.HouseholdCreation = v
	default:
		fail("UPKEEPD_HOUSEHOLD_CREATION: want %q or %q, got %q",
			HouseholdCreationAnyone, HouseholdCreationAdmins, v)
	}

	return e
}
