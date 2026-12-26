// Package config loads and validates Upkeepd instance configuration.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	DefaultListenAddr = ":8080"
	DefaultDataDir    = "/data"
)

type Config struct {
	// BaseURL is the external URL users reach this instance on, including any
	// sub-path. Upkeepd never infers it: completion links, ICS feed URLs, and
	// OAuth redirect URIs are all built from it, and a guess would produce
	// links that resolve somewhere else.
	BaseURL *url.URL

	DatabaseURL string
	ListenAddr  string
	DataDir     string

	// TrustedProxies lists networks whose X-Forwarded-* headers are honored.
	// Empty means trust none, because an unrestricted X-Forwarded-For lets any
	// client forge its own source address for rate limiting and audit logs.
	TrustedProxies []netip.Prefix

	AutoMigrate bool
	// CalDAVAllowPrivate lets a household connect a CalDAV server on a private
	// network. Off by default: on a shared instance the choice is the
	// operator's, because the network being reached is theirs.
	CalDAVAllowPrivate bool
	LogLevel           slog.Level
	LogFormat          string

	// SMTP, OIDC and Attachments are each optional and each report their own
	// readiness. A flow that needs one says so rather than failing obscurely.
	SMTP        SMTP
	OIDC        OIDC
	Attachments Attachments

	// Admin is the account created when the instance has no administrator.
	Admin Admin

	// AccessEnv is only what the environment pinned. The effective policy
	// comes from service.Settings, which layers this over the stored one.
	AccessEnv AccessEnv
}

// Load reads configuration from the environment. It reports every problem it
// finds rather than only the first, so a misconfigured deployment needs one
// round trip to fix instead of several.
func Load() (*Config, error) {
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}

	cfg := &Config{
		ListenAddr: envOr("UPKEEPD_LISTEN_ADDR", DefaultListenAddr),
		DataDir:    envOr("UPKEEPD_DATA_DIR", DefaultDataDir),
		LogFormat:  envOr("UPKEEPD_LOG_FORMAT", "json"),
	}

	raw := os.Getenv("UPKEEPD_BASE_URL")
	if raw == "" {
		fail("UPKEEPD_BASE_URL is required, for example https://upkeep.example.com")
	} else if u, err := parseBaseURL(raw); err != nil {
		fail("UPKEEPD_BASE_URL: %w", err)
	} else {
		cfg.BaseURL = u
	}

	if cfg.DatabaseURL = os.Getenv("DATABASE_URL"); cfg.DatabaseURL == "" {
		fail("DATABASE_URL is required, for example postgres://upkeepd:pass@db:5432/upkeepd")
	}

	if proxies, err := parsePrefixes(os.Getenv("UPKEEPD_TRUSTED_PROXIES")); err != nil {
		fail("UPKEEPD_TRUSTED_PROXIES: %w", err)
	} else {
		cfg.TrustedProxies = proxies
	}

	if v, err := parseBool(os.Getenv("UPKEEPD_AUTO_MIGRATE"), true); err != nil {
		fail("UPKEEPD_AUTO_MIGRATE: %w", err)
	} else {
		cfg.AutoMigrate = v
	}

	if v, err := parseBool(os.Getenv("UPKEEPD_CALDAV_ALLOW_PRIVATE"), false); err != nil {
		fail("UPKEEPD_CALDAV_ALLOW_PRIVATE: %w", err)
	} else {
		cfg.CalDAVAllowPrivate = v
	}

	if lvl, err := parseLevel(envOr("UPKEEPD_LOG_LEVEL", "info")); err != nil {
		fail("UPKEEPD_LOG_LEVEL: %w", err)
	} else {
		cfg.LogLevel = lvl
	}

	switch cfg.LogFormat {
	case "json", "text":
	default:
		fail("UPKEEPD_LOG_FORMAT: want %q or %q, got %q", "json", "text", cfg.LogFormat)
	}

	cfg.SMTP = loadSMTP(fail)
	cfg.OIDC = loadOIDC(fail)
	cfg.Attachments = loadAttachments(fail)
	cfg.Admin = loadAdmin(fail)
	cfg.AccessEnv = loadAccessEnv(fail)

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return cfg, nil
}

// AttachmentDir is where uploaded files are written. It sits under the data
// directory so the existing backup path already covers it.
func (c *Config) AttachmentDir() string {
	return filepath.Join(c.DataDir, "attachments")
}

// MountPath is the URL path Upkeepd is served under, "" when at the root.
// Routes mount below it so an instance behind a reverse proxy sub-path
// generates links that match where it actually answers.
func (c *Config) MountPath() string {
	return c.BaseURL.Path
}

// URL builds an absolute URL for a path relative to the mount point.
func (c *Config) URL(elem ...string) string {
	return c.BaseURL.JoinPath(elem...).String() //nolint:gosec // G125: callers pass only fixed route segments.
}

func parseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, fmt.Errorf("want an http or https URL, got %q", raw)
	case u.Host == "":
		return nil, fmt.Errorf("missing host in %q", raw)
	case u.RawQuery != "" || u.Fragment != "":
		return nil, fmt.Errorf("must not carry a query or fragment: %q", raw)
	case u.User != nil:
		return nil, fmt.Errorf("must not carry credentials: %q", raw)
	}
	// Normalize so JoinPath never produces a double slash and so the mount
	// path is directly comparable to an incoming request path.
	u.Path = strings.TrimSuffix(u.Path, "/")
	return u, nil
}

func parsePrefixes(raw string) ([]netip.Prefix, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []netip.Prefix
	for _, field := range strings.Split(raw, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		p, err := netip.ParsePrefix(field)
		if err != nil {
			// A bare address is a common and unambiguous intent, so accept it
			// rather than making operators write /32 and /128 by hand.
			addr, addrErr := netip.ParseAddr(field)
			if addrErr != nil {
				return nil, fmt.Errorf("%q is not a CIDR block or IP address", field)
			}
			p = netip.PrefixFrom(addr, addr.BitLen())
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func parseBool(raw string, fallback bool) (bool, error) {
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%q is not a boolean", raw)
	}
	return v, nil
}

func parseLevel(raw string) (slog.Level, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(raw)); err != nil {
		return 0, fmt.Errorf("want debug, info, warn, or error, got %q", raw)
	}
	return l, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// AvatarDir is where profile pictures are written. Beside the attachments, so
// one backup path covers both.
func (c *Config) AvatarDir() string {
	return filepath.Join(c.DataDir, "avatars")
}
