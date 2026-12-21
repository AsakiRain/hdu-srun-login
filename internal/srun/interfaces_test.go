package srun

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type warningLog []string

func (l *warningLog) Logf(level, format string, args ...any) {
	if level == "WARNING" {
		*l = append(*l, fmt.Sprintf(format, args...))
	}
}

func TestInterfacePolicy(t *testing.T) {
	for _, tc := range []struct {
		mode  string
		names []string
		want  string
	}{
		{"", nil, "system"}, {"", []string{"WLAN"}, "manual"}, {"manual", nil, ""}, {"manual", []string{" "}, ""}, {"other", nil, ""}, {"auto", nil, "auto"}, {"system", []string{"X"}, "system"},
	} {
		p := InterfacePolicy{tc.mode, tc.names}
		if err := p.Validate(); (err != nil) != (tc.want == "") || (err == nil && p.EffectiveMode() != tc.want) {
			t.Errorf("%+v: %v", p, err)
		}
	}
	_, err := (InterfacePolicy{"manual", []string{"missing-interface-for-test"}}).bindings(noopLogger{})
	if !errors.Is(err, ErrNoLoginHost) {
		t.Fatalf("missing interface should not fall back to system: %v", err)
	}
}

func TestMultiInterfaceOrderAndAffinity(t *testing.T) {
	for _, tc := range []struct {
		first, second string
		conflict      bool
	}{
		{"teaching", "residential", true}, {"residential", "teaching", true}, {"teaching", "teaching", false}, {"unreachable", "residential", false},
	} {
		t.Run(tc.first+"-"+tc.second, func(t *testing.T) {
			var logs warningLog
			c, err := NewClient("test", "test", &logs, InterfacePolicy{}, Endpoints{ProbeTimeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			c.Close()
			c.paths = nil
			defer c.Close()
			var mu sync.Mutex
			var calls [2]int
			var deadline time.Time
			allStarted := make(chan struct{})
			want := 0
			if tc.first == "unreachable" {
				want = 1
			}
			areas := []string{tc.first, tc.second}
			wantHost := DefaultLoginIP
			if areas[want] == "residential" {
				wantHost = DefaultPortalIP
			}
			for i, area := range areas {
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					mu.Lock()
					calls[i]++
					probe := calls[i] <= 2
					if probe {
						d, _ := r.Context().Deadline()
						if deadline.IsZero() {
							deadline = d
						} else if !deadline.Equal(d) {
							t.Error("probes did not share a deadline")
						}
						if calls[0]+calls[1] == 4 {
							close(allStarted)
						}
					}
					mu.Unlock()
					if probe {
						select {
						case <-allStarted:
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
						if r.URL.Path != "/cgi-bin/rad_user_info" || len(r.URL.Query()) != 2 {
							t.Error("unexpected probe request")
						}
						if area == "unreachable" || (area == "teaching" && r.URL.Host == DefaultPortalIP) {
							return nil, errors.New("no route")
						}
					} else if i != want || r.URL.Host != wantHost {
						t.Errorf("wrong route %d %s for %s", i, r.URL.Host, r.URL.Path)
					}
					switch r.URL.Path {
					case "/cgi-bin/rad_user_info":
						return testResponse(200, `{"error":"ok","online_ip":"10.0.0.1","user_name":"test"}`), nil
					case "/srun_portal_pc":
						return testResponse(200, "10.0.0.1"), nil
					case "/cgi-bin/get_challenge":
						return testResponse(200, `{"challenge":"0123456789abcdef"}`), nil
					case "/cgi-bin/srun_portal":
						return testResponse(200, `{"suc_msg":"ok"}`), nil
					case "/cgi-bin/rad_user_dm":
						return testResponse(200, `{"error":"ok"}`), nil
					default:
						return nil, errors.New("unexpected request")
					}
				})
				c.paths = append(c.paths, &networkPath{binding: binding{name: []string{"ETH", "WLAN"}[i], index: 20 - i}, httpClient: &http.Client{Transport: transport}})
			}
			ctx := context.Background()
			if _, err := c.Check(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Login(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Logout(ctx); err != nil {
				t.Fatal(err)
			}
			if c.selected != c.paths[want] || calls[1-want] != 2 || calls[want] != 8 {
				t.Fatalf("wrong route or request count %v", calls)
			}
			if tc.conflict {
				if len(logs) != 1 || !strings.Contains(logs[0], "ETH") || !strings.Contains(logs[0], "WLAN") || !strings.Contains(logs[0], "Multiple campus areas") {
					t.Fatalf("unexpected warnings %v", logs)
				}
			} else if len(logs) > 0 {
				t.Fatalf("unexpected warnings %v", logs)
			}
		})
	}
}
