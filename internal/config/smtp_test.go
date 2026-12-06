package config

import (
	"strings"
	"testing"
)

// smtpEnv loads a minimal relay configuration plus extra overrides. Every
// SMTP key is set explicitly so a developer's own environment cannot leak
// into the assertion through an unset variable.
func smtpEnv(t *testing.T, extra map[string]string) {
	t.Helper()
	kv := map[string]string{
		"UPKEEPD_BASE_URL":                  "https://upkeep.example.com",
		"DATABASE_URL":                      "postgres://u:p@db:5432/upkeepd",
		"UPKEEPD_SMTP_HOST":                 "smtp.example.com",
		"UPKEEPD_SMTP_PORT":                 "",
		"UPKEEPD_SMTP_USERNAME":             "",
		"UPKEEPD_SMTP_PASSWORD":             "",
		"UPKEEPD_SMTP_FROM":                 "upkeepd@example.com",
		"UPKEEPD_SMTP_TLS":                  "",
		"UPKEEPD_SMTP_INSECURE_SKIP_VERIFY": "",
	}
	for k, v := range extra {
		kv[k] = v
	}
	setEnv(t, kv)
}

func TestSMTPInsecureSkipVerifyDefaultsOff(t *testing.T) {
	smtpEnv(t, nil)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.SMTP.Configured() {
		t.Fatal("SMTP is not configured, want the test relay")
	}
	if cfg.SMTP.InsecureSkipVerify {
		t.Error("InsecureSkipVerify = true by default, want false")
	}
}

func TestSMTPInsecureSkipVerifyOptIn(t *testing.T) {
	smtpEnv(t, map[string]string{"UPKEEPD_SMTP_INSECURE_SKIP_VERIFY": "true"})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.SMTP.InsecureSkipVerify {
		t.Error("InsecureSkipVerify = false with the opt-in set, want true")
	}
}

func TestSMTPInsecureSkipVerifyRejectsGarbage(t *testing.T) {
	smtpEnv(t, map[string]string{"UPKEEPD_SMTP_INSECURE_SKIP_VERIFY": "bogus"})

	_, err := Load()
	if err == nil {
		t.Fatal("Load succeeded with a non-boolean skip-verify, want an error")
	}
	if !strings.Contains(err.Error(), "UPKEEPD_SMTP_INSECURE_SKIP_VERIFY") {
		t.Errorf("error does not name the variable: %v", err)
	}
}
