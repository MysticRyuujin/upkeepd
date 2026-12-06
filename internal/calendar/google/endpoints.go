package google

import (
	"net/http"
	"time"
)

// Endpoints are the Google URLs the API client and the token calls reach.
//
// Production is the only value outside tests. A test points every field at
// one stub server, so the calls the sync makes can be checked, not only the
// decisions that lead to them.
type Endpoints struct {
	CalendarURL string
	TasksURL    string
	UserInfoURL string
	TokenURL    string
	RevokeURL   string
}

// Production is Google itself.
var Production = Endpoints{
	CalendarURL: "https://www.googleapis.com/calendar/v3",
	TasksURL:    "https://tasks.googleapis.com/tasks/v1",
	UserInfoURL: "https://openidconnect.googleapis.com/v1/userinfo",
	TokenURL:    "https://oauth2.googleapis.com/token",
	RevokeURL:   "https://oauth2.googleapis.com/revoke",
}

// Client builds an API client for an access token.
func (e Endpoints) Client(accessToken string) *Client {
	return &Client{
		// A generous timeout: a full sync page can be large, and a household
		// instance often sits behind a slow home connection.
		http:        &http.Client{Timeout: 60 * time.Second},
		accessToken: accessToken,
		endpoints:   e,
	}
}
