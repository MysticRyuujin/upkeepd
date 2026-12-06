package notify

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"strings"
	"time"
)

// SMTPConfig describes an outbound mail server.
type SMTPConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
	// StartTLS upgrades a plaintext connection on port 587. Port 465 is
	// implicit TLS instead, which is selected automatically.
	StartTLS bool
	// InsecureSkipVerify exists for a home lab mail server with a self-signed
	// certificate. It is off by default and should stay off anywhere else.
	InsecureSkipVerify bool
}

type emailNotifier struct {
	cfg SMTPConfig
	to  string
}

// NewEmail builds a notifier that sends to one address.
func NewEmail(cfg SMTPConfig, to string) (Notifier, error) {
	switch {
	case cfg.Host == "":
		return nil, errors.New("smtp: host is required")
	case cfg.From == "":
		return nil, errors.New("smtp: from address is required")
	case to == "":
		return nil, errors.New("smtp: recipient is required")
	}
	if cfg.Port == 0 {
		cfg.Port = 587
	}
	return &emailNotifier{cfg: cfg, to: to}, nil
}

func (e *emailNotifier) Name() string { return "email" }

func (e *emailNotifier) Send(ctx context.Context, msg Message) error {
	body := msg.Body
	if msg.URL != "" {
		body += "\r\n\r\n" + msg.URL
	}

	// Headers are encoded rather than interpolated: a task title containing a
	// newline would otherwise let a user inject extra headers, which is how a
	// reminder becomes a relay for someone else's mail.
	headers := []string{
		"From: " + e.cfg.From,
		"To: " + e.to,
		"Subject: " + mime.QEncoding.Encode("utf-8", sanitizeHeader(msg.Title)),
		"Date: " + time.Now().Format(time.RFC1123Z),
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=utf-8",
		"Content-Transfer-Encoding: 8bit",
		"Auto-Submitted: auto-generated",
	}
	payload := strings.Join(headers, "\r\n") + "\r\n\r\n" + normalizeBody(body)

	addr := net.JoinHostPort(e.cfg.Host, fmt.Sprint(e.cfg.Port))
	dialer := &net.Dialer{Timeout: 15 * time.Second}

	var conn net.Conn
	var err error
	tlsCfg := &tls.Config{
		ServerName: e.cfg.Host,
		// Operator's choice, for a relay on the LAN with a self-signed
		// certificate. It defaults to off and is never set from a request.
		InsecureSkipVerify: e.cfg.InsecureSkipVerify, //nolint:gosec // G402
	}

	// Port 465 speaks TLS from the first byte; 587 starts plain and upgrades.
	if e.cfg.Port == 465 {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("connect to %s: %w", addr, err)
	}
	defer conn.Close()

	client, err := smtp.NewClient(conn, e.cfg.Host)
	if err != nil {
		return fmt.Errorf("smtp handshake: %w", err)
	}
	defer client.Close()

	if e.cfg.Port != 465 && e.cfg.StartTLS {
		if err := client.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("starttls: %w", err)
		}
	}

	if e.cfg.Username != "" {
		auth := smtp.PlainAuth("", e.cfg.Username, e.cfg.Password, e.cfg.Host)
		if err := client.Auth(auth); err != nil {
			// Bad credentials will not fix themselves.
			return fmt.Errorf("%w: smtp auth: %w", ErrPermanent, err)
		}
	}

	if err := client.Mail(e.cfg.From); err != nil {
		return fmt.Errorf("smtp MAIL FROM: %w", err)
	}
	if err := client.Rcpt(e.to); err != nil {
		return fmt.Errorf("%w: smtp RCPT TO %s: %w", ErrPermanent, e.to, err)
	}

	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA: %w", err)
	}
	if _, err := w.Write([]byte(payload)); err != nil {
		return fmt.Errorf("write message: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("finish message: %w", err)
	}
	return client.Quit()
}

// sanitizeHeader strips the characters that would end a header line early.
func sanitizeHeader(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}

// normalizeBody converts to CRLF line endings and escapes a lone dot, which
// SMTP would otherwise read as the end of the message.
func normalizeBody(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\n", "\r\n")

	var b strings.Builder
	for i, line := range strings.Split(s, "\r\n") {
		if i > 0 {
			b.WriteString("\r\n")
		}
		if strings.HasPrefix(line, ".") {
			b.WriteByte('.')
		}
		b.WriteString(line)
	}
	return b.String()
}
