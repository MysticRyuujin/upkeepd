package mail

import (
	"context"
	"net"
	netmail "net/mail"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MysticRyuujin/upkeepd/internal/config"
)

// A relay that accepts the connection and never sends its greeting must not
// hold the caller past the deadline.
func TestSendGivesUpOnASilentRelay(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	defer func() {
		select {
		case conn := <-accepted:
			_ = conn.Close()
		default:
		}
	}()

	host, port, _ := net.SplitHostPort(ln.Addr().String())
	portNumber, _ := strconv.Atoi(port)
	s := Static(config.SMTP{Host: host, Port: portNumber, From: "upkeepd@example.com", TLS: config.TLSNone})
	s.sendTimeout = 200 * time.Millisecond

	done := make(chan error, 1)
	go func() {
		done <- s.Send(context.Background(), Message{To: "someone@example.com", Subject: "Hello", Text: "Hello"})
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Error("Send to a relay that never answers returned no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Send was still waiting on a silent relay after 5 seconds")
	}
}

func TestFromHeaderEncodesTheDisplayName(t *testing.T) {
	for name, displayName := range map[string]string{
		"plain":      "Upkeepd",
		"comma":      "Wright, Household",
		"quote":      `The "Home" Desk`,
		"angle":      "Upkeepd <evil@example.net>",
		"non-ASCII":  "Hausverwaltung Müller",
		"line break": "Upkeepd\r\nBcc: evil@example.net",
	} {
		t.Run(name, func(t *testing.T) {
			s := Static(config.SMTP{From: "upkeepd@example.com", FromName: displayName})
			raw := string(s.compose(s.config(), Message{To: "someone@example.com", Subject: "Hello", Text: "Hello"}))

			msg, err := netmail.ReadMessage(strings.NewReader(raw))
			if err != nil {
				t.Fatalf("the composed message does not parse: %v", err)
			}
			if bcc := msg.Header.Get("Bcc"); bcc != "" {
				t.Errorf("the display name added a Bcc header: %q", bcc)
			}
			from, err := msg.Header.AddressList("From")
			if err != nil {
				t.Fatalf("From %q does not parse: %v", msg.Header.Get("From"), err)
			}
			if len(from) != 1 || from[0].Address != "upkeepd@example.com" {
				t.Fatalf("From = %v, want one address, upkeepd@example.com", from)
			}
			want := strings.NewReplacer("\r", "", "\n", "").Replace(displayName)
			if from[0].Name != want {
				t.Errorf("display name = %q, want %q", from[0].Name, want)
			}
		})
	}
}
