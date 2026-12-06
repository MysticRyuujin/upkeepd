package config

import (
	"fmt"
	"net"
	"net/mail"
	"os"
	"strconv"
	"strings"
)

// SMTP is the outbound mail relay. Invites, password resets, and address
// verification all arrive by email, so without one configured those flows are
// refused rather than silently dropped.
//
// Configuration is environment-only, not database-backed like the calendar
// providers. Mail credentials belong with the deployment, and an operator who
// can restart the container can already read them.
type SMTP struct {
	Host string
	Port int
	// Username empty means an unauthenticated relay, which is normal for a
	// mail container on the same Docker network.
	Username string
	Password string

	// From is the envelope sender. FromName is the display name beside it.
	From     string
	FromName string

	// TLS selects how the connection is protected:
	//   starttls  upgrade a plaintext connection (port 587), the default
	//   implicit  TLS from the first byte (port 465)
	//   none      no encryption at all, only sane on a private network
	TLS string

	// InsecureSkipVerify disables certificate checking. Home lab relays often
	// carry a self-signed certificate, so this exists, but it is opt-in and
	// logged at startup.
	InsecureSkipVerify bool
}

// Configured reports whether mail can be sent at all.
func (s SMTP) Configured() bool { return s.Host != "" }

// Addr is the host:port to dial.
func (s SMTP) Addr() string { return net.JoinHostPort(s.Host, strconv.Itoa(s.Port)) }

const (
	TLSStartTLS = "starttls"
	TLSImplicit = "implicit"
	TLSNone     = "none"
)

func loadSMTP(fail func(string, ...any)) SMTP {
	s := SMTP{
		Host:     strings.TrimSpace(os.Getenv("UPKEEPD_SMTP_HOST")),
		Username: os.Getenv("UPKEEPD_SMTP_USERNAME"),
		Password: os.Getenv("UPKEEPD_SMTP_PASSWORD"),
		From:     strings.TrimSpace(os.Getenv("UPKEEPD_SMTP_FROM")),
		FromName: envOr("UPKEEPD_SMTP_FROM_NAME", "Upkeepd"),
		TLS:      strings.ToLower(envOr("UPKEEPD_SMTP_TLS", TLSStartTLS)),
	}
	if s.Host == "" {
		// Not configured is a valid state. Everything that needs mail checks
		// Configured() and says so plainly.
		return SMTP{}
	}

	switch s.TLS {
	case TLSStartTLS, TLSImplicit, TLSNone:
	default:
		fail("UPKEEPD_SMTP_TLS: want %q, %q, or %q, got %q",
			TLSStartTLS, TLSImplicit, TLSNone, s.TLS)
	}

	defaultPort := 587
	if s.TLS == TLSImplicit {
		defaultPort = 465
	}
	if raw := os.Getenv("UPKEEPD_SMTP_PORT"); raw != "" {
		port, err := strconv.Atoi(raw)
		if err != nil || port < 1 || port > 65535 {
			fail("UPKEEPD_SMTP_PORT: want a port number, got %q", raw)
		} else {
			s.Port = port
		}
	} else {
		s.Port = defaultPort
	}

	if s.From == "" {
		fail("UPKEEPD_SMTP_FROM is required when UPKEEPD_SMTP_HOST is set")
	} else if _, err := mail.ParseAddress(s.From); err != nil {
		fail("UPKEEPD_SMTP_FROM: %q is not a valid email address", s.From)
	}

	// A username without a password is always a mistake, and it fails at the
	// relay rather than here, where the message is useless.
	if s.Username != "" && s.Password == "" {
		fail("UPKEEPD_SMTP_PASSWORD is required when UPKEEPD_SMTP_USERNAME is set")
	}

	skip, err := parseBool(os.Getenv("UPKEEPD_SMTP_INSECURE_SKIP_VERIFY"), false)
	if err != nil {
		fail("UPKEEPD_SMTP_INSECURE_SKIP_VERIFY: %w", err)
	}
	s.InsecureSkipVerify = skip

	return s
}

// OIDC is a single sign-on provider. One provider per instance: the point is
// "sign in with the identity you already have", and offering a choice of five
// buttons is a worse answer to that than one correct one.
//
// Google, Authelia, Authentik, Keycloak and anything else publishing a
// discovery document all come through this same path.
type OIDC struct {
	// Issuer is the base URL whose /.well-known/openid-configuration is read
	// at startup. For Google: https://accounts.google.com
	Issuer       string
	ClientID     string
	ClientSecret string

	// Label is what the sign-in button says.
	Label string

	// Scopes requested at authorization. openid is always included.
	Scopes []string

	// AllowSignup lets an unrecognised subject create an account. Off means
	// SSO only links to accounts that already exist, which is what a private
	// instance usually wants.
	AllowSignup bool
}

func (o OIDC) Configured() bool {
	return o.Issuer != "" && o.ClientID != "" && o.ClientSecret != ""
}

func loadOIDC(fail func(string, ...any)) OIDC {
	o := OIDC{
		Issuer:       strings.TrimSuffix(strings.TrimSpace(os.Getenv("UPKEEPD_OIDC_ISSUER")), "/"),
		ClientID:     strings.TrimSpace(os.Getenv("UPKEEPD_OIDC_CLIENT_ID")),
		ClientSecret: os.Getenv("UPKEEPD_OIDC_CLIENT_SECRET"),
		Label:        envOr("UPKEEPD_OIDC_LABEL", "Sign in with SSO"),
	}
	if o.Issuer == "" && o.ClientID == "" && o.ClientSecret == "" {
		return OIDC{}
	}

	// Half-configured is worse than not configured: the button appears and
	// every click fails. Name whichever piece is missing.
	if o.Issuer == "" {
		fail("UPKEEPD_OIDC_ISSUER is required to enable single sign-on")
	} else if !strings.HasPrefix(o.Issuer, "https://") && !strings.HasPrefix(o.Issuer, "http://") {
		fail("UPKEEPD_OIDC_ISSUER: want an http or https URL, got %q", o.Issuer)
	}
	if o.ClientID == "" {
		fail("UPKEEPD_OIDC_CLIENT_ID is required to enable single sign-on")
	}
	if o.ClientSecret == "" {
		fail("UPKEEPD_OIDC_CLIENT_SECRET is required to enable single sign-on")
	}

	o.Scopes = []string{"openid", "email", "profile"}
	if raw := strings.TrimSpace(os.Getenv("UPKEEPD_OIDC_SCOPES")); raw != "" {
		o.Scopes = nil
		for _, f := range strings.Split(raw, ",") {
			if f = strings.TrimSpace(f); f != "" {
				o.Scopes = append(o.Scopes, f)
			}
		}
	}

	allow, err := parseBool(os.Getenv("UPKEEPD_OIDC_ALLOW_SIGNUP"), true)
	if err != nil {
		fail("UPKEEPD_OIDC_ALLOW_SIGNUP: %w", err)
	}
	o.AllowSignup = allow

	return o
}

// Attachments bounds what users may upload. The files live on the data volume
// beside the instance secret, so an unbounded upload path fills the disk that
// the application needs to start.
type Attachments struct {
	MaxBytes           int64
	MaxHouseholdBytes  int64
	AllowedContentType map[string]string
}

func loadAttachments(fail func(string, ...any)) Attachments {
	a := Attachments{
		MaxBytes:          10 << 20,  // 10 MiB per file
		MaxHouseholdBytes: 512 << 20, // 512 MiB per household
		AllowedContentType: map[string]string{
			"image/jpeg":      ".jpg",
			"image/png":       ".png",
			"image/webp":      ".webp",
			"image/gif":       ".gif",
			"image/heic":      ".heic",
			"application/pdf": ".pdf",
			"text/plain":      ".txt",
		},
	}
	if raw := os.Getenv("UPKEEPD_ATTACHMENT_MAX_MB"); raw != "" {
		mb, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || mb < 1 || mb > 1024 {
			fail("UPKEEPD_ATTACHMENT_MAX_MB: want 1 to 1024, got %q", raw)
		} else {
			a.MaxBytes = mb << 20
		}
	}
	if raw := os.Getenv("UPKEEPD_ATTACHMENT_QUOTA_MB"); raw != "" {
		mb, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || mb < 1 {
			fail("UPKEEPD_ATTACHMENT_QUOTA_MB: want a positive number, got %q", raw)
		} else {
			a.MaxHouseholdBytes = mb << 20
		}
	}
	return a
}

// ExtensionFor maps an accepted content type to the suffix stored on disk.
func (a Attachments) ExtensionFor(contentType string) (string, bool) {
	ext, ok := a.AllowedContentType[strings.ToLower(strings.TrimSpace(contentType))]
	return ext, ok
}

// AcceptedTypes lists the content types uploads may carry, for the error
// message and for the file picker's accept attribute.
func (a Attachments) AcceptedTypes() []string {
	out := make([]string, 0, len(a.AllowedContentType))
	for k := range a.AllowedContentType {
		out = append(out, k)
	}
	return out
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.0f GB", float64(n)/float64(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(n)/float64(1<<20))
	default:
		return fmt.Sprintf("%d bytes", n)
	}
}

// HumanMaxBytes renders the per-file limit for a user-facing message.
func (a Attachments) HumanMaxBytes() string { return humanBytes(a.MaxBytes) }

// HumanQuota renders the per-household limit for a user-facing message.
func (a Attachments) HumanQuota() string { return humanBytes(a.MaxHouseholdBytes) }
