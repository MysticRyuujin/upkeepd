package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Message is one reminder, in the shape every channel can render.
type Message struct {
	Title string
	Body  string
	// URL opens the task in Upkeepd. Channels that support actions attach it
	// as a tap target; the rest append it to the body.
	URL string
	// Tag groups related notifications so a phone replaces an earlier reminder
	// for the same task instead of stacking a fresh one every hour.
	Tag string
	// Urgent raises the delivery priority for something already overdue.
	Urgent bool
}

// Notifier delivers a message over one channel.
type Notifier interface {
	// Name identifies the channel in logs and settings.
	Name() string
	Send(ctx context.Context, msg Message) error
}

// ErrPermanent marks a failure that retrying cannot fix, such as a rejected
// credential or a subscription the browser has revoked. The job queue buries
// these instead of retrying for hours.
var ErrPermanent = errors.New("permanent delivery failure")

// httpNotifier is the shared behavior of ntfy, Gotify, and plain webhooks:
// one POST to a user-supplied URL, through the SSRF guard.
type httpNotifier struct {
	name   string
	url    string
	client *SafeClient
	build  func(msg Message) (body []byte, headers map[string]string, err error)
}

func (n *httpNotifier) Name() string { return n.name }

func (n *httpNotifier) Send(ctx context.Context, msg Message) error {
	body, headers, err := n.build(msg)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPermanent, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPermanent, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := n.client.Do(req)
	if err != nil {
		if errors.Is(err, ErrBlockedAddress) {
			// The destination will not become allowed by waiting.
			return fmt.Errorf("%w: %w", ErrPermanent, err)
		}
		return err
	}
	defer resp.Body.Close()
	// Read a bounded amount so a hostile endpoint cannot stream forever into
	// the error message.
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))

	switch {
	case resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
		// Worth another attempt later.
		return fmt.Errorf("%s returned %s: %s", n.name, resp.Status, bytes.TrimSpace(snippet))
	default:
		// A 4xx is a configuration problem: a bad token, a deleted topic.
		return fmt.Errorf("%w: %s returned %s: %s", ErrPermanent, n.name, resp.Status, bytes.TrimSpace(snippet))
	}
}

// NewNtfy builds a notifier for an ntfy topic URL such as
// https://ntfy.sh/my-chores.
func NewNtfy(topicURL, token string, allowPrivate bool) (Notifier, error) {
	if err := ValidateURL(topicURL, allowPrivate); err != nil {
		return nil, err
	}
	return &httpNotifier{
		name:   "ntfy",
		url:    topicURL,
		client: NewSafeClient(15*time.Second, allowPrivate),
		build: func(msg Message) ([]byte, map[string]string, error) {
			headers := map[string]string{
				"Content-Type": "text/plain; charset=utf-8",
				"Title":        msg.Title,
			}
			if msg.Tag != "" {
				headers["X-Tags"] = msg.Tag
			}
			if msg.URL != "" {
				// Makes the notification itself tappable on a phone.
				headers["Click"] = msg.URL
			}
			if msg.Urgent {
				headers["Priority"] = "high"
			}
			if token != "" {
				headers["Authorization"] = "Bearer " + token
			}
			return []byte(msg.Body), headers, nil
		},
	}, nil
}

// NewGotify builds a notifier for a Gotify server and application token.
func NewGotify(serverURL, token string, allowPrivate bool) (Notifier, error) {
	if err := ValidateURL(serverURL, allowPrivate); err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New("gotify: application token is required")
	}
	base, err := url.Parse(serverURL)
	if err != nil {
		return nil, err
	}
	endpoint := base.JoinPath("message")
	q := endpoint.Query()
	q.Set("token", token)
	endpoint.RawQuery = q.Encode()

	return &httpNotifier{
		name:   "gotify",
		url:    endpoint.String(),
		client: NewSafeClient(15*time.Second, allowPrivate),
		build: func(msg Message) ([]byte, map[string]string, error) {
			body := msg.Body
			if msg.URL != "" {
				body += "\n\n" + msg.URL
			}
			priority := 4
			if msg.Urgent {
				priority = 8
			}
			encoded, err := json.Marshal(map[string]any{
				"title":    msg.Title,
				"message":  body,
				"priority": priority,
			})
			return encoded, map[string]string{"Content-Type": "application/json"}, err
		},
	}, nil
}

// WebhookPayload is the JSON a plain webhook receives. It is a documented
// contract, so keep the field names stable.
type WebhookPayload struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	URL    string `json:"url,omitempty"`
	Tag    string `json:"tag,omitempty"`
	Urgent bool   `json:"urgent"`
	SentAt string `json:"sent_at"`
}

// NewWebhook builds a notifier that POSTs JSON to an arbitrary endpoint.
func NewWebhook(endpoint string, headers map[string]string, allowPrivate bool) (Notifier, error) {
	if err := ValidateURL(endpoint, allowPrivate); err != nil {
		return nil, err
	}
	return &httpNotifier{
		name:   "webhook",
		url:    endpoint,
		client: NewSafeClient(15*time.Second, allowPrivate),
		build: func(msg Message) ([]byte, map[string]string, error) {
			encoded, err := json.Marshal(WebhookPayload{
				Title:  msg.Title,
				Body:   msg.Body,
				URL:    msg.URL,
				Tag:    msg.Tag,
				Urgent: msg.Urgent,
				SentAt: time.Now().UTC().Format(time.RFC3339),
			})
			out := map[string]string{"Content-Type": "application/json"}
			for k, v := range headers {
				// Never let a configured header override the content type or
				// smuggle a second request through a newline.
				if strings.EqualFold(k, "Content-Type") ||
					strings.ContainsAny(k, "\r\n") || strings.ContainsAny(v, "\r\n") {
					continue
				}
				out[k] = v
			}
			return encoded, out, err
		},
	}, nil
}

// Multi sends to several channels, reporting every failure rather than the
// first. One broken webhook must not silence a working email.
type Multi []Notifier

func (m Multi) Name() string { return "multi" }

func (m Multi) Send(ctx context.Context, msg Message) error {
	_, err := m.SendAll(ctx, msg)
	return err
}

// SendAll reports how many channels accepted the message.
func (m Multi) SendAll(ctx context.Context, msg Message) (int, error) {
	var errs []error
	delivered := 0
	for _, n := range m {
		if err := n.Send(ctx, msg); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n.Name(), err))
		} else {
			delivered++
		}
	}
	return delivered, errors.Join(errs...)
}
