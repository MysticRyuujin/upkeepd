package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

func TestTOTPRoundTrip(t *testing.T) {
	secret, err := NewTOTPSecret("upkeep.example.com", "chase@example.com")
	if err != nil {
		t.Fatalf("NewTOTPSecret: %v", err)
	}
	if secret.Secret == "" || secret.URI == "" {
		t.Fatal("enrolment is missing its secret or URI")
	}

	now := time.Unix(1_780_000_000, 0)
	code, err := generateCode(t, secret.Secret, now)
	if err != nil {
		t.Fatalf("generate code: %v", err)
	}

	step, err := VerifyTOTP(secret.Secret, code, now, 0)
	if err != nil {
		t.Fatalf("VerifyTOTP: %v", err)
	}
	if step != TOTPStep(now) {
		t.Errorf("step = %d, want %d", step, TOTPStep(now))
	}
}

func TestTOTPRejectsReplay(t *testing.T) {
	secret, _ := NewTOTPSecret("upkeep.example.com", "chase@example.com")
	now := time.Unix(1_780_000_000, 0)
	code, err := generateCode(t, secret.Secret, now)
	if err != nil {
		t.Fatalf("generate code: %v", err)
	}

	step, err := VerifyTOTP(secret.Secret, code, now, 0)
	if err != nil {
		t.Fatalf("first use: %v", err)
	}

	// The same code inside its window must not work twice. Without this a
	// code observed over a shoulder stays usable for thirty seconds.
	if _, err := VerifyTOTP(secret.Secret, code, now, step); !errors.Is(err, ErrTOTPReplay) {
		t.Errorf("replay err = %v, want ErrTOTPReplay", err)
	}
}

func TestTOTPRejectsWrongCode(t *testing.T) {
	secret, _ := NewTOTPSecret("upkeep.example.com", "chase@example.com")
	now := time.Unix(1_780_000_000, 0)

	if _, err := VerifyTOTP(secret.Secret, "000000", now, 0); !errors.Is(err, ErrTOTPInvalid) {
		t.Errorf("err = %v, want ErrTOTPInvalid", err)
	}
	if _, err := VerifyTOTP(secret.Secret, "not-a-code", now, 0); !errors.Is(err, ErrTOTPInvalid) {
		t.Errorf("err = %v, want ErrTOTPInvalid", err)
	}
}

func TestTOTPToleratesClockSkew(t *testing.T) {
	secret, _ := NewTOTPSecret("upkeep.example.com", "chase@example.com")
	now := time.Unix(1_780_000_000, 0)

	// A code generated one step ago must still be accepted, because phone
	// clocks drift and users type slowly.
	code, err := generateCode(t, secret.Secret, now.Add(-totpPeriod*time.Second))
	if err != nil {
		t.Fatalf("generate code: %v", err)
	}
	if _, err := VerifyTOTP(secret.Secret, code, now, 0); err != nil {
		t.Errorf("a code one step old was rejected: %v", err)
	}

	// Far outside the window it must not be.
	stale, _ := generateCode(t, secret.Secret, now.Add(-10*totpPeriod*time.Second))
	if _, err := VerifyTOTP(secret.Secret, stale, now, 0); !errors.Is(err, ErrTOTPInvalid) {
		t.Errorf("a stale code was accepted: %v", err)
	}
}

func TestThrottle(t *testing.T) {
	th := DefaultThrottle()

	if err := th.Allow(0, 0, 0); err != nil {
		t.Errorf("a fresh login was throttled: %v", err)
	}
	if err := th.Allow(th.MaxPerAccountAddress, 0, 0); !errors.Is(err, ErrThrottled) {
		t.Error("account and address budget was not enforced")
	}
	if err := th.Allow(0, th.MaxPerAccount, 0); !errors.Is(err, ErrThrottled) {
		t.Error("account budget was not enforced")
	}
	if err := th.Allow(0, 0, th.MaxPerAddress); !errors.Is(err, ErrThrottled) {
		t.Error("address budget was not enforced")
	}
	// Failures from other addresses must not spend the budget of this one.
	if err := th.Allow(0, th.MaxPerAccountAddress, 0); err != nil {
		t.Errorf("failures from other addresses blocked the account: %v", err)
	}
	// The address budget must exceed the budget of one account from that
	// address, or one person fumbling a password locks out everyone sharing
	// the household address.
	if th.MaxPerAddress <= th.MaxPerAccountAddress {
		t.Error("address budget is not looser than the account and address budget")
	}
	if th.MaxPerAccount <= th.MaxPerAccountAddress {
		t.Error("account budget is not looser than the account and address budget")
	}
}

func TestSessionCookieHardening(t *testing.T) {
	https, _ := url.Parse("https://upkeep.example.com")
	rec := httptest.NewRecorder()
	now := time.Now()
	SetSessionCookie(rec, https, "secret-value", now, now.Add(time.Hour))

	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("got %d cookies, want 1", len(cookies))
	}
	c := cookies[0]

	if c.Name != SessionCookie {
		t.Errorf("name = %q, want the __Host- prefixed %q", c.Name, SessionCookie)
	}
	if !c.HttpOnly {
		t.Error("cookie is readable from JavaScript")
	}
	if !c.Secure {
		t.Error("cookie is not marked Secure over HTTPS")
	}
	// Strict would drop the cookie when a completion link is tapped from a
	// calendar app, forcing a login every time.
	if c.SameSite != http.SameSiteLaxMode {
		t.Errorf("SameSite = %v, want Lax", c.SameSite)
	}
	if c.Path != "/" {
		t.Errorf("path = %q, want / as __Host- requires", c.Path)
	}
}

func TestSessionCookieFallsBackOverPlainHTTP(t *testing.T) {
	// Browsers reject a __Host- cookie without Secure, so a local HTTP
	// deployment would silently fail to log anyone in.
	plain, _ := url.Parse("http://localhost:8080")
	if got := CookieName(plain); got != InsecureSessionCookie {
		t.Errorf("name = %q, want %q over plain HTTP", got, InsecureSessionCookie)
	}
}

func TestCSRFChecks(t *testing.T) {
	base, _ := url.Parse("https://upkeep.example.com")

	newReq := func(method string, headers map[string]string) *http.Request {
		r := httptest.NewRequest(method, "https://upkeep.example.com/api/v1/tasks", nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return r
	}

	for name, tc := range map[string]struct {
		req     *http.Request
		wantErr bool
	}{
		"GET is always allowed": {
			newReq(http.MethodGet, map[string]string{"Sec-Fetch-Site": "cross-site"}), false,
		},
		"same-origin POST allowed": {
			newReq(http.MethodPost, map[string]string{"Sec-Fetch-Site": "same-origin"}), false,
		},
		"cross-site POST rejected": {
			newReq(http.MethodPost, map[string]string{"Sec-Fetch-Site": "cross-site"}), true,
		},
		"same-site POST rejected": {
			newReq(http.MethodPost, map[string]string{"Sec-Fetch-Site": "same-site"}), true,
		},
		"foreign Origin rejected": {
			newReq(http.MethodPost, map[string]string{"Origin": "https://evil.example.com"}), true,
		},
		"wrong Origin scheme rejected": {
			newReq(http.MethodPost, map[string]string{"Origin": "http://upkeep.example.com"}), true,
		},
		"Origin path rejected": {
			newReq(http.MethodPost, map[string]string{"Origin": "https://upkeep.example.com/other"}), true,
		},
		"matching Origin allowed": {
			newReq(http.MethodPost, map[string]string{"Origin": "https://upkeep.example.com"}), false,
		},
		"no browser headers allowed": {
			newReq(http.MethodPost, nil), false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := CheckOrigin(tc.req, base)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("CheckOrigin err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestBearerToken(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if _, ok := BearerToken(r); ok {
		t.Error("found a token with no Authorization header")
	}

	r.Header.Set("Authorization", "Bearer upk_abc123")
	got, ok := BearerToken(r)
	if !ok || got != "upk_abc123" {
		t.Errorf("BearerToken = %q, %v; want upk_abc123, true", got, ok)
	}

	r.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
	if _, ok := BearerToken(r); ok {
		t.Error("accepted a Basic credential as a bearer token")
	}
}

func TestSessionIdle(t *testing.T) {
	now := time.Now()
	if SessionIdle(now.Add(-time.Hour), now) {
		t.Error("an hour-old session is idle")
	}
	if !SessionIdle(now.Add(-SessionIdleTimeout-time.Minute), now) {
		t.Error("a session past the idle timeout is not idle")
	}
}

// generateCode produces a valid TOTP code for a moment, which the library
// exposes only through its generator.
func generateCode(t *testing.T, secret string, at time.Time) (string, error) {
	t.Helper()
	return totp.GenerateCodeCustom(secret, at, totp.ValidateOpts{
		Period:    totpPeriod,
		Skew:      0,
		Digits:    otp.DigitsSix,
		Algorithm: otp.AlgorithmSHA1,
	})
}
