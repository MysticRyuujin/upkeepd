package api

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"
)

type ctxKey int

const clientIPKey ctxKey = iota

// ClientIP returns the caller's address as resolved by RealIP.
func ClientIP(ctx context.Context) netip.Addr {
	addr, _ := ctx.Value(clientIPKey).(netip.Addr)
	return addr
}

// RealIP resolves the client address, consulting X-Forwarded-For only when the
// immediate peer is a configured trusted proxy.
//
// Honoring the header unconditionally would let any client name its own
// address, which would defeat rate limiting, IP allowlists, and the audit log
// in one stroke. Trusting nothing by default is the safe failure mode: behind
// an unconfigured proxy every request appears to come from the proxy, which
// is merely inconvenient rather than forgeable.
func RealIP(trusted []netip.Prefix) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			addr := peerAddr(r)
			if isTrusted(addr, trusted) {
				if forwarded, ok := forwardedFor(r, trusted); ok {
					addr = forwarded
				}
			}
			ctx := context.WithValue(r.Context(), clientIPKey, addr)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func peerAddr(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap()
}

// forwardedFor walks from the trusted edge towards the client. It stops at
// the first untrusted address, which supports several trusted proxy hops
// without believing values a client placed on the left.
func forwardedFor(r *http.Request, trusted []netip.Prefix) (netip.Addr, bool) {
	header := r.Header.Get("X-Forwarded-For")
	if header == "" {
		return netip.Addr{}, false
	}
	parts := strings.Split(header, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		addr, err := netip.ParseAddr(strings.TrimSpace(parts[i]))
		if err != nil {
			return netip.Addr{}, false
		}
		addr = addr.Unmap()
		if !isTrusted(addr, trusted) || i == 0 {
			return addr, true
		}
	}
	return netip.Addr{}, false
}

func isTrusted(addr netip.Addr, trusted []netip.Prefix) bool {
	if !addr.IsValid() {
		return false
	}
	for _, p := range trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// SecurityHeaders sets defaults that apply to every response.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; base-uri 'self'; connect-src 'self'; img-src 'self' data:; manifest-src 'self'; object-src 'none'; script-src 'self'; style-src 'self'; frame-ancestors 'none'; worker-src 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		// no-referrer keeps completion-link tokens out of the Referer header
		// of anything the confirmation page happens to load.
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Permissions-Policy", "geolocation=(), microphone=(), camera=()")
		next.ServeHTTP(w, r)
	})
}

// transferTimeout bounds one upload, download, import, or export.
const transferTimeout = 15 * time.Minute

// transferDeadline gives a route that moves a file longer than the server's
// read and write timeouts, which would otherwise close the connection under a
// slow client whatever the handler's own context allows.
func transferDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadline := time.Now().Add(transferTimeout)
		// Not every writer has a connection to set a deadline on. A test
		// recorder does not, and then there is no server timeout to extend.
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(deadline)
		_ = rc.SetWriteDeadline(deadline)

		ctx, cancel := context.WithDeadline(r.Context(), deadline)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RequestLogger logs one line per request. It never logs the query string or
// the path of a completion link, because both can carry a bearer token.
func RequestLogger(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)

			next.ServeHTTP(ww, r)

			log.LogAttrs(r.Context(), slog.LevelInfo, "request",
				slog.String("method", r.Method),
				slog.String("path", RedactPath(r.URL.Path)),
				slog.Int("status", ww.Status()),
				slog.Int("bytes", ww.BytesWritten()),
				slog.Duration("duration", time.Since(start)),
				slog.String("ip", ClientIP(r.Context()).String()),
			)
		})
	}
}

// RedactPath removes secrets that live in the path itself. A completion link
// and an ICS feed URL are both bearer capabilities, so writing them to a log
// hands read or write access to anyone who can read logs.
func RedactPath(p string) string {
	for _, prefix := range []string{"/d/", "/feed/"} {
		if i := strings.Index(p, prefix); i >= 0 {
			return p[:i+len(prefix)] + "<redacted>"
		}
	}
	return p
}
