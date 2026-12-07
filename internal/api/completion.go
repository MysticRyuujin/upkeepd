package api

import (
	"errors"
	"html/template"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/service"
)

// The completion link is an anonymous bearer capability. Everything below
// exists because a signature stops forgery but gives no secrecy, no
// revocation, and no proof that a human clicked.

// completionHeaders hardens every response on this path.
func completionHeaders(w http.ResponseWriter) {
	h := w.Header()
	// The token is in the URL, so nothing about this page may be stored or
	// passed on: no-store keeps it out of shared caches, and the referrer
	// policy keeps it out of the Referer of anything on another origin.
	//
	// same-origin, not no-referrer: under no-referrer a browser sends the
	// form's POST with "Origin: null". Over https Sec-Fetch-Site still
	// identifies the request, but a browser omits that header on plain http,
	// and then the origin check refused the page's own button.
	h.Set("Cache-Control", "no-store, no-cache, must-revalidate, private")
	h.Set("Referrer-Policy", "same-origin")
	// The page loads nothing at all, so the policy can say exactly that. A
	// third-party asset here would leak the URL to whoever served it.
	h.Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	h.Set("X-Robots-Tag", "noindex, nofollow, noarchive")
}

// handleCompletionPage renders the confirmation for a completion link.
//
// GET, HEAD, and OPTIONS are strictly read-only. Link prefetchers, mail
// gateways, calendar preview crawlers, and corporate antivirus scanners all
// follow URLs they find; any of them completing a chore would be a bug users
// could never diagnose. Nothing here writes.
func (s *Server) handleCompletionPage(w http.ResponseWriter, r *http.Request) {
	completionHeaders(w)
	token := chiURLParam(r, "token")

	target, err := s.links.Resolve(r.Context(), token)
	if err != nil {
		s.renderCompletion(w, r, completionView{
			Status:  statusForLinkError(err),
			Heading: headingForLinkError(err),
			Message: messageForLinkError(err),
		})
		return
	}

	if target.AlreadyComplete {
		s.renderCompletion(w, r, completionView{
			Status:  http.StatusOK,
			Heading: "Already done",
			Message: target.TaskTitle + " is already marked complete.",
			Task:    target.TaskTitle,
		})
		return
	}

	s.renderCompletion(w, r, completionView{
		Status:  http.StatusOK,
		Heading: "Mark this done?",
		Task:    target.TaskTitle,
		Due:     formatDue(target.DueAt, target.Timezone, target.AllDay),
		// The button posts back to the same URL. Rendering the form is the
		// only thing a GET does.
		ShowConfirm: true,
	})
}

// handleCompletionSubmit performs the completion.
//
// POST only, and origin-checked. That combination is what stops a scanner
// following the link, and stops a cross-site page acting for a signed-in user.
func (s *Server) handleCompletionSubmit(w http.ResponseWriter, r *http.Request) {
	completionHeaders(w)

	if err := auth.CheckOrigin(r, s.cfg.BaseURL); err != nil {
		s.renderCompletion(w, r, completionView{
			Status:  http.StatusForbidden,
			Heading: "Blocked",
			Message: "That request did not come from Upkeepd.",
		})
		return
	}

	token := chiURLParam(r, "token")

	result, err := s.links.Complete(r.Context(), token, s.actorFrom(r))
	if err != nil {
		s.renderCompletion(w, r, completionView{
			Status:  statusForLinkError(err),
			Heading: headingForLinkError(err),
			Message: messageForLinkError(err),
		})
		return
	}

	view := completionView{
		Status:  http.StatusOK,
		Heading: "Done",
		Message: "Marked complete.",
	}
	if result.AlreadyComplete {
		view.Heading = "Already done"
		view.Message = "This was already marked complete."
	}
	if result.NextDue != nil {
		view.Message += " Next due " + formatDate(*result.NextDue, result.Timezone) + "."
	}
	s.renderCompletion(w, r, view)
}

// actorFrom attributes the completion to a signed-in user when the tap
// happens to come from a browser that has a session, so the history says who
// did it rather than "someone with the link". Anonymous is the normal case,
// because the link is usually followed from a phone's calendar app.
func (s *Server) actorFrom(r *http.Request) *uuid.UUID {
	secret, ok := auth.SessionSecret(r, s.cfg.BaseURL)
	if !ok {
		return nil
	}
	sess, err := s.accounts.Authenticate(r.Context(), secret)
	if err != nil || !sess.MFASatisfied {
		return nil
	}
	return &sess.User.ID
}

// formatDue renders a due instant in the occurrence's own zone.
//
// Formatting the raw timestamp would render it in UTC, which is a different
// clock reading and, either side of midnight, a different day.
func formatDue(at time.Time, timezone string, allDay bool) string {
	if at.IsZero() {
		return ""
	}
	if allDay {
		return formatDate(at, timezone)
	}
	return inZone(at, timezone).Format("Monday 2 January, 15:04")
}

func formatDate(at time.Time, timezone string) string {
	return inZone(at, timezone).Format("2 January 2006")
}

func inZone(at time.Time, timezone string) time.Time {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return at.UTC()
	}
	return at.In(loc)
}

type completionView struct {
	Status      int
	Heading     string
	Message     string
	Task        string
	Due         string
	ShowConfirm bool
}

func (s *Server) renderCompletion(w http.ResponseWriter, r *http.Request, v completionView) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(v.Status)
	if r.Method == http.MethodHead {
		return
	}
	_ = completionTemplate.Execute(w, v)
}

func statusForLinkError(err error) int {
	switch {
	case errors.Is(err, service.ErrTokenRetired):
		return http.StatusGone
	default:
		return http.StatusNotFound
	}
}

func headingForLinkError(err error) string {
	if errors.Is(err, service.ErrTokenRetired) {
		return "No longer valid"
	}
	return "Link not valid"
}

func messageForLinkError(err error) string {
	if errors.Is(err, service.ErrTokenRetired) {
		// A schedule edit or a deletion retired it. Saying so beats a bare 404,
		// which reads as a broken app rather than an expired action.
		return "This task was rescheduled or removed, so this link no longer does anything. Open Upkeepd to see what is due now."
	}
	return "This link is not valid. It may have been mistyped, or it may belong to a different Upkeepd instance."
}

// The page is deliberately self-contained: no scripts, no fonts, no images,
// nothing fetched from anywhere. Any external request would hand the URL, and
// with it the capability, to whoever served it.
var completionTemplate = template.Must(template.New("completion").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex,nofollow">
<title>Upkeepd</title>
<style>
  :root { color-scheme: light dark; }
  body {
    margin: 0; min-height: 100vh; display: grid; place-items: center;
    font: 16px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif;
    background: #f8fafc; color: #0f172a; padding: 1.5rem;
  }
  main { width: 100%; max-width: 26rem; background: #fff; border: 1px solid #e2e8f0;
         border-radius: 12px; padding: 1.75rem; box-shadow: 0 1px 3px rgb(0 0 0 / .07); }
  h1 { margin: 0 0 .5rem; font-size: 1.35rem; }
  p { margin: .35rem 0; color: #475569; }
  .task { font-weight: 600; color: #0f172a; font-size: 1.05rem; }
  button { width: 100%; margin-top: 1.25rem; padding: .85rem 1rem; font-size: 1rem;
           font-weight: 600; color: #fff; background: #0f172a; border: 0;
           border-radius: 8px; cursor: pointer; }
  button:hover { background: #1e293b; }
  .muted { font-size: .85rem; color: #64748b; margin-top: 1.25rem; }
  @media (prefers-color-scheme: dark) {
    body { background: #0b1220; color: #e2e8f0; }
    main { background: #111827; border-color: #1f2937; }
    p { color: #94a3b8; }
    .task { color: #e2e8f0; }
    button { background: #38bdf8; color: #06263a; }
  }
</style>
</head>
<body>
<main>
  <h1>{{ .Heading }}</h1>
  {{ if .Task }}<p class="task">{{ .Task }}</p>{{ end }}
  {{ if .Due }}<p>Due {{ .Due }}</p>{{ end }}
  {{ if .Message }}<p>{{ .Message }}</p>{{ end }}
  {{ if .ShowConfirm }}
  <form method="post" action="">
    <button type="submit">Mark done</button>
  </form>
  <p class="muted">Anyone with this link can mark this task done. Turn action
  links off in the feed settings if that is not what you want.</p>
  {{ end }}
</main>
</body>
</html>
`))
