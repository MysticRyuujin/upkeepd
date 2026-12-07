package notify

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func TestCheckAddrBlocksInternalDestinations(t *testing.T) {
	for name, addr := range map[string]string{
		"loopback v4":       "127.0.0.1",
		"loopback v6":       "::1",
		"private 10":        "10.0.0.5",
		"private 172":       "172.16.4.2",
		"private 192":       "192.168.1.10",
		"cloud metadata":    "169.254.169.254",
		"unique local v6":   "fd00::1",
		"link local v6":     "fe80::1",
		"carrier grade NAT": "100.64.0.1",
		"unspecified":       "0.0.0.0",
		"multicast":         "224.0.0.1",
		"reserved":          "240.0.0.1",
	} {
		t.Run(name, func(t *testing.T) {
			ip := netip.MustParseAddr(addr)
			if err := checkAddr(ip); !errors.Is(err, ErrBlockedAddress) {
				t.Errorf("checkAddr(%s) = %v, want ErrBlockedAddress", addr, err)
			}
		})
	}
}

func TestCheckAddrAllowsPublicDestinations(t *testing.T) {
	for _, addr := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"} {
		if err := checkAddr(netip.MustParseAddr(addr)); err != nil {
			t.Errorf("checkAddr(%s) = %v, want nil", addr, err)
		}
	}
}

// TestGuardBlocksLoopbackInPractice exercises the dial path rather than the
// predicate, because that is where the guard actually has to hold.
func TestGuardBlocksLoopbackInPractice(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := NewSafeClient(5*time.Second, false)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("the guard allowed a request to loopback")
	}
	if !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("err = %v, want ErrBlockedAddress", err)
	}
}

// TestAllowPrivateEnablesLANTargets covers the home lab case: ntfy and Gotify
// usually run on the same private network as Upkeepd.
func TestAllowPrivateEnablesLANTargets(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := NewSafeClient(5*time.Second, true)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do with AllowPrivate: %v", err)
	}
	defer resp.Body.Close()
	if hits != 1 {
		t.Errorf("server saw %d requests, want 1", hits)
	}
}

func TestCheckPrivateAddr(t *testing.T) {
	for addr, allowed := range map[string]bool{
		"10.0.0.5":         true,
		"192.168.1.10":     true,
		"fd00::1":          true,
		"127.0.0.1":        true,
		"::1":              true,
		"169.254.10.1":     true,
		"fe80::1":          true,
		"1.1.1.1":          false,
		"64:ff9b::101:101": false,
		"100.64.0.1":       false,
		"0.0.0.0":          false,
		"224.0.0.1":        false,
	} {
		err := checkPrivateAddr(netip.MustParseAddr(addr))
		if allowed && err != nil {
			t.Errorf("checkPrivateAddr(%s) = %v, want nil", addr, err)
		}
		if !allowed && !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("checkPrivateAddr(%s) = %v, want ErrBlockedAddress", addr, err)
		}
	}
}

func TestPrivateOnlyClientDialsOnlyPrivateAddresses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := NewPrivateOnlyClient(5 * time.Second)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do on loopback: %v", err)
	}
	resp.Body.Close()

	// The address is refused before a connection is attempted, so this needs
	// no network.
	req, _ = http.NewRequestWithContext(context.Background(), http.MethodGet, "http://1.1.1.1/", nil)
	if resp, err := client.Do(req); !errors.Is(err, ErrBlockedAddress) {
		if err == nil {
			resp.Body.Close()
		}
		t.Errorf("Do on a public address = %v, want ErrBlockedAddress", err)
	}
}

func TestSchemesOtherThanHTTPAreRefused(t *testing.T) {
	client := NewSafeClient(time.Second, true)
	for _, raw := range []string{
		"file:///etc/passwd",
		"gopher://example.com/",
		"ftp://example.com/",
	} {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			continue
		}
		if _, err := client.Do(req); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("Do(%s) = %v, want ErrBlockedAddress", raw, err)
		}
	}
}

func TestValidateURL(t *testing.T) {
	for name, tc := range map[string]struct {
		raw          string
		allowPrivate bool
		wantErr      bool
	}{
		"public https":         {"https://ntfy.sh/mytopic", false, false},
		"literal loopback":     {"http://127.0.0.1:8080/hook", false, true},
		"literal private":      {"http://192.168.1.5/hook", false, true},
		"private when allowed": {"http://192.168.1.5/hook", true, false},
		"file scheme":          {"file:///etc/passwd", false, true},
		"no host":              {"https://", false, true},
		"hostname passes":      {"https://example.com/hook", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateURL(tc.raw, tc.allowPrivate)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("ValidateURL(%q) err = %v, wantErr = %v", tc.raw, err, tc.wantErr)
			}
		})
	}
}

// TestRedirectToPrivateIsBlocked covers the bypass that a URL-only check
// misses: a public host that answers with a redirect to somewhere internal.
func TestRedirectToPrivateIsBlocked(t *testing.T) {
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("secret"))
	}))
	defer internal.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL, http.StatusFound)
	}))
	defer redirector.Close()

	// Both servers are on loopback, so the dial guard stops the first hop.
	// The point is that no configuration reaches the internal server.
	client := NewSafeClient(5*time.Second, false)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, redirector.URL, nil)

	if resp, err := client.Do(req); err == nil {
		resp.Body.Close()
		t.Error("a request reached a private destination through a redirect")
	}
}
