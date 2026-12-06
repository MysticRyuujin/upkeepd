package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
)

// Subscription is a browser push endpoint, as returned by the service worker.
type Subscription struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

// VAPIDKeys identify this instance to the push services.
//
// Generated once and stored with the instance secret. Rotating them
// invalidates every existing subscription, because the browser bound each one
// to the public key it was given at subscribe time.
type VAPIDKeys struct {
	Public  string
	Private string
	// Subject is a mailto: or https: URL the push service can use to contact
	// the operator. RFC 8292 requires one.
	Subject string
}

// GenerateVAPIDKeys creates a new key pair for first run.
func GenerateVAPIDKeys() (VAPIDKeys, error) {
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		return VAPIDKeys{}, fmt.Errorf("generate VAPID keys: %w", err)
	}
	return VAPIDKeys{Public: pub, Private: priv}, nil
}

// pushPayload is what the service worker receives and renders.
type pushPayload struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	URL    string `json:"url,omitempty"`
	Tag    string `json:"tag,omitempty"`
	Urgent bool   `json:"urgent"`
}

type webPushNotifier struct {
	keys VAPIDKeys
	sub  Subscription
}

// NewWebPush builds a notifier for one browser subscription.
func NewWebPush(keys VAPIDKeys, sub Subscription) (Notifier, error) {
	switch {
	case keys.Public == "" || keys.Private == "":
		return nil, errors.New("web push: VAPID keys are not configured")
	case sub.Endpoint == "":
		return nil, errors.New("web push: subscription has no endpoint")
	case sub.Keys.P256dh == "" || sub.Keys.Auth == "":
		return nil, errors.New("web push: subscription is missing its keys")
	}
	return &webPushNotifier{keys: keys, sub: sub}, nil
}

func (w *webPushNotifier) Name() string { return "webpush" }

func (w *webPushNotifier) Send(ctx context.Context, msg Message) error {
	// A conversion rather than a field-by-field literal: a new field on
	// Message then fails to compile here instead of silently not being sent.
	payload, err := json.Marshal(pushPayload(msg))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPermanent, err)
	}

	urgency := webpush.UrgencyNormal
	if msg.Urgent {
		urgency = webpush.UrgencyHigh
	}

	resp, err := webpush.SendNotificationWithContext(ctx, payload, &webpush.Subscription{
		Endpoint: w.sub.Endpoint,
		Keys: webpush.Keys{
			P256dh: w.sub.Keys.P256dh,
			Auth:   w.sub.Keys.Auth,
		},
	}, &webpush.Options{
		Subscriber:      w.keys.Subject,
		VAPIDPublicKey:  w.keys.Public,
		VAPIDPrivateKey: w.keys.Private,
		// A phone that has been off for a day should still get the reminder,
		// but not one from last week.
		TTL:     int(24 * time.Hour / time.Second),
		Urgency: urgency,
	})
	if err != nil {
		return fmt.Errorf("send push: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))

	switch {
	case resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusGone:
		// The browser revoked this subscription. Retrying can never succeed,
		// and the caller should delete the stored subscription.
		return fmt.Errorf("%w: subscription expired (%s)", ErrExpiredSubscription, resp.Status)
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
		return fmt.Errorf("push service returned %s", resp.Status)
	default:
		return fmt.Errorf("%w: push service returned %s", ErrPermanent, resp.Status)
	}
}

// ErrExpiredSubscription reports a push endpoint the browser has revoked. The
// caller deletes the subscription rather than retrying it forever.
var ErrExpiredSubscription = errors.New("push subscription expired")
