package auth

import (
	"net/http/httptest"
	"testing"
)

func TestBearerTokenHeaderValidation(t *testing.T) {
	for _, tc := range []struct {
		header string
		valid  bool
	}{
		{"Bearer upk_secret", true},
		{"bearer upk_secret", true},
		{"BEARER  upk_secret", true},
		{"Bearer ", false},
		{"Basic upk_secret", false},
		{"Bearer upk_secret another", false},
		{"Bearer upk_secret,another", false},
	} {
		t.Run(tc.header, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.Header.Set("Authorization", tc.header)
			secret, ok := BearerToken(r)
			if ok != tc.valid || ok && secret != "upk_secret" {
				t.Fatalf("BearerToken = %q, %v", secret, ok)
			}
		})
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Add("Authorization", "Bearer first")
	r.Header.Add("Authorization", "Bearer second")
	if _, ok := BearerToken(r); ok {
		t.Fatal("accepted duplicate Authorization headers")
	}
}
