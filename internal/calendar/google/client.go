package google

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// maxResponseBytes bounds a page. A calendar with many events pages
	// instead, and a runaway response cannot exhaust memory.
	maxResponseBytes = 8 << 20
)

// APIError is a non-success response from Google.
type APIError struct {
	Status  int
	Reason  string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("google api: %d %s: %s", e.Status, e.Reason, e.Message)
}

// SyncTokenInvalid reports the 410 that means a stored sync token is too old.
//
// Google requires a full resync in that case. It is a normal event, not a
// fault: a token expires if it is unused for long enough, which happens
// whenever an instance is off for a while.
func (e *APIError) SyncTokenInvalid() bool { return e.Status == http.StatusGone }

// RateLimited reports a response worth retrying later.
func (e *APIError) RateLimited() bool {
	return e.Status == http.StatusTooManyRequests || e.Status >= 500
}

// AuthFailed reports a credential the user must fix. Retrying cannot help.
//
// A 401 always is one. Google also answers 403 for a spent quota and for an
// API that is not enabled, so a 403 counts only with a reason that names the
// grant or the permission.
func (e *APIError) AuthFailed() bool {
	if e.Status == http.StatusUnauthorized {
		return true
	}
	if e.Status != http.StatusForbidden {
		return false
	}
	switch e.Reason {
	case "insufficientPermissions", "forbidden",
		"ACCESS_TOKEN_SCOPE_INSUFFICIENT", "PERMISSION_DENIED":
		return true
	}
	return false
}

// QuotaExceeded reports a rate limit or a spent quota. The request is good,
// and the same one succeeds later.
func (e *APIError) QuotaExceeded() bool {
	if e.Status == http.StatusTooManyRequests {
		return true
	}
	if e.Status != http.StatusForbidden {
		return false
	}
	switch e.Reason {
	case "rateLimitExceeded", "userRateLimitExceeded", "quotaExceeded", "dailyLimitExceeded",
		"RATE_LIMIT_EXCEEDED", "RESOURCE_EXHAUSTED":
		return true
	}
	return false
}

// NotConfigured reports an API that is not enabled in the Cloud project the
// OAuth client belongs to. An administrator fixes it there, and a reconnect
// does not.
func (e *APIError) NotConfigured() bool {
	return e.Status == http.StatusForbidden &&
		(e.Reason == "accessNotConfigured" || e.Reason == "SERVICE_DISABLED")
}

// Duplicate reports an event id that already exists.
//
// Treated as probable success rather than as an error: Upkeepd supplies its
// own event ids and reuses them on retry, so this is what a retry after a lost
// response looks like.
func (e *APIError) Duplicate() bool {
	return e.Status == http.StatusConflict ||
		(e.Status == http.StatusBadRequest && strings.Contains(e.Reason, "duplicate"))
}

// Client talks to the Google Calendar and Tasks APIs on behalf of one account.
type Client struct {
	http        *http.Client
	accessToken string
	endpoints   Endpoints
}

// do issues a Calendar API request.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	return c.request(ctx, method, c.endpoints.CalendarURL+path, query, body, out)
}

// request issues a request against a full URL. Google Tasks lives on a
// different host from Calendar, so the endpoint cannot be assumed.
func (c *Client) request(ctx context.Context, method, endpoint string, query url.Values, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		reader = bytes.NewReader(encoded)
	}

	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.accessToken)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return err
	}

	if resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, raw)
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// parseAPIError reads either error body Google sends. The older one names the
// reason in errors[0].reason. The newer one carries a status, such as
// PERMISSION_DENIED, and may name a finer reason in a details entry.
func parseAPIError(status int, body []byte) error {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
			Details []struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &envelope)

	reason := ""
	if len(envelope.Error.Errors) > 0 {
		reason = envelope.Error.Errors[0].Reason
	}
	for _, detail := range envelope.Error.Details {
		if reason == "" {
			reason = detail.Reason
		}
	}
	if reason == "" {
		reason = envelope.Error.Status
	}
	message := envelope.Error.Message
	if message == "" {
		message = strings.TrimSpace(string(body))
		if len(message) > 300 {
			message = message[:300]
		}
	}
	return &APIError{Status: status, Reason: reason, Message: message}
}

// EventTime is a Google event boundary: either a date or a datetime.
type EventTime struct {
	Date     string `json:"date,omitempty"`
	DateTime string `json:"dateTime,omitempty"`
	TimeZone string `json:"timeZone,omitempty"`
}

// Event is the subset of the Google event resource Upkeepd uses.
type Event struct {
	// ID is supplied by Upkeepd rather than Google. Reusing it on retry is
	// what stops a lost response from creating a second event.
	ID          string    `json:"id,omitempty"`
	Summary     string    `json:"summary,omitempty"`
	Description string    `json:"description,omitempty"`
	Location    string    `json:"location,omitempty"`
	Start       EventTime `json:"start,omitempty"`
	End         EventTime `json:"end,omitempty"`
	// Status is confirmed, tentative, or cancelled. There is no completed
	// state: cancelled means deleted, not done.
	Status       string `json:"status,omitempty"`
	Transparency string `json:"transparency,omitempty"`
	ICalUID      string `json:"iCalUID,omitempty"`
	Updated      string `json:"updated,omitempty"`
	ETag         string `json:"etag,omitempty"`
	// ExtendedProperties carries the private marker that identifies an event
	// as one Upkeepd owns, so reconciliation can tell it from a user's own.
	ExtendedProperties *ExtendedProperties `json:"extendedProperties,omitempty"`
	Reminders          *Reminders          `json:"reminders,omitempty"`
}

type ExtendedProperties struct {
	// Private is visible only to this application, on this calendar.
	Private map[string]string `json:"private,omitempty"`
}

type Reminders struct {
	UseDefault bool `json:"useDefault"`
}

// MarkerKey identifies an Upkeepd event, and MarkerOccurrence records which
// occurrence it represents.
const (
	MarkerKey        = "upkeepd"
	MarkerOccurrence = "upkeepd_occurrence"
)

// IsUpkeepd reports whether Upkeepd created this event.
func (e Event) IsUpkeepd() bool {
	return e.ExtendedProperties != nil && e.ExtendedProperties.Private[MarkerKey] != ""
}

// OccurrenceID returns the occurrence an event represents, if any.
func (e Event) OccurrenceID() string {
	if e.ExtendedProperties == nil {
		return ""
	}
	return e.ExtendedProperties.Private[MarkerOccurrence]
}

// Cancelled reports an event Google considers deleted.
func (e Event) Cancelled() bool { return e.Status == "cancelled" }

// InsertEvent creates an event with a client-supplied id.
func (c *Client) InsertEvent(ctx context.Context, calendarID string, e Event) (Event, error) {
	var out Event
	err := c.do(ctx, http.MethodPost,
		"/calendars/"+url.PathEscape(calendarID)+"/events", nil, e, &out)
	return out, err
}

// GetEvent reads one event, which is how a lost insert response is resolved.
func (c *Client) GetEvent(ctx context.Context, calendarID, eventID string) (Event, error) {
	var out Event
	err := c.do(ctx, http.MethodGet,
		"/calendars/"+url.PathEscape(calendarID)+"/events/"+url.PathEscape(eventID), nil, nil, &out)
	return out, err
}

// PatchEvent updates only the fields Upkeepd owns.
//
// A patch rather than a full update, so a color, an alarm, or a note the user
// added on their side survives. Overwriting the whole resource would silently
// discard those on every sync.
func (c *Client) PatchEvent(ctx context.Context, calendarID, eventID string, e Event) (Event, error) {
	var out Event
	err := c.do(ctx, http.MethodPatch,
		"/calendars/"+url.PathEscape(calendarID)+"/events/"+url.PathEscape(eventID), nil, e, &out)
	return out, err
}

// RestoreEvent writes e over a deleted event and brings it back.
//
// Google keeps a deleted event as cancelled, and its id stays taken: an
// insert with that id fails as a duplicate, and a patch leaves it cancelled
// unless the status is set again.
func (c *Client) RestoreEvent(ctx context.Context, calendarID, eventID string, e Event) (Event, error) {
	e.Status = "confirmed"
	return c.PatchEvent(ctx, calendarID, eventID, e)
}

// DeleteEvent removes an event.
func (c *Client) DeleteEvent(ctx context.Context, calendarID, eventID string) error {
	err := c.do(ctx, http.MethodDelete,
		"/calendars/"+url.PathEscape(calendarID)+"/events/"+url.PathEscape(eventID), nil, nil, nil)
	var apiErr *APIError
	if errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusGone) {
		// Already gone is the desired end state.
		return nil
	}
	return err
}

// EventPage is one page of an incremental sync.
type EventPage struct {
	Items         []Event `json:"items"`
	NextPageToken string  `json:"nextPageToken"`
	// NextSyncToken appears only on the last page. Storing it before every
	// page is consumed would skip whatever the remaining pages held.
	NextSyncToken string `json:"nextSyncToken"`
}

// ListEventsInput drives one page request.
type ListEventsInput struct {
	CalendarID string
	// SyncToken continues an incremental sync. Empty starts a full one.
	SyncToken string
	PageToken string
	// TimeMin bounds a full sync. Ignored when a sync token is supplied,
	// because the token already encodes the query.
	TimeMin    time.Time
	MaxResults int
}

// ListEvents fetches one page.
func (c *Client) ListEvents(ctx context.Context, in ListEventsInput) (EventPage, error) {
	q := url.Values{}
	q.Set("showDeleted", "true")
	q.Set("singleEvents", "true")
	if in.MaxResults > 0 {
		q.Set("maxResults", strconv.Itoa(in.MaxResults))
	}

	switch {
	case in.SyncToken != "":
		// A sync token is only valid for the exact query that produced it, so
		// no other filter may be added alongside it.
		q.Set("syncToken", in.SyncToken)
	case !in.TimeMin.IsZero():
		q.Set("timeMin", in.TimeMin.Format(time.RFC3339))
	}
	if in.PageToken != "" {
		q.Set("pageToken", in.PageToken)
	}

	var out EventPage
	err := c.do(ctx, http.MethodGet,
		"/calendars/"+url.PathEscape(in.CalendarID)+"/events", q, nil, &out)
	return out, err
}

// CalendarListEntry is a calendar the account can see.
type CalendarListEntry struct {
	ID         string `json:"id"`
	Summary    string `json:"summary"`
	Primary    bool   `json:"primary"`
	AccessRole string `json:"accessRole"`
	TimeZone   string `json:"timeZone"`
}

// Writable reports whether Upkeepd could write into this calendar.
func (c CalendarListEntry) Writable() bool {
	return c.AccessRole == "owner" || c.AccessRole == "writer"
}

// ListCalendars returns the calendars an account can see.
func (c *Client) ListCalendars(ctx context.Context) ([]CalendarListEntry, error) {
	var out struct {
		Items []CalendarListEntry `json:"items"`
	}
	err := c.do(ctx, http.MethodGet, "/users/me/calendarList", nil, nil, &out)
	return out.Items, err
}

// CreateCalendar makes a calendar of Upkeepd's own.
//
// Chores go in their own calendar by default so they never mix into somebody's
// work calendar, and so the whole lot can be hidden with one toggle.
func (c *Client) CreateCalendar(ctx context.Context, summary, timezone string) (CalendarListEntry, error) {
	var out CalendarListEntry
	err := c.do(ctx, http.MethodPost, "/calendars", nil, map[string]string{
		"summary":  summary,
		"timeZone": timezone,
	}, &out)
	return out, err
}

// WatchRequest asks Google to push change notifications.
type WatchRequest struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Address string `json:"address"`
	Token   string `json:"token,omitempty"`
	// Expiration is a millisecond timestamp. Google caps what it honours, and
	// the value it returns is the one that counts.
	Expiration string `json:"expiration,omitempty"`
}

// WatchResponse is what Google returns for a watch.
type WatchResponse struct {
	ID         string `json:"id"`
	ResourceID string `json:"resourceId"`
	// Expiration is milliseconds since the epoch, as a string.
	Expiration string `json:"expiration"`
}

// ExpiresAt parses the returned expiration.
//
// This value is authoritative. The default TTL is seven days, not the thirty
// that is easy to assume, and renewing on an assumed schedule means the
// channel lapses and notifications stop with nothing logged.
func (w WatchResponse) ExpiresAt() (time.Time, error) {
	ms, err := strconv.ParseInt(w.Expiration, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse watch expiration %q: %w", w.Expiration, err)
	}
	return time.UnixMilli(ms).UTC(), nil
}

// Watch opens a push channel for a calendar.
func (c *Client) Watch(ctx context.Context, calendarID string, req WatchRequest) (WatchResponse, error) {
	req.Type = "web_hook"
	var out WatchResponse
	err := c.do(ctx, http.MethodPost,
		"/calendars/"+url.PathEscape(calendarID)+"/events/watch", nil, req, &out)
	return out, err
}

// StopWatch closes a push channel.
func (c *Client) StopWatch(ctx context.Context, channelID, resourceID string) error {
	err := c.do(ctx, http.MethodPost, "/channels/stop", nil, map[string]string{
		"id":         channelID,
		"resourceId": resourceID,
	}, nil)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// UserInfo names the authorized account.
//
// Identity has to survive a grant that unticks Calendar, so it cannot come
// from the primary calendar id the way it used to.
func (c *Client) UserInfo(ctx context.Context) (string, error) {
	var out struct {
		Email string `json:"email"`
	}
	err := c.request(ctx, http.MethodGet, c.endpoints.UserInfoURL, nil, nil, &out)
	if err != nil {
		return "", err
	}
	if out.Email == "" {
		return "", errors.New("google returned no account email")
	}
	return out.Email, nil
}
