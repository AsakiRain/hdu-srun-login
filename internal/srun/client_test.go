package srun

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func testClient(t *testing.T, transport roundTripFunc) *Client {
	t.Helper()
	c, err := NewClient("", "", nil, InterfacePolicy{}, Endpoints{})
	if err != nil {
		t.Fatal(err)
	}
	c.paths[0].httpClient.Transport = transport
	return c
}

func testResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func TestProbeTimeoutIndependentOfStatus(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	c := testClient(t, func(req *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		deadline, ok := req.Context().Deadline()
		remaining := time.Until(deadline)
		if !ok || (n <= 2 && remaining > 100*time.Millisecond) || (n == 3 && (remaining < time.Second || remaining > 2*time.Second)) {
			t.Errorf("request %d unexpected deadline: %v", n, remaining)
		}
		if req.URL.Host == DefaultLoginIP {
			close(started)
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		select {
		case <-started:
		case <-req.Context().Done():
			t.Error("probes did not overlap")
		}
		if req.Context().Err() != nil {
			t.Error("request expired before response")
		}
		return testResponse(200, `{"error":"ok"}`), nil
	})
	c.endpoints.ProbeTimeout = 100 * time.Millisecond
	c.endpoints.StatusTimeout = 2 * time.Second
	if _, err := c.Check(context.Background()); err != nil || calls.Load() != 3 || c.Host != "http://"+DefaultPortalIP {
		t.Fatalf("calls=%d host=%s error=%v", calls.Load(), c.Host, err)
	}
}

func TestEnsureHostSelection(t *testing.T) {
	for _, tc := range []struct {
		name          string
		login, portal bool
		want          string
	}{
		{"both", true, true, "http://" + DefaultPortalIP},
		{"teaching", true, false, "http://" + DefaultLoginIP},
		{"residential only", false, true, "http://" + DefaultPortalIP},
		{"neither", false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen := map[string]int{}
			var mu sync.Mutex
			c := testClient(t, func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				seen[req.URL.Host]++
				mu.Unlock()
				if req.Method != http.MethodGet || req.URL.Path != "/cgi-bin/rad_user_info" {
					t.Errorf("unexpected probe: %s %s", req.Method, req.URL.Path)
				}
				q := req.URL.Query()
				if len(q) != 2 || q.Get("callback") == "" || q.Get("_") == "" {
					t.Errorf("unexpected probe query: %v", q)
				}
				available := req.URL.Host == DefaultLoginIP && tc.login || req.URL.Host == DefaultPortalIP && tc.portal
				if !available {
					return nil, errors.New("unreachable")
				}
				return testResponse(200, q.Get("callback")+`({"error":"not_online_error"});`), nil
			})
			err := c.ensureHost(context.Background())
			if (tc.want == "") != errors.Is(err, ErrNoLoginHost) || (tc.want != "" && err != nil) {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.Host != tc.want {
				t.Fatalf("host = %q, want %q", c.Host, tc.want)
			}
			if seen[DefaultLoginIP] != 1 || seen[DefaultPortalIP] != 1 || len(seen) != 2 {
				t.Fatalf("unexpected probes: %v", seen)
			}
			if tc.want != "" {
				if err := c.ensureHost(context.Background()); err != nil {
					t.Fatal(err)
				}
				if seen[DefaultLoginIP] != 1 || seen[DefaultPortalIP] != 1 {
					t.Fatal("cached host was probed again")
				}
			}
		})
	}
}

func TestProbeRejectsInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"forbidden", 403, `{"error":"ok"}`},
		{"server error", 502, `{"error":"ok"}`},
		{"redirect", 302, `{"error":"ok"}`},
		{"html", 200, "<html>此页面只能在内网访问</html>"},
		{"malformed", 200, "{"},
		{"missing error", 200, "{}"},
		{"empty error", 200, `{"error":""}`},
		{"wrong type", 200, `{"error":1}`},
		{"null", 200, "null"},
		{"array", 200, "[]"},
		{"wrong callback", 200, `other({"error":"ok"})`},
		{"oversized", 200, strings.Repeat(" ", 1024*1024+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(*http.Request) (*http.Response, error) { return testResponse(tc.status, tc.body), nil })
			if err := c.ensureHost(context.Background()); !errors.Is(err, ErrNoLoginHost) {
				t.Fatalf("error = %v", err)
			}
			if c.Host != "" {
				t.Fatalf("invalid host selected: %s", c.Host)
			}
		})
	}
}

func TestCheckUsesSelectedEndpoint(t *testing.T) {
	var seen []string
	var mu sync.Mutex
	c := testClient(t, func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		seen = append(seen, req.URL.Host)
		mu.Unlock()
		return testResponse(200, `{"error":"ok"}`), nil
	})
	result, err := c.Check(context.Background())
	if err != nil || result["error"] != "ok" {
		t.Fatalf("result = %v, error = %v", result, err)
	}
	if len(seen) != 3 || seen[0] == seen[1] || seen[2] != DefaultPortalIP {
		t.Fatalf("requests = %v", seen)
	}
}

func TestProbeCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := testClient(t, func(req *http.Request) (*http.Response, error) {
		cancel()
		return nil, req.Context().Err()
	})
	if err := c.ensureHost(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if c.Host != "" {
		t.Fatal("selected host after cancellation")
	}
}

func TestAuthenticationStopsWhenNoEndpointAvailable(t *testing.T) {
	for _, operation := range []string{"login", "logout"} {
		t.Run(operation, func(t *testing.T) {
			var count atomic.Int32
			c := testClient(t, func(req *http.Request) (*http.Response, error) {
				count.Add(1)
				if req.URL.Path != "/cgi-bin/rad_user_info" || len(req.URL.Query()) != 2 {
					t.Errorf("unexpected authentication request: %s", req.URL.Path)
				}
				return testResponse(200, "<html>unavailable</html>"), nil
			})
			c.Username, c.Password = "test-user", "test-password"
			var err error
			if operation == "login" {
				_, err = c.Login(context.Background())
			} else {
				_, err = c.Logout(context.Background())
			}
			if !errors.Is(err, ErrNoLoginHost) {
				t.Fatalf("error = %v", err)
			}
			if count.Load() != 2 {
				t.Fatalf("probe count = %d, want 2", count.Load())
			}
		})
	}
}

func TestEndpoints(t *testing.T) {
	for _, tc := range []struct {
		name        string
		input, want Endpoints
		invalid     bool
	}{
		{"defaults", Endpoints{}, Endpoints{DefaultLoginIP, DefaultPortalIP, 5 * time.Second, 5 * time.Second}, false},
		{"override", Endpoints{"10.0.0.1", "10.0.0.2", time.Second, 2 * time.Second}, Endpoints{"10.0.0.1", "10.0.0.2", time.Second, 2 * time.Second}, false},
		{"partial", Endpoints{LoginIP: "10.0.0.1"}, Endpoints{"10.0.0.1", DefaultPortalIP, DefaultProbeTimeout, DefaultStatusTimeout}, false},
		{"domain", Endpoints{LoginIP: "login.hdu.edu.cn"}, Endpoints{}, true},
		{"url", Endpoints{PortalIP: "http://192.168.112.97"}, Endpoints{}, true},
		{"port", Endpoints{LoginIP: "192.168.112.30:80"}, Endpoints{}, true},
		{"ipv6", Endpoints{LoginIP: "::1"}, Endpoints{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewClient("", "", nil, InterfacePolicy{}, tc.input)
			if (err != nil) != tc.invalid {
				t.Fatalf("error = %v", err)
			}
			if tc.invalid {
				return
			}
			if c.endpoints != tc.want {
				t.Fatalf("endpoints = %+v, want %+v", c.endpoints, tc.want)
			}
			c.paths[0].httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != tc.want.LoginIP && req.URL.Host != tc.want.PortalIP {
					t.Errorf("unexpected destination: %s", req.URL.Host)
				}
				return testResponse(200, `{"error":"ok"}`), nil
			})
			if err := c.ensureHost(context.Background()); err != nil {
				t.Fatal(err)
			}
			if c.Host != "http://"+tc.want.PortalIP {
				t.Fatalf("host = %s", c.Host)
			}
		})
	}
}

func TestDirectTransportAndRedirect(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	c, err := NewClient("", "", nil, InterfacePolicy{}, Endpoints{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.paths[0].httpClient.CloseIdleConnections()
	if c.paths[0].httpClient.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("environment proxy enabled")
	}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Redirect(w, r, "/redirected", http.StatusFound)
	}))
	defer server.Close()
	if _, err := c.paths[0].getHost(context.Background(), server.URL, "/", nil); err == nil {
		t.Fatal("redirect accepted")
	}
	if requests != 1 {
		t.Fatalf("followed redirect: %d requests", requests)
	}
}

func TestDecodeJSONP(t *testing.T) {
	for _, body := range []string{
		`{"error":"ok"}`,
		`cb({"error":"ok"})`,
		`  cb({"error":"ok"});  `,
	} {
		var result map[string]any
		if err := decodeJSONP([]byte(body), "cb", &result); err != nil || result["error"] != "ok" {
			t.Fatalf("body %q: %v, %v", body, result, err)
		}
	}
	for _, body := range []string{
		`wrong({"error":"ok"})`,
		`cb({"error":"ok"});garbage`,
		`<html>cb({"error":"ok"})</html>`,
	} {
		var result map[string]any
		if err := decodeJSONP([]byte(body), "cb", &result); err == nil {
			t.Fatalf("accepted %q", body)
		}
	}
}
