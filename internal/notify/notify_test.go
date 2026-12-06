package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func mustNtfy(t *testing.T, url string) Notifier {
	t.Helper()
	n, err := NewNtfy(url, "", true)
	if err != nil {
		t.Fatalf("NewNtfy: %v", err)
	}
	return n
}

func TestNtfySendsTitleAndClickTarget(t *testing.T) {
	var got *http.Request
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	err := mustNtfy(t, srv.URL).Send(context.Background(), Message{
		Title: "Bins out", Body: "Tonight", URL: "https://upkeep.example.com/t/1", Urgent: true,
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	if got.Header.Get("Title") != "Bins out" {
		t.Errorf("Title = %q, want Bins out", got.Header.Get("Title"))
	}
	// Click is what makes the notification tappable on a phone.
	if got.Header.Get("Click") != "https://upkeep.example.com/t/1" {
		t.Errorf("Click = %q, want the task URL", got.Header.Get("Click"))
	}
	if got.Header.Get("Priority") != "high" {
		t.Errorf("Priority = %q, want high for an urgent message", got.Header.Get("Priority"))
	}
	if body != "Tonight" {
		t.Errorf("body = %q, want Tonight", body)
	}
}

func TestHTTPNotifierRetriesServerErrorsButNotClientErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		status        int
		wantPermanent bool
	}{
		"500 is retried":   {http.StatusInternalServerError, false},
		"503 is retried":   {http.StatusServiceUnavailable, false},
		"429 is retried":   {http.StatusTooManyRequests, false},
		"401 is permanent": {http.StatusUnauthorized, true},
		"404 is permanent": {http.StatusNotFound, true},
		"400 is permanent": {http.StatusBadRequest, true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()

			err := mustNtfy(t, srv.URL).Send(context.Background(), Message{Title: "x", Body: "y"})
			if err == nil {
				t.Fatal("Send succeeded on an error status")
			}
			// A bad token or a deleted topic will not fix itself, so retrying
			// for hours only fills the log.
			if got := errors.Is(err, ErrPermanent); got != tc.wantPermanent {
				t.Errorf("permanent = %v, want %v (err = %v)", got, tc.wantPermanent, err)
			}
		})
	}
}

func TestWebhookPayloadShape(t *testing.T) {
	var payload WebhookPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&payload)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n, err := NewWebhook(srv.URL, map[string]string{"X-Token": "abc"}, true)
	if err != nil {
		t.Fatalf("NewWebhook: %v", err)
	}
	if err := n.Send(context.Background(), Message{
		Title: "Oil change", Body: "Due today", URL: "https://x/1", Tag: "auto", Urgent: true,
	}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	if payload.Title != "Oil change" || payload.Body != "Due today" {
		t.Errorf("payload = %+v, want the message fields", payload)
	}
	if !payload.Urgent || payload.Tag != "auto" {
		t.Errorf("payload = %+v, want urgent and tagged", payload)
	}
	if payload.SentAt == "" {
		t.Error("payload has no sent_at")
	}
}

func TestWebhookHeadersCannotSmuggleOrOverride(t *testing.T) {
	var contentType, injected string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentType = r.Header.Get("Content-Type")
		injected = r.Header.Get("X-Injected")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n, err := NewWebhook(srv.URL, map[string]string{
		"Content-Type":  "text/evil",
		"X-Bad\r\nHost": "smuggled",
		"X-Also":        "value\r\nX-Injected: yes",
	}, true)
	if err != nil {
		t.Fatalf("NewWebhook: %v", err)
	}
	if err := n.Send(context.Background(), Message{Title: "t", Body: "b"}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	if contentType != "application/json" {
		t.Errorf("Content-Type = %q, want it not overridable", contentType)
	}
	if injected != "" {
		t.Error("a header value with CRLF smuggled an extra header")
	}
}

func TestNotifiersRejectPrivateTargetsByDefault(t *testing.T) {
	for name, build := range map[string]func() (Notifier, error){
		"ntfy":    func() (Notifier, error) { return NewNtfy("http://192.168.1.5/topic", "", false) },
		"gotify":  func() (Notifier, error) { return NewGotify("http://10.0.0.4", "token", false) },
		"webhook": func() (Notifier, error) { return NewWebhook("http://127.0.0.1/hook", nil, false) },
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := build(); err == nil {
				t.Error("a private destination was accepted with the guard on")
			}
		})
	}
}

func TestNotifiersAllowPrivateTargetsWhenOptedIn(t *testing.T) {
	// Home lab users run ntfy and Gotify on their own LAN, so this has to work.
	for name, build := range map[string]func() (Notifier, error){
		"ntfy":    func() (Notifier, error) { return NewNtfy("http://192.168.1.5/topic", "", true) },
		"gotify":  func() (Notifier, error) { return NewGotify("http://10.0.0.4", "token", true) },
		"webhook": func() (Notifier, error) { return NewWebhook("http://127.0.0.1/hook", nil, true) },
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := build(); err != nil {
				t.Errorf("a private destination was refused with the guard off: %v", err)
			}
		})
	}
}

func TestMultiReportsEveryFailure(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ok.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer bad.Close()

	m := Multi{mustNtfy(t, bad.URL), mustNtfy(t, ok.URL), mustNtfy(t, bad.URL)}
	delivered, err := m.SendAll(context.Background(), Message{Title: "t", Body: "b"})
	if err == nil {
		t.Fatal("Multi reported success despite two failures")
	}
	if delivered != 1 {
		t.Errorf("delivered to %d channels, want 1", delivered)
	}
	// One broken channel must not stop the others, and every failure must be
	// visible rather than only the first. errors.Join puts one per line.
	if got := len(strings.Split(strings.TrimSpace(err.Error()), "\n")); got != 2 {
		t.Errorf("error reports %d failures, want 2: %v", got, err)
	}

	// The healthy channel must still have been delivered to.
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("error does not name the failing status: %v", err)
	}
}

func TestEmailHeaderInjectionIsBlocked(t *testing.T) {
	// A task titled with a newline must not be able to add headers, which is
	// how a reminder becomes a relay for somebody else's mail.
	got := sanitizeHeader("Bins out\r\nBcc: victim@example.com")
	if strings.ContainsAny(got, "\r\n") {
		t.Errorf("sanitizeHeader left a line break: %q", got)
	}
}

func TestEmailBodyDotIsEscaped(t *testing.T) {
	// A line consisting of a single dot ends an SMTP message early, truncating
	// everything after it.
	got := normalizeBody("first\n.\nlast")
	if !strings.Contains(got, "\r\n..\r\n") {
		t.Errorf("normalizeBody did not escape a leading dot: %q", got)
	}
}

func TestEmailValidatesConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg SMTPConfig
		to  string
	}{
		"no host":      {SMTPConfig{From: "a@b.c"}, "d@e.f"},
		"no from":      {SMTPConfig{Host: "mail"}, "d@e.f"},
		"no recipient": {SMTPConfig{Host: "mail", From: "a@b.c"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewEmail(tc.cfg, tc.to); err == nil {
				t.Error("NewEmail accepted an incomplete configuration")
			}
		})
	}
}

func TestWebPushValidatesSubscription(t *testing.T) {
	keys := VAPIDKeys{Public: "pub", Private: "priv", Subject: "mailto:a@b.c"}
	var sub Subscription

	if _, err := NewWebPush(keys, sub); err == nil {
		t.Error("NewWebPush accepted a subscription with no endpoint")
	}
	sub.Endpoint = "https://push.example.com/x"
	if _, err := NewWebPush(keys, sub); err == nil {
		t.Error("NewWebPush accepted a subscription with no keys")
	}
	sub.Keys.P256dh = "p"
	sub.Keys.Auth = "a"
	if _, err := NewWebPush(keys, sub); err != nil {
		t.Errorf("NewWebPush rejected a complete subscription: %v", err)
	}

	if _, err := NewWebPush(VAPIDKeys{}, sub); err == nil {
		t.Error("NewWebPush accepted missing VAPID keys")
	}
}

func TestGenerateVAPIDKeys(t *testing.T) {
	a, err := GenerateVAPIDKeys()
	if err != nil {
		t.Fatalf("GenerateVAPIDKeys: %v", err)
	}
	if a.Public == "" || a.Private == "" {
		t.Fatal("generated an empty key pair")
	}
	b, _ := GenerateVAPIDKeys()
	if a.Private == b.Private {
		t.Error("two generated key pairs are identical")
	}
}
