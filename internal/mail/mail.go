// Package mail sends transactional email over SMTP.
//
// Three flows depend on it and cannot work without it: household invites,
// password resets, and email address verification. Each checks Configured()
// and refuses with a clear message rather than accepting a request whose
// message would never arrive.
package mail

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net"
	netmail "net/mail"
	"net/smtp"
	"strings"
	"time"

	"github.com/MysticRyuujin/upkeepd/internal/config"
)

// ErrNotConfigured is returned when no relay is set up on this instance.
var ErrNotConfigured = errors.New("this instance cannot send email: no SMTP relay is configured")

// Message is one outbound email. HTML is optional; a message with only Text
// is sent as a single plain part, which is what most of these are.
type Message struct {
	To      string
	Subject string
	Text    string
	HTML    string
}

// Sender delivers mail through the configured relay.
//
// The configuration is read per message rather than captured at startup,
// because an administrator can now change the relay from the admin screen and
// a captured copy would keep sending to the old one until a restart.
type Sender struct {
	config func() config.SMTP
	dial   func(cfg config.SMTP, addr string, dialTimeout, sendTimeout time.Duration) (*smtp.Client, error)

	dialTimeout time.Duration
	sendTimeout time.Duration
}

// A relay that accepts a connection and then says nothing would otherwise
// hold the sending goroutine, and whatever slot it occupies, for good.
const (
	defaultDialTimeout = 10 * time.Second
	// For the whole exchange, from the greeting to QUIT.
	defaultSendTimeout = 60 * time.Second
)

// New builds a sender from a configuration source. A source returning a zero
// config produces a sender whose Send always returns ErrNotConfigured, so
// callers need no nil check.
func New(source func() config.SMTP) *Sender {
	if source == nil {
		source = func() config.SMTP { return config.SMTP{} }
	}
	s := &Sender{config: source, dialTimeout: defaultDialTimeout, sendTimeout: defaultSendTimeout}
	s.dial = dialReal
	return s
}

// Static builds a sender from one fixed configuration, for tests.
func Static(cfg config.SMTP) *Sender {
	return New(func() config.SMTP { return cfg })
}

// Configured reports whether this instance can send mail.
func (s *Sender) Configured() bool { return s.config().Configured() }

// From is the address messages arrive from, for display in settings.
func (s *Sender) From() string { return s.config().From }

func tlsConfigFor(cfg config.SMTP) *tls.Config {
	return &tls.Config{
		ServerName:         cfg.Host,
		InsecureSkipVerify: cfg.InsecureSkipVerify, //nolint:gosec // opt-in, for self-signed home lab relays
		MinVersion:         tls.VersionTLS12,
	}
}

func dialReal(cfg config.SMTP, addr string, dialTimeout, sendTimeout time.Duration) (*smtp.Client, error) {
	conn, err := (&net.Dialer{Timeout: dialTimeout}).Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Now().Add(sendTimeout)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if cfg.TLS == config.TLSImplicit {
		conn = tls.Client(conn, tlsConfigFor(cfg))
	}
	client, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return client, nil
}

// Send delivers one message. It blocks, so callers on a request path should
// hand it to the job queue instead of waiting for a relay to answer.
func (s *Sender) Send(ctx context.Context, msg Message) error {
	cfg := s.config()
	if !cfg.Configured() {
		return ErrNotConfigured
	}
	if strings.TrimSpace(msg.To) == "" {
		return errors.New("mail: no recipient")
	}

	done := make(chan error, 1)
	go func() { done <- s.send(cfg, msg) }()

	select {
	case <-ctx.Done():
		// The goroutine finishes on its own: the connection deadline ends it.
		return ctx.Err()
	case err := <-done:
		return err
	}
}

func (s *Sender) send(cfg config.SMTP, msg Message) error {
	client, err := s.dial(cfg, cfg.Addr(), s.dialTimeout, s.sendTimeout)
	if err != nil {
		return fmt.Errorf("mail: connect to %s: %w", cfg.Addr(), err)
	}
	defer func() { _ = client.Close() }()

	if cfg.TLS == config.TLSStartTLS {
		ok, _ := client.Extension("STARTTLS")
		if !ok {
			return fmt.Errorf("mail: %s does not offer STARTTLS (choose no encryption to send in the clear)", cfg.Addr())
		}
		if err := client.StartTLS(tlsConfigFor(cfg)); err != nil {
			return fmt.Errorf("mail: start TLS: %w", err)
		}
	}

	if cfg.Username != "" {
		// PLAIN over an unencrypted connection would put the password on the
		// wire, so it is refused rather than sent.
		if cfg.TLS == config.TLSNone {
			return errors.New("mail: refusing to send credentials over an unencrypted connection")
		}
		auth := smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("mail: authenticate: %w", err)
		}
	}

	if err := client.Mail(cfg.From); err != nil {
		return fmt.Errorf("mail: sender rejected: %w", err)
	}
	if err := client.Rcpt(msg.To); err != nil {
		return fmt.Errorf("mail: recipient rejected: %w", err)
	}

	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("mail: begin data: %w", err)
	}
	if _, err := w.Write(s.compose(cfg, msg)); err != nil {
		return fmt.Errorf("mail: write body: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("mail: relay rejected the message: %w", err)
	}
	return client.Quit()
}

// compose builds the RFC 5322 message. Headers are encoded rather than
// interpolated raw: a display name or subject carrying a newline would
// otherwise let the caller inject headers of their own.
func (s *Sender) compose(cfg config.SMTP, msg Message) []byte {
	var b strings.Builder

	from := cfg.From
	if cfg.FromName != "" {
		// Address.String quotes or encodes the name, so a comma or a quote in
		// it cannot split the header into two addresses.
		from = (&netmail.Address{Name: sanitizeHeader(cfg.FromName), Address: cfg.From}).String()
	}

	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", sanitizeHeader(msg.To))
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", sanitizeHeader(msg.Subject)))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: <%s@upkeepd>\r\n", messageID())
	b.WriteString("MIME-Version: 1.0\r\n")
	// Transactional mail nobody should reply to and no list manager should
	// bounce back into the flow.
	b.WriteString("Auto-Submitted: auto-generated\r\n")

	if msg.HTML == "" {
		b.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n")
		b.WriteString(normalizeCRLF(msg.Text))
		return []byte(b.String())
	}

	boundary := "upkeepd-" + randomToken()
	fmt.Fprintf(&b, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", boundary)

	fmt.Fprintf(&b, "--%s\r\n", boundary)
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n")
	b.WriteString(normalizeCRLF(msg.Text))
	b.WriteString("\r\n")

	fmt.Fprintf(&b, "--%s\r\n", boundary)
	b.WriteString("Content-Type: text/html; charset=utf-8\r\n\r\n")
	b.WriteString(normalizeCRLF(msg.HTML))
	b.WriteString("\r\n")

	fmt.Fprintf(&b, "--%s--\r\n", boundary)
	return []byte(b.String())
}

// sanitizeHeader strips the characters that would end a header line early.
func sanitizeHeader(v string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(v)
}

// normalizeCRLF converts bare newlines, because SMTP requires CRLF and a lone
// LF makes some relays truncate the body.
func normalizeCRLF(body string) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	return strings.ReplaceAll(body, "\n", "\r\n")
}

func randomToken() string {
	var buf [12]byte
	_, _ = rand.Read(buf[:])
	return base64.RawURLEncoding.EncodeToString(buf[:])
}

func messageID() string { return randomToken() }
