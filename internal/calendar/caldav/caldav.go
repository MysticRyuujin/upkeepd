// Package caldav is a CalDAV client for two-way calendar sync.
//
// CalDAV is what reaches the servers Google's API cannot: Nextcloud, Fastmail,
// Baikal, Radicale, and Apple iCloud. It is also the only path with genuine
// VTODO support, so on a server that carries it a task can be a real VTODO
// with a completion status rather than an event that merely looks like one.
//
// iCloud is the exception worth naming. Its CalDAV endpoint serves events
// fine with an app-specific password, but Reminders upgraded on the primary
// account are not reachable over CalDAV, so completion there rests on the
// link in the event rather than on VTODO.
package caldav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// maxBodyBytes bounds a response. A calendar collection report can be
	// large, and an unbounded read lets one server exhaust memory.
	maxBodyBytes = 16 << 20

	depthZero = "0"
	depthOne  = "1"
)

var (
	ErrNotFound           = errors.New("caldav: resource not found")
	ErrPreconditionFailed = errors.New("caldav: the resource changed since it was read")
	ErrUnauthorized       = errors.New("caldav: credentials were rejected")
	// ErrForbidden is a 403. The credentials are good and this one request is
	// refused, so it says nothing about the account.
	ErrForbidden      = errors.New("caldav: the server refused the request")
	ErrNoCalendarHome = errors.New("caldav: the server exposed no calendar home")
	// ErrForeignOrigin reports a redirect or an href that leads away from the
	// scheme, host, and port the account was connected to.
	ErrForeignOrigin = errors.New("caldav: the server pointed at another origin")
	// ErrPlainHTTP reports an http server URL with no client that may carry
	// the password in clear.
	ErrPlainHTTP = errors.New("caldav: plain http needs a server on an allowed private network; use https")
)

// Client speaks CalDAV to one server as one user.
type Client struct {
	http *http.Client
	// unbound and plain are the configured clients before the redirect check
	// for base was added, for building a client bound to another origin.
	unbound  *http.Client
	plain    *http.Client
	base     *url.URL
	username string
	password string
}

// Config describes a CalDAV connection.
type Config struct {
	// ServerURL is the discovery starting point. It may be a bare origin, a
	// principal, or a calendar collection; discovery works from any of them.
	ServerURL string
	Username  string
	// Password is an app-specific password on iCloud, and an ordinary one
	// elsewhere. Either way it is stored encrypted, never in clear.
	Password string
	// HTTPClient carries the SSRF guard, so a user-supplied server address
	// cannot be pointed at the host network or a cloud metadata endpoint.
	HTTPClient *http.Client
	// PlainHTTPClient is used for an http server URL. Basic auth sends the
	// password in clear, so it must refuse any address off the private
	// network. When nil, an http server URL is refused.
	PlainHTTPClient *http.Client
}

// New builds a client.
func New(cfg Config) (*Client, error) {
	base, err := url.Parse(strings.TrimSpace(cfg.ServerURL))
	if err != nil {
		return nil, fmt.Errorf("caldav: bad server URL: %w", err)
	}
	if base.Scheme != "http" && base.Scheme != "https" {
		return nil, errors.New("caldav: server URL must be http or https")
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 45 * time.Second}
	}
	active := httpClient
	if base.Scheme == "http" {
		if cfg.PlainHTTPClient == nil {
			return nil, ErrPlainHTTP
		}
		active = cfg.PlainHTTPClient
	}
	return &Client{
		http: boundTo(active, base), unbound: httpClient, plain: cfg.PlainHTTPClient, base: base,
		username: cfg.Username, password: cfg.Password,
	}, nil
}

// boundTo copies a client so that it follows a redirect only within base's
// origin.
//
// Every request carries the password. net/http drops the Authorization header
// when a redirect leaves the host, but it compares host names without the
// port, so a redirect to another port on the same host would be handed the
// credentials. The copy keeps the transport, and with it the dial guard.
func boundTo(client *http.Client, base *url.URL) *http.Client {
	bound := *client
	prior := client.CheckRedirect
	bound.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !sameOrigin(req.URL, base) {
			return fmt.Errorf("%w: redirected to %s://%s", ErrForeignOrigin, req.URL.Scheme, req.URL.Host)
		}
		if prior != nil {
			return prior(req, via)
		}
		if len(via) >= 10 {
			return errors.New("caldav: stopped after 10 redirects")
		}
		return nil
	}
	return &bound
}

func sameOrigin(a, b *url.URL) bool {
	return a.Scheme == b.Scheme &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		portOf(a) == portOf(b)
}

func portOf(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// ForHome returns the client to use for a calendar home.
//
// A provider may keep the calendars on another host than the one that answers
// discovery: iCloud names a per-account server in calendar-home-set. When the
// home is on another origin the result is a client bound to that origin, and
// the home is the only href that can cause this. The caller does it once, when
// the user connects the account, and stores the origin with the calendar; no
// response read during a later sync can move the credentials again.
//
// A home may not leave HTTPS for plain HTTP.
func (c *Client) ForHome(home string) (*Client, error) {
	ref, err := url.Parse(home)
	if err != nil {
		return nil, err
	}
	target := c.base.ResolveReference(ref)
	if sameOrigin(target, c.base) {
		return c, nil
	}
	if target.Scheme != "https" && target.Scheme != c.base.Scheme {
		return nil, fmt.Errorf("%w: the calendar home is at %s://%s",
			ErrForeignOrigin, target.Scheme, target.Host)
	}
	return New(Config{
		ServerURL:       target.Scheme + "://" + target.Host,
		Username:        c.username,
		Password:        c.password,
		HTTPClient:      c.unbound,
		PlainHTTPClient: c.plain,
	})
}

// Absolute is an href as the full URL this client would request.
func (c *Client) Absolute(href string) (string, error) {
	return c.resolve(href)
}

func (c *Client) request(
	ctx context.Context, method, href string, depth string, body []byte, contentType string,
	headers map[string]string,
) (*http.Response, []byte, error) {
	target, err := c.resolve(href)
	if err != nil {
		return nil, nil, err
	}

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, nil, err
	}

	req.SetBasicAuth(c.username, c.password)
	if depth != "" {
		req.Header.Set("Depth", depth)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, nil, err
	}

	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return resp, raw, ErrUnauthorized
	case http.StatusForbidden:
		return resp, raw, ErrForbidden
	case http.StatusNotFound:
		return resp, raw, ErrNotFound
	case http.StatusPreconditionFailed:
		// The ETag did not match: somebody changed the resource since it was
		// read. Overwriting anyway would discard their edit.
		return resp, raw, ErrPreconditionFailed
	}
	if resp.StatusCode >= 400 {
		return resp, raw, fmt.Errorf("caldav: %s %s: %s", method, href, resp.Status)
	}
	return resp, raw, nil
}

// resolve turns an href, which servers return as an absolute path, into a URL.
func (c *Client) resolve(href string) (string, error) {
	if href == "" {
		return c.base.String(), nil
	}
	ref, err := url.Parse(href)
	if err != nil {
		return "", err
	}
	// An href comes from the server's response, and the request built from it
	// carries the password, so it may not name anywhere else.
	target := c.base.ResolveReference(ref)
	if !sameOrigin(target, c.base) {
		return "", fmt.Errorf("%w: href points at %s://%s", ErrForeignOrigin, target.Scheme, target.Host)
	}
	return target.String(), nil
}

// multistatus is the WebDAV 207 response envelope.
type multistatus struct {
	XMLName   xml.Name   `xml:"DAV: multistatus"`
	Responses []response `xml:"DAV: response"`
	// SyncToken appears on a sync-collection report.
	SyncToken string `xml:"DAV: sync-token"`
}

type response struct {
	Href     string     `xml:"DAV: href"`
	Status   string     `xml:"DAV: status"`
	PropStat []propStat `xml:"DAV: propstat"`
}

type propStat struct {
	Status string `xml:"DAV: status"`
	Prop   prop   `xml:"DAV: prop"`
}

type prop struct {
	DisplayName  string       `xml:"DAV: displayname"`
	ResourceType resourceType `xml:"DAV: resourcetype"`
	ETag         string       `xml:"DAV: getetag"`
	CurrentUser  href         `xml:"DAV: current-user-principal"`
	CalendarHome href         `xml:"urn:ietf:params:xml:ns:caldav calendar-home-set"`
	CTag         string       `xml:"http://calendarserver.org/ns/ getctag"`
	SupportedSet supportedSet `xml:"urn:ietf:params:xml:ns:caldav supported-calendar-component-set"`
	CalendarData string       `xml:"urn:ietf:params:xml:ns:caldav calendar-data"`
	SyncToken    string       `xml:"DAV: sync-token"`
}

type href struct {
	Href string `xml:"DAV: href"`
}

type resourceType struct {
	Calendar   *struct{} `xml:"urn:ietf:params:xml:ns:caldav calendar"`
	Collection *struct{} `xml:"DAV: collection"`
}

type supportedSet struct {
	Comps []struct {
		Name string `xml:"name,attr"`
	} `xml:"comp"`
}

// ok reports whether a propstat carried a 2xx status.
func (p propStat) ok() bool { return strings.Contains(p.Status, " 2") }

func parseMultistatus(body []byte) (multistatus, error) {
	var ms multistatus
	if err := xml.Unmarshal(body, &ms); err != nil {
		return multistatus{}, fmt.Errorf("caldav: malformed multistatus: %w", err)
	}
	return ms, nil
}

// Principal is the authenticated user's principal URL.
func (c *Client) Principal(ctx context.Context) (string, error) {
	body := []byte(`<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:"><d:prop><d:current-user-principal/></d:prop></d:propfind>`)

	_, raw, err := c.request(ctx, "PROPFIND", "", depthZero, body, "application/xml; charset=utf-8", nil)
	if err != nil {
		return "", err
	}
	ms, err := parseMultistatus(raw)
	if err != nil {
		return "", err
	}
	for _, r := range ms.Responses {
		for _, ps := range r.PropStat {
			if ps.ok() && ps.Prop.CurrentUser.Href != "" {
				return ps.Prop.CurrentUser.Href, nil
			}
		}
	}
	return "", ErrNoCalendarHome
}

// CalendarHome is the collection holding a principal's calendars.
func (c *Client) CalendarHome(ctx context.Context, principal string) (string, error) {
	body := []byte(`<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:prop><c:calendar-home-set/></d:prop>
</d:propfind>`)

	_, raw, err := c.request(ctx, "PROPFIND", principal, depthZero, body, "application/xml; charset=utf-8", nil)
	if err != nil {
		return "", err
	}
	ms, err := parseMultistatus(raw)
	if err != nil {
		return "", err
	}
	for _, r := range ms.Responses {
		for _, ps := range r.PropStat {
			if ps.ok() && ps.Prop.CalendarHome.Href != "" {
				return ps.Prop.CalendarHome.Href, nil
			}
		}
	}
	return "", ErrNoCalendarHome
}

// Calendar is a discovered calendar collection.
type Calendar struct {
	Href        string
	DisplayName string
	// CTag changes when anything in the collection changes. It says only that
	// something moved, never what, so it is a cheap "is a sync worth running"
	// check rather than a substitute for one.
	CTag string
	// SupportsVEVENT and SupportsVTODO come from the server's advertised
	// component set. VTODO is what allows a real to-do with a completion
	// status; without it a task can only be an event.
	SupportsVEVENT bool
	SupportsVTODO  bool
}

// ListCalendars discovers the calendars in a home collection.
func (c *Client) ListCalendars(ctx context.Context, home string) ([]Calendar, error) {
	body := []byte(`<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:cs="http://calendarserver.org/ns/">
  <d:prop>
    <d:resourcetype/>
    <d:displayname/>
    <cs:getctag/>
    <c:supported-calendar-component-set/>
  </d:prop>
</d:propfind>`)

	_, raw, err := c.request(ctx, "PROPFIND", home, depthOne, body, "application/xml; charset=utf-8", nil)
	if err != nil {
		return nil, err
	}
	ms, err := parseMultistatus(raw)
	if err != nil {
		return nil, err
	}

	var out []Calendar
	for _, r := range ms.Responses {
		for _, ps := range r.PropStat {
			if !ps.ok() || ps.Prop.ResourceType.Calendar == nil {
				continue
			}
			cal := Calendar{
				Href:        r.Href,
				DisplayName: ps.Prop.DisplayName,
				CTag:        ps.Prop.CTag,
			}
			// An empty component set means the server did not say, and RFC
			// 4791 treats that as supporting everything.
			if len(ps.Prop.SupportedSet.Comps) == 0 {
				cal.SupportsVEVENT, cal.SupportsVTODO = true, true
			}
			for _, comp := range ps.Prop.SupportedSet.Comps {
				switch strings.ToUpper(comp.Name) {
				case "VEVENT":
					cal.SupportsVEVENT = true
				case "VTODO":
					cal.SupportsVTODO = true
				}
			}
			out = append(out, cal)
		}
	}
	return out, nil
}

// Object is one calendar resource.
type Object struct {
	Href string
	// ETag is the entity tag exactly as the server gave it, quotes and any
	// weak prefix included. A server compares If-Match with the quoted form.
	ETag string
	Data string
}

// IfMatch is a stored ETag as an If-Match value, or "" when it cannot be one.
//
// A weak validator never satisfies If-Match (RFC 9110, 13.1.1), and neither
// does a missing one. A bare value is one stored before the quotes were kept.
func IfMatch(etag string) string {
	etag = strings.TrimSpace(etag)
	switch {
	case etag == "", strings.HasPrefix(etag, "W/"):
		return ""
	case strings.HasPrefix(etag, `"`):
		return etag
	default:
		return `"` + etag + `"`
	}
}

// Put writes a calendar object.
//
// The ETag rules are what make concurrent edits safe. If-None-Match: * creates
// only when nothing is there, so a retry after a lost response does not
// overwrite the resource it already created. If-Match writes only when the
// resource is still what was read, so an edit made on the server since then is
// reported rather than silently discarded.
func (c *Client) Put(ctx context.Context, href, data, ifMatch string, create bool) (string, error) {
	headers := map[string]string{}
	switch {
	case create:
		headers["If-None-Match"] = "*"
	case IfMatch(ifMatch) != "":
		headers["If-Match"] = IfMatch(ifMatch)
	}

	resp, _, err := c.request(ctx, http.MethodPut, href, "", []byte(data),
		"text/calendar; charset=utf-8", headers)
	if err != nil {
		return "", err
	}

	// Servers may return the new ETag directly, or nothing at all, in which
	// case the caller reads it back.
	return strings.TrimSpace(resp.Header.Get("ETag")), nil
}

// Delete removes a calendar object.
func (c *Client) Delete(ctx context.Context, href, ifMatch string) error {
	headers := map[string]string{}
	if IfMatch(ifMatch) != "" {
		headers["If-Match"] = IfMatch(ifMatch)
	}
	_, _, err := c.request(ctx, http.MethodDelete, href, "", nil, "", headers)
	if errors.Is(err, ErrNotFound) {
		// Already gone is the desired end state.
		return nil
	}
	return err
}

// Get reads one calendar object.
func (c *Client) Get(ctx context.Context, href string) (Object, error) {
	resp, raw, err := c.request(ctx, http.MethodGet, href, "", nil, "", nil)
	if err != nil {
		return Object{}, err
	}
	return Object{
		Href: href,
		ETag: strings.TrimSpace(resp.Header.Get("ETag")),
		Data: string(raw),
	}, nil
}

// ListObjectETags returns the href and ETag of every object in a collection.
//
// The fallback when a server has no sync-collection support. It costs a full
// listing, but per-resource ETags still make the actual downloads incremental:
// only the objects whose ETag changed are fetched.
func (c *Client) ListObjectETags(ctx context.Context, calendarHref string) ([]Object, error) {
	body := []byte(`<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:"><d:prop><d:getetag/></d:prop></d:propfind>`)

	_, raw, err := c.request(ctx, "PROPFIND", calendarHref, depthOne, body,
		"application/xml; charset=utf-8", nil)
	if err != nil {
		return nil, err
	}
	ms, err := parseMultistatus(raw)
	if err != nil {
		return nil, err
	}

	var out []Object
	for _, r := range ms.Responses {
		// The collection itself appears in the listing and has no ETag.
		if strings.TrimSuffix(r.Href, "/") == strings.TrimSuffix(calendarHref, "/") {
			continue
		}
		for _, ps := range r.PropStat {
			if ps.ok() && ps.Prop.ETag != "" {
				out = append(out, Object{Href: r.Href, ETag: strings.TrimSpace(ps.Prop.ETag)})
			}
		}
	}
	return out, nil
}

// SyncResult is one pass of a collection sync.
type SyncResult struct {
	Changed []Object
	// Deleted holds hrefs the server reported as removed. A CalDAV deletion is
	// a deletion, not a completion, exactly as on Google.
	Deleted []string
	// NextToken continues the next sync. Empty means the server has no
	// sync-collection support and the ETag listing is the fallback.
	NextToken string
}

// SyncCollection runs an RFC 6578 sync-collection report.
//
// Preferred over a full listing where the server supports it: it reports
// deletions explicitly, which an ETag listing can only infer from absence.
func (c *Client) SyncCollection(ctx context.Context, calendarHref, syncToken string) (SyncResult, error) {
	body := []byte(`<?xml version="1.0" encoding="utf-8"?>
<d:sync-collection xmlns:d="DAV:">
  <d:sync-token>` + xmlEscape(syncToken) + `</d:sync-token>
  <d:sync-level>1</d:sync-level>
  <d:prop><d:getetag/></d:prop>
</d:sync-collection>`)

	_, raw, err := c.request(ctx, "REPORT", calendarHref, depthOne, body,
		"application/xml; charset=utf-8", nil)
	if err != nil {
		return SyncResult{}, err
	}
	ms, err := parseMultistatus(raw)
	if err != nil {
		return SyncResult{}, err
	}

	out := SyncResult{NextToken: ms.SyncToken}
	for _, r := range ms.Responses {
		// A 404 inside the report is how a deletion is announced.
		if strings.Contains(r.Status, "404") {
			out.Deleted = append(out.Deleted, r.Href)
			continue
		}
		for _, ps := range r.PropStat {
			if ps.ok() && ps.Prop.ETag != "" {
				out.Changed = append(out.Changed, Object{
					Href: r.Href, ETag: strings.TrimSpace(ps.Prop.ETag),
				})
			}
		}
	}
	return out, nil
}

// MultiGet fetches several objects in one request.
//
// One round trip instead of one per resource, which matters on a home server
// behind a domestic connection.
func (c *Client) MultiGet(ctx context.Context, calendarHref string, hrefs []string) ([]Object, error) {
	if len(hrefs) == 0 {
		return nil, nil
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>
<c:calendar-multiget xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:prop><d:getetag/><c:calendar-data/></d:prop>`)
	for _, h := range hrefs {
		b.WriteString("<d:href>" + xmlEscape(h) + "</d:href>")
	}
	b.WriteString(`</c:calendar-multiget>`)

	_, raw, err := c.request(ctx, "REPORT", calendarHref, depthOne, []byte(b.String()),
		"application/xml; charset=utf-8", nil)
	if err != nil {
		return nil, err
	}
	ms, err := parseMultistatus(raw)
	if err != nil {
		return nil, err
	}

	var out []Object
	for _, r := range ms.Responses {
		for _, ps := range r.PropStat {
			if ps.ok() && ps.Prop.CalendarData != "" {
				out = append(out, Object{
					Href: r.Href,
					ETag: strings.TrimSpace(ps.Prop.ETag),
					Data: ps.Prop.CalendarData,
				})
			}
		}
	}
	return out, nil
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
