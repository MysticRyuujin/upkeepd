package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for _, k := range []string{
		"UPKEEPD_BASE_URL", "DATABASE_URL", "UPKEEPD_LISTEN_ADDR",
		"UPKEEPD_DATA_DIR", "UPKEEPD_TRUSTED_PROXIES", "UPKEEPD_AUTO_MIGRATE",
		"UPKEEPD_LOG_LEVEL", "UPKEEPD_LOG_FORMAT", "UPKEEPD_CALDAV_ALLOW_PRIVATE",
		"UPKEEPD_ADMIN_EMAIL", "UPKEEPD_ADMIN_PASSWORD",
		"UPKEEPD_ADMIN_DISPLAY_NAME",
		"UPKEEPD_REGISTRATION", "UPKEEPD_HOUSEHOLD_CREATION",
	} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	for k, v := range kv {
		t.Setenv(k, v)
	}
}

func TestLoadMinimal(t *testing.T) {
	setEnv(t, map[string]string{
		"UPKEEPD_BASE_URL": "https://upkeep.example.com",
		"DATABASE_URL":     "postgres://u:p@db:5432/upkeepd",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.ListenAddr; got != DefaultListenAddr {
		t.Errorf("ListenAddr = %q, want %q", got, DefaultListenAddr)
	}
	if !cfg.AutoMigrate {
		t.Error("AutoMigrate = false, want true by default")
	}
	if cfg.CalDAVAllowPrivate {
		t.Error("CalDAVAllowPrivate = true, want false by default")
	}
	if len(cfg.TrustedProxies) != 0 {
		t.Errorf("TrustedProxies = %v, want none by default", cfg.TrustedProxies)
	}
	if got := cfg.MountPath(); got != "" {
		t.Errorf("MountPath = %q, want empty at the root", got)
	}
}

func TestLoadReportsEveryMissingVariable(t *testing.T) {
	setEnv(t, nil)

	_, err := Load()
	if err == nil {
		t.Fatal("Load succeeded with no environment, want an error")
	}
	for _, want := range []string{"UPKEEPD_BASE_URL", "DATABASE_URL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s: %v", want, err)
		}
	}
}

func TestBaseURLSubPath(t *testing.T) {
	setEnv(t, map[string]string{
		"UPKEEPD_BASE_URL": "https://home.example.com/upkeep/",
		"DATABASE_URL":     "postgres://u:p@db:5432/upkeepd",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := cfg.MountPath(), "/upkeep"; got != want {
		t.Errorf("MountPath = %q, want %q", got, want)
	}
	// A completion link built from a sub-path base must not gain a double
	// slash, because some calendar clients mangle the resulting URL.
	got := cfg.URL("d", "abc123")
	want := "https://home.example.com/upkeep/d/abc123"
	if got != want {
		t.Errorf("URL = %q, want %q", got, want)
	}
}

func TestBaseURLRejected(t *testing.T) {
	for name, raw := range map[string]string{
		"no scheme":   "upkeep.example.com",
		"ftp scheme":  "ftp://upkeep.example.com",
		"no host":     "https://",
		"query":       "https://upkeep.example.com/?a=b",
		"fragment":    "https://upkeep.example.com/#x",
		"credentials": "https://user:pass@upkeep.example.com",
	} {
		t.Run(name, func(t *testing.T) {
			setEnv(t, map[string]string{
				"UPKEEPD_BASE_URL": raw,
				"DATABASE_URL":     "postgres://u:p@db:5432/upkeepd",
			})
			if _, err := Load(); err == nil {
				t.Errorf("Load accepted %q, want an error", raw)
			}
		})
	}
}

func TestTrustedProxies(t *testing.T) {
	setEnv(t, map[string]string{
		"UPKEEPD_BASE_URL":        "https://upkeep.example.com",
		"DATABASE_URL":            "postgres://u:p@db:5432/upkeepd",
		"UPKEEPD_TRUSTED_PROXIES": "10.0.0.0/8, 172.17.0.1 ,fd00::/8",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := len(cfg.TrustedProxies); got != 3 {
		t.Fatalf("parsed %d prefixes, want 3: %v", got, cfg.TrustedProxies)
	}
	// A bare address must become a host route, not a wildcard.
	if got, want := cfg.TrustedProxies[1].String(), "172.17.0.1/32"; got != want {
		t.Errorf("bare address became %q, want %q", got, want)
	}
}

func TestTrustedProxiesRejectsGarbage(t *testing.T) {
	setEnv(t, map[string]string{
		"UPKEEPD_BASE_URL":        "https://upkeep.example.com",
		"DATABASE_URL":            "postgres://u:p@db:5432/upkeepd",
		"UPKEEPD_TRUSTED_PROXIES": "not-an-address",
	})
	if _, err := Load(); err == nil {
		t.Error("Load accepted an invalid proxy list, want an error")
	}
}

func TestInstanceSecretIsStableAcrossRuns(t *testing.T) {
	dir := t.TempDir()

	first, err := LoadOrCreateInstanceSecret(dir)
	if err != nil {
		t.Fatalf("first load: %v", err)
	}
	if len(first) != secretBytes {
		t.Fatalf("secret is %d bytes, want %d", len(first), secretBytes)
	}

	second, err := LoadOrCreateInstanceSecret(dir)
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	// Regenerating would orphan every credential encrypted under the old key.
	if string(first) != string(second) {
		t.Error("secret changed between runs, want it preserved")
	}
}

func TestInstanceSecretRejectsPermissiveMode(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadOrCreateInstanceSecret(dir); err != nil {
		t.Fatalf("create: %v", err)
	}
	path := filepath.Join(dir, SecretFile)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	_, err := LoadOrCreateInstanceSecret(dir)
	if !errors.Is(err, ErrSecretPermissions) {
		t.Errorf("error = %v, want ErrSecretPermissions", err)
	}
}

func TestInstanceSecretWrittenPrivate(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadOrCreateInstanceSecret(dir); err != nil {
		t.Fatalf("create: %v", err)
	}

	info, err := os.Stat(filepath.Join(dir, SecretFile))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := info.Mode().Perm(); got != secretPerm {
		t.Errorf("mode = %#o, want %#o", got, secretPerm)
	}
}

// TestDefaultAdminEmailIsUsable guards the path nothing else covers: a fresh
// instance with no UPKEEPD_ADMIN_EMAIL set. The address goes through
// service.NormalizeEmail at startup, and "admin@localhost" failed it, so the
// server refused to start at all.
func TestDefaultAdminEmailIsUsable(t *testing.T) {
	local, domain, ok := strings.Cut(DefaultAdminEmail, "@")
	if !ok || local == "" || domain == "" || !strings.Contains(domain, ".") {
		t.Fatalf("DefaultAdminEmail %q is not the shape NormalizeEmail accepts",
			DefaultAdminEmail)
	}
}

func TestAdminEmailIsValidated(t *testing.T) {
	for _, bad := range []string{"admin@localhost", "not-an-address", "@example.com"} {
		t.Run(bad, func(t *testing.T) {
			setEnv(t, map[string]string{
				"UPKEEPD_BASE_URL":    "https://upkeep.example.com",
				"DATABASE_URL":        "postgres://u:p@db:5432/upkeepd",
				"UPKEEPD_ADMIN_EMAIL": bad,
			})
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), "UPKEEPD_ADMIN_EMAIL") {
				t.Errorf("Load() error = %v, want it to name UPKEEPD_ADMIN_EMAIL", err)
			}
		})
	}
}

func TestRegistrationModeIsValidated(t *testing.T) {
	setEnv(t, map[string]string{
		"UPKEEPD_BASE_URL":     "https://upkeep.example.com",
		"DATABASE_URL":         "postgres://u:p@db:5432/upkeepd",
		"UPKEEPD_REGISTRATION": "sometimes",
	})
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "UPKEEPD_REGISTRATION") {
		t.Errorf("Load() error = %v, want it to name UPKEEPD_REGISTRATION", err)
	}
}

func TestCalDAVAllowPrivate(t *testing.T) {
	base := map[string]string{
		"UPKEEPD_BASE_URL": "https://upkeep.example.com",
		"DATABASE_URL":     "postgres://u:p@db:5432/upkeepd",
	}

	base["UPKEEPD_CALDAV_ALLOW_PRIVATE"] = "true"
	setEnv(t, base)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.CalDAVAllowPrivate {
		t.Error("CalDAVAllowPrivate = false with the variable set to true")
	}

	base["UPKEEPD_CALDAV_ALLOW_PRIVATE"] = "sometimes"
	setEnv(t, base)
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "UPKEEPD_CALDAV_ALLOW_PRIVATE") {
		t.Errorf("Load with a value that is not a boolean = %v, want an error naming the variable", err)
	}
}
