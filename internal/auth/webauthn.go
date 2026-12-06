package auth

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/go-webauthn/webauthn/webauthn"
)

// ErrWebAuthnOrigin reports a base URL a credential could never be bound to.
var ErrWebAuthnOrigin = errors.New("passkeys need the instance to be reached over https, or on localhost")

// NewWebAuthn builds the relying party from the instance's own base URL.
//
// The relying party id is the bare hostname: it is the scope a credential is
// bound to, and a browser refuses a ceremony whose id does not match the page
// it is on. It comes from the configured base URL rather than from the request
// so that a credential cannot be created against whatever host header a proxy
// happened to pass through, which would leave it unusable, or usable from
// somewhere it should not be.
//
// A credential is bound to that id for life. Moving an instance to a different
// hostname therefore invalidates every passkey on it, which is why the
// hostname is taken from the one setting an operator already has to get right.
func NewWebAuthn(baseURL *url.URL, displayName string) (*webauthn.WebAuthn, error) {
	if baseURL == nil || baseURL.Hostname() == "" {
		return nil, fmt.Errorf("%w: no base URL is configured", ErrWebAuthnOrigin)
	}

	// The browser refuses WebAuthn outside a secure context, so an instance
	// served over plain http anywhere but localhost cannot use it at all.
	// Failing here says so once at startup, rather than leaving every ceremony
	// to fail in the browser with nothing on the server to explain it.
	host := baseURL.Hostname()
	if baseURL.Scheme != "https" && host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return nil, fmt.Errorf("%w: %s is neither", ErrWebAuthnOrigin, baseURL.Redacted())
	}

	return webauthn.New(&webauthn.Config{
		RPID:          host,
		RPDisplayName: displayName,
		// Origins carry the port and no path, whatever path the app is
		// mounted under.
		RPOrigins: []string{strings.ToLower(baseURL.Scheme) + "://" + baseURL.Host},
	})
}
