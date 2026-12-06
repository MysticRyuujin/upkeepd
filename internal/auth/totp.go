package auth

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image/png"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

const (
	// totpPeriod is the RFC 6238 default and what every authenticator app
	// assumes. Changing it would silently break existing enrolments.
	totpPeriod = 30

	// totpSkew allows one step either side, so a phone clock that is a few
	// seconds out still works. Wider windows multiply the guessing surface
	// for a six-digit code.
	totpSkew = 1
)

var (
	ErrTOTPInvalid = errors.New("two-factor code is not valid")
	ErrTOTPReplay  = errors.New("two-factor code has already been used")
)

// TOTPSecret is a newly generated second-factor enrolment.
type TOTPSecret struct {
	// Secret is the base32 seed. Store it encrypted, never in clear.
	Secret string
	// URI is the otpauth:// value a QR code encodes.
	URI string
}

// NewTOTPSecret generates an enrolment for a user.
//
// issuer appears in the authenticator app, so it should identify the instance
// rather than the product: someone running Upkeepd for two households wants to
// tell the two entries apart.
func NewTOTPSecret(issuer, account string) (TOTPSecret, error) {
	key, err := totp.Generate(totp.GenerateOpts{
		Issuer:      issuer,
		AccountName: account,
		Period:      totpPeriod,
		Digits:      otp.DigitsSix,
		Algorithm:   otp.AlgorithmSHA1,
	})
	if err != nil {
		return TOTPSecret{}, fmt.Errorf("generate TOTP secret: %w", err)
	}
	return TOTPSecret{Secret: key.Secret(), URI: key.URL()}, nil
}

// TOTPStep is the counter a code belongs to. Storing the last accepted step
// is what makes a code single-use.
func TOTPStep(t time.Time) int64 {
	return t.Unix() / totpPeriod
}

// VerifyTOTP checks a code and rejects replays.
//
// lastUsedStep is the step of the most recently accepted code for this user,
// or 0 if there is none. Without this check a code stays usable for its whole
// window, so anyone who observes one, over a shoulder or a tapped connection,
// can use it again within thirty seconds.
func VerifyTOTP(secret, code string, now time.Time, lastUsedStep int64) (step int64, err error) {
	valid, err := totp.ValidateCustom(code, secret, now, totp.ValidateOpts{
		Period:    totpPeriod,
		Skew:      totpSkew,
		Digits:    otp.DigitsSix,
		Algorithm: otp.AlgorithmSHA1,
	})
	if err != nil || !valid {
		return 0, ErrTOTPInvalid
	}

	// ValidateCustom accepts a code from any step inside the skew window but
	// does not say which one, so recover it by testing each candidate.
	current := TOTPStep(now)
	for offset := int64(-totpSkew); offset <= totpSkew; offset++ {
		candidate := current + offset
		at := time.Unix(candidate*totpPeriod, 0)
		ok, err := totp.ValidateCustom(code, secret, at, totp.ValidateOpts{
			Period:    totpPeriod,
			Skew:      0,
			Digits:    otp.DigitsSix,
			Algorithm: otp.AlgorithmSHA1,
		})
		if err == nil && ok {
			if candidate <= lastUsedStep {
				return 0, ErrTOTPReplay
			}
			return candidate, nil
		}
	}
	return 0, ErrTOTPInvalid
}

// totpQRPixels is the rendered size of the enrolment QR code. Large enough
// that a phone camera reads it from a normal viewing distance on a dense
// display, small enough that the encoded image stays a few kilobytes.
const totpQRPixels = 256

// TOTPQRCode renders an otpauth:// URI as a PNG data URI.
//
// A data URI rather than an endpoint, because the URI it encodes contains the
// seed, which is already in the same enrolment response. Serving it as an
// image as well would put the pending secret behind a second route with its
// own authorization to get right, for no gain.
func TOTPQRCode(uri string) (string, error) {
	key, err := otp.NewKeyFromURL(uri)
	if err != nil {
		return "", fmt.Errorf("parse otpauth URI: %w", err)
	}
	img, err := key.Image(totpQRPixels, totpQRPixels)
	if err != nil {
		return "", fmt.Errorf("render QR code: %w", err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return "", fmt.Errorf("encode QR code: %w", err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}
