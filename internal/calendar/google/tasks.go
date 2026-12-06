package google

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Google Tasks is a separate API from Calendar, and it is the only Google
// surface with a real completion state. A Calendar event has no "done": its
// status is confirmed, tentative, or cancelled, and cancelled means deleted.
//
// The trade is that Tasks is a much poorer model:
//
//   - Due dates are date-only. The API accepts an RFC 3339 timestamp and then
//     discards the time part, so "bins out at 07:00" comes back as a date.
//   - There is no recurrence field at all. Every occurrence is a separate task.
//   - There is no push channel, so changes are found by polling.
//
// So Tasks is a companion to the calendar rather than a replacement: the event
// carries the schedule, and the task carries the tick box.

// TaskList is a Google Tasks list.
type TaskList struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// Task is the subset of the Google task resource Upkeepd uses.
type Task struct {
	ID    string `json:"id,omitempty"`
	Title string `json:"title,omitempty"`
	Notes string `json:"notes,omitempty"`
	// Due is date-only in practice. Google accepts a full timestamp and
	// returns midnight UTC, so the time of day cannot survive a round trip.
	Due string `json:"due,omitempty"`
	// Status is needsAction or completed. This is the field the whole
	// integration exists for.
	Status    string `json:"status,omitempty"`
	Completed string `json:"completed,omitempty"`
	Updated   string `json:"updated,omitempty"`
	Deleted   bool   `json:"deleted,omitempty"`
	Hidden    bool   `json:"hidden,omitempty"`
	// Links is read-only in the API, so the completion link goes in Notes.
	SelfLink string `json:"selfLink,omitempty"`
}

// Done reports a task the user has ticked off.
func (t Task) Done() bool { return t.Status == "completed" }

// CompletedAt parses when the task was marked done.
//
// This is what makes Tasks worth the trouble: it is a real completion time
// from the user's own device, so a completion-anchored schedule can be
// anchored on when the work was actually done.
func (t Task) CompletedAt() (time.Time, bool) {
	if t.Completed == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339, t.Completed)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

// DueDate formats a due date the way Tasks stores it.
//
// Deliberately date-only. Sending a time would be silently dropped, and then
// every comparison against what comes back would look like a change.
func DueDate(t time.Time) string {
	return t.UTC().Format("2006-01-02") + "T00:00:00.000Z"
}

func (c *Client) doTasks(ctx context.Context, method, path string, query url.Values, body, out any) error {
	return c.request(ctx, method, c.endpoints.TasksURL+path, query, body, out)
}

// ListTaskLists returns the account's task lists.
func (c *Client) ListTaskLists(ctx context.Context) ([]TaskList, error) {
	var out struct {
		Items []TaskList `json:"items"`
	}
	err := c.doTasks(ctx, http.MethodGet, "/users/@me/lists", nil, nil, &out)
	return out.Items, err
}

// CreateTaskList makes a list of Upkeepd's own, so chores do not mix into
// somebody's existing to-do list.
func (c *Client) CreateTaskList(ctx context.Context, title string) (TaskList, error) {
	var out TaskList
	err := c.doTasks(ctx, http.MethodPost, "/users/@me/lists", nil,
		map[string]string{"title": title}, &out)
	return out, err
}

// InsertTask creates a task.
//
// Unlike Calendar, the Tasks API does not accept a client-supplied id, so a
// lost response cannot be resolved by reusing an id. The mapping table is what
// makes this recoverable: a task with no stored mapping is found by listing
// and matched on its notes marker before a second one is created.
func (c *Client) InsertTask(ctx context.Context, listID string, t Task) (Task, error) {
	var out Task
	err := c.doTasks(ctx, http.MethodPost,
		"/lists/"+url.PathEscape(listID)+"/tasks", nil, t, &out)
	return out, err
}

// PatchTask updates the fields Upkeepd owns.
func (c *Client) PatchTask(ctx context.Context, listID, taskID string, t Task) (Task, error) {
	var out Task
	err := c.doTasks(ctx, http.MethodPatch,
		"/lists/"+url.PathEscape(listID)+"/tasks/"+url.PathEscape(taskID), nil, t, &out)
	return out, err
}

// DeleteTask removes a task.
func (c *Client) DeleteTask(ctx context.Context, listID, taskID string) error {
	err := c.doTasks(ctx, http.MethodDelete,
		"/lists/"+url.PathEscape(listID)+"/tasks/"+url.PathEscape(taskID), nil, nil, nil)
	var apiErr *APIError
	if errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusGone) {
		return nil
	}
	return err
}

// TaskPage is one page of a task listing.
type TaskPage struct {
	Items         []Task `json:"items"`
	NextPageToken string `json:"nextPageToken"`
}

// ListTasksInput drives one page request.
type ListTasksInput struct {
	ListID string
	// UpdatedMin limits the page to tasks changed since a point in time.
	// Tasks has no sync token and no push, so this is the whole of the
	// incremental story: poll, filtered by change time.
	UpdatedMin time.Time
	PageToken  string
	MaxResults int
}

// ListTasks fetches one page.
func (c *Client) ListTasks(ctx context.Context, in ListTasksInput) (TaskPage, error) {
	q := url.Values{}
	// Completed tasks are hidden by default, and they are the ones that matter
	// most here: a hidden task is one the user has just ticked off.
	q.Set("showCompleted", "true")
	q.Set("showHidden", "true")
	q.Set("showDeleted", "true")
	if !in.UpdatedMin.IsZero() {
		q.Set("updatedMin", in.UpdatedMin.UTC().Format(time.RFC3339))
	}
	if in.PageToken != "" {
		q.Set("pageToken", in.PageToken)
	}
	if in.MaxResults > 0 {
		q.Set("maxResults", strconv.Itoa(in.MaxResults))
	}

	var out TaskPage
	err := c.doTasks(ctx, http.MethodGet,
		"/lists/"+url.PathEscape(in.ListID)+"/tasks", q, nil, &out)
	return out, err
}

// TaskMarker is written into a task's notes so Upkeepd can recognize its own.
//
// Tasks has no extended properties, which is where the Calendar integration
// puts its marker, so the notes field is the only place available.
const TaskMarker = "upkeepd:"

// MarkTaskNotes builds the notes body carrying the marker and the link.
func MarkTaskNotes(occurrenceID, completionURL, userNotes string) string {
	body := TaskMarker + occurrenceID
	if userNotes != "" {
		body = userNotes + "\n\n" + body
	}
	if completionURL != "" {
		body += "\n" + completionURL
	}
	return body
}

// TaskOccurrenceID recovers the occurrence a task represents.
func TaskOccurrenceID(notes string) string {
	i := indexOf(notes, TaskMarker)
	if i < 0 {
		return ""
	}
	rest := notes[i+len(TaskMarker):]
	for j := 0; j < len(rest); j++ {
		if rest[j] == '\n' || rest[j] == '\r' || rest[j] == ' ' {
			return rest[:j]
		}
	}
	return rest
}

func indexOf(s, sub string) int { return strings.Index(s, sub) }
