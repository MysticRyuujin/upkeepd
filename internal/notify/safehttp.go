// Package notify holds the guarded HTTP client for user-supplied URLs.
package notify

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// ErrBlockedAddress reports a destination refused by the SSRF guard.
var ErrBlockedAddress = errors.New("destination address is not allowed")

// SafeClient makes outbound requests to user-supplied URLs.
//
// CalDAV servers and avatar URLs are typed in by users, which turns the server
// into a request proxy for whatever they name. Without a guard that reaches
// cloud metadata endpoints, databases on the host network, and other services
// inside the deployment that were never meant to face the internet.
//
// The check runs in DialContext rather than on the URL, because a hostname can
// resolve to a private address, and checking before the dial leaves a window
// where DNS can change between the check and the connection. Dialing is the
// only moment the actual destination is known.
type SafeClient struct {
	http *http.Client
	// AllowPrivate disables the guard. Home lab users legitimately point
	// Upkeepd at ntfy or Gotify on their own LAN, so this is opt-in per
	// destination rather than a global switch.
	AllowPrivate bool
	privateOnly  bool
}

// NewSafeClient builds a client that refuses private destinations.
func NewSafeClient(timeout time.Duration, allowPrivate bool) *SafeClient {
	return newSafeClient(timeout, &SafeClient{AllowPrivate: allowPrivate})
}

// NewPrivateOnlyClient builds a client that reaches only private, loopback,
// and link-local addresses. It is for plain HTTP, which sends credentials in
// clear and so must not leave the local network.
func NewPrivateOnlyClient(timeout time.Duration) *SafeClient {
	return newSafeClient(timeout, &SafeClient{privateOnly: true})
}

func newSafeClient(timeout time.Duration, c *SafeClient) *SafeClient {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return c.dial(ctx, dialer, network, addr)
		},
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        10,
		IdleConnTimeout:     30 * time.Second,
	}

	c.http = &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// A redirect is a second destination the user did not name, and
			// following one to a private address would bypass the dial guard
			// on the original host.
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			if err := checkScheme(req.URL); err != nil {
				return err
			}
			return nil
		},
	}
	return c
}

func (c *SafeClient) dial(ctx context.Context, dialer *net.Dialer, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}

	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}

	var lastErr error
	for _, ip := range ips {
		ip = ip.Unmap()
		var err error
		switch {
		case c.privateOnly:
			err = checkPrivateAddr(ip)
		case !c.AllowPrivate:
			err = checkAddr(ip)
		}
		if err != nil {
			lastErr = err
			continue
		}
		// Dial the vetted address itself, never the hostname. Passing the name
		// would re-resolve and could reach a different address than the one
		// just approved.
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w: %s resolved to no usable address", ErrBlockedAddress, host)
	}
	return nil, lastErr
}

// checkAddr refuses addresses that are not on the public internet.
func checkAddr(ip netip.Addr) error {
	switch {
	case ip.IsLoopback():
		return fmt.Errorf("%w: %s is loopback", ErrBlockedAddress, ip)
	case ip.IsPrivate():
		return fmt.Errorf("%w: %s is a private network", ErrBlockedAddress, ip)
	case ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast():
		// 169.254.169.254 is the cloud metadata service on most providers, and
		// reaching it usually means handing out instance credentials.
		return fmt.Errorf("%w: %s is link-local", ErrBlockedAddress, ip)
	case ip.IsUnspecified():
		return fmt.Errorf("%w: %s is unspecified", ErrBlockedAddress, ip)
	case ip.IsMulticast():
		return fmt.Errorf("%w: %s is multicast", ErrBlockedAddress, ip)
	case ip.IsInterfaceLocalMulticast():
		return fmt.Errorf("%w: %s is interface-local", ErrBlockedAddress, ip)
	}

	// Carrier-grade NAT and IPv4-mapped ranges that IsPrivate does not cover.
	for _, blocked := range blockedPrefixes {
		if blocked.Contains(ip) {
			return fmt.Errorf("%w: %s is in reserved range %s", ErrBlockedAddress, ip, blocked)
		}
	}
	return nil
}

// checkPrivateAddr refuses addresses that are not on a local network. It is an
// allow list rather than the inverse of checkAddr, whose deny list holds
// ranges such as 64:ff9b::/96 that carry public addresses.
func checkPrivateAddr(ip netip.Addr) error {
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return nil
	}
	return fmt.Errorf("%w: %s is not on a private network", ErrBlockedAddress, ip)
}

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // documentation
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // documentation
	netip.MustParsePrefix("203.0.113.0/24"),  // documentation
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved
	netip.MustParsePrefix("::/128"),          // unspecified
	netip.MustParsePrefix("64:ff9b::/96"),    // IPv4/IPv6 translation
	netip.MustParsePrefix("2001:db8::/32"),   // documentation
	netip.MustParsePrefix("fc00::/7"),        // unique local
}

func checkScheme(u *url.URL) error {
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return nil
	default:
		// file://, gopher://, and the rest are how an SSRF becomes a local
		// file read or a protocol-smuggling gadget.
		return fmt.Errorf("%w: scheme %q is not allowed", ErrBlockedAddress, u.Scheme)
	}
}

// Do sends a request, refusing destinations the guard rejects.
func (c *SafeClient) Do(req *http.Request) (*http.Response, error) {
	if err := checkScheme(req.URL); err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Unwrap so callers can test for ErrBlockedAddress through the layers
		// net/http wraps a dial error in.
		if errors.Is(err, ErrBlockedAddress) {
			return nil, fmt.Errorf("%w", ErrBlockedAddress)
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("connection refused: %w", err)
		}
		return nil, err
	}
	return resp, nil
}

// ValidateURL reports whether a user-supplied destination is usable, so the
// settings screen can reject it at the moment it is typed rather than leaving
// a webhook that silently fails later.
func ValidateURL(raw string, allowPrivate bool) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("not a valid URL: %w", err)
	}
	if err := checkScheme(u); err != nil {
		return err
	}
	if u.Host == "" {
		return errors.New("URL has no host")
	}
	if allowPrivate {
		return nil
	}
	// Best effort only. The dial-time check is the one that counts, because
	// DNS can change between now and the request.
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		return checkAddr(ip)
	}
	return nil
}

// HTTPClient exposes the guarded client.
//
// The CalDAV integration talks to a user-supplied server address, which is the
// same exposure a webhook has, so it reuses this transport rather than
// building its own and forgetting the guard.
func (c *SafeClient) HTTPClient() *http.Client { return c.http }
