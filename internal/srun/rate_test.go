package srun

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestFeedbackLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := NewRunner(Auth{}, nil, InterfacePolicy{}, Endpoints{}, DefaultLoginBackoff())
		network := make(chan struct{}, 1)
		start := time.Now()
		var attempts []int
		checks := 0
		s := Scheduler{CheckInterval: 30 * time.Second, Network: network, NetworkMinInterval: 10 * time.Second, LoginRetryAt: r.LoginRetryAt,
			Check: func(context.Context) error {
				checks++
				return r.handleStatus("not_online_error", func() error {
					attempts = append(attempts, int(time.Since(start)/time.Second))
					network <- struct{}{} // A successful login itself triggers another network event.
					return nil
				})
			}}
		go s.Run(ctx)
		synctest.Wait()
		for i := 1; i <= 600; i++ {
			time.Sleep(time.Second)
			synctest.Wait()
			network <- struct{}{}
			synctest.Wait()
		}
		if !slices.Equal(attempts, []int{0, 30, 90, 210, 450}) {
			t.Fatalf("login seconds: %v", attempts)
		}
		if checks > 61 {
			t.Fatalf("excess checks: %d", checks)
		}
	})
}

func TestLoginCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRunner(Auth{}, nil, InterfacePolicy{}, Endpoints{}, DefaultLoginBackoff())
		unexpected := func() error { t.Fatal("unexpected login"); return nil }
		if r.handleStatus("server_error", unexpected) == nil {
			t.Fatal("unknown status accepted")
		}
		failure := errors.New("failed")
		for _, seconds := range []int{30, 60, 120, 240, 480, 600, 600} {
			if err := r.handleStatus("not_online_error", func() error { return failure }); !errors.Is(err, failure) {
				t.Fatal(err)
			}
			if r.limit.delay != time.Duration(seconds)*time.Second {
				t.Fatal(r.limit.delay)
			}
			if err := r.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(r.limit.delay - time.Millisecond)
			if err := r.handleStatus("not_online_error", unexpected); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Millisecond)
		}
		r.handleStatus("not_online_error", func() error { return nil })
		r.handleStatus("ok", unexpected)
		r.handleStatus("not_online_error", unexpected)
		if r.limit.remaining(time.Now()) != 30*time.Second {
			t.Fatal("online confirmation must preserve minimum cooldown")
		}
		time.Sleep(30 * time.Second)
		r.handleStatus("not_online_error", func() error { return nil })
		if r.limit.delay != 30*time.Second {
			t.Fatal("backoff not reset")
		}
	})
}

func TestCustomLoginSequence(t *testing.T) {
	l := loginLimit{backoff: []time.Duration{3 * time.Second, 7 * time.Second, 7 * time.Second, 12 * time.Second}}
	for _, n := range []int{3, 7, 7, 12, 12} {
		l.record(time.Now())
		if l.remaining(l.last) != time.Duration(n)*time.Second {
			t.Fatal(l.delay)
		}
	}
	l.confirmedOnline()
	if l.remaining(l.last) != 3*time.Second {
		t.Fatal("minimum interval lost")
	}
	l.record(time.Now())
	if l.delay != 3*time.Second {
		t.Fatal("sequence did not reset")
	}
}

func TestNetworkCheckResetsSingleTimer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval int
		events   []int
		want     int
	}{
		{"burst discarded without delayed check", 10, []int{1, 3, 9}, 30},
		{"new event at minimum", 10, []int{1, 9, 10}, 10},
		{"just before scheduled check", 10, []int{29}, 29},
		{"scheduled check already earlier", 40, []int{1}, 30},
		{"zero minimum", 0, []int{1}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				network := make(chan struct{})
				checks := make(chan time.Time, 4)
				s := Scheduler{CheckInterval: 30 * time.Second, Network: network, NetworkMinInterval: time.Duration(tc.interval) * time.Second,
					Check: func(context.Context) error {
						started := time.Now()
						time.Sleep(2 * time.Second)
						checks <- started
						return nil
					}}
				go s.Run(ctx)
				finished := (<-checks).Add(2 * time.Second)
				for _, sec := range tc.events {
					time.Sleep(time.Until(finished.Add(time.Duration(sec) * time.Second)))
					network <- struct{}{}
				}
				first := <-checks
				if got := first.Sub(finished); got != time.Duration(tc.want)*time.Second {
					t.Fatalf("first check after %v", got)
				}
				if got := (<-checks).Sub(first); got != 32*time.Second {
					t.Fatalf("next check after %v, want 2s work + 30s interval", got)
				}
			})
		})
	}
}

func TestUnreachableBypassesSuppressionUntilNextResult(t *testing.T) {
	for _, tc := range []struct {
		name    string
		slow    time.Duration
		nextErr error
	}{
		{"successful check", 10 * time.Minute, nil},
		{"status error after reachable probe", 10 * time.Minute, errors.New("status failed")},
		{"equal intervals", 30 * time.Second, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				network := make(chan struct{})
				checks := make(chan time.Time, 5)
				n := 0
				s := Scheduler{Network: network, NetworkMinInterval: 10 * time.Second, CheckInterval: 30 * time.Second, UnreachableInterval: tc.slow,
					Check: func(context.Context) error {
						n++
						checks <- time.Now()
						if n <= 2 {
							return ErrNoLoginHost
						}
						return tc.nextErr
					}}
				go s.Run(ctx)
				start := <-checks
				for i := 1; i <= 2; i++ {
					time.Sleep(time.Second)
					network <- struct{}{}
					if elapsed := (<-checks).Sub(start); elapsed != time.Duration(i)*time.Second {
						t.Fatalf("expected immediate check, got %v", elapsed)
					}
				}
				time.Sleep(time.Second)
				network <- struct{}{}
				if elapsed := (<-checks).Sub(start); elapsed != 32*time.Second {
					t.Fatalf("normal schedule not restored: %v", elapsed)
				}
			})
		})
	}
}

func TestQueuedLoginRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fail     bool
		onlineAt int
		interval int
		events   []int
		want     []int
	}{
		{"failure without other events", true, -1, 120, nil, []int{0, 30, 90}},
		{"network reports offline during cooldown", false, -1, 120, []int{10, 18, 29}, []int{0, 30}},
		{"scheduled checks do not slide deadline", false, -1, 12, nil, []int{0, 30, 90}},
		{"online before deadline cancels retry", true, 17, 120, []int{10, 17}, []int{0}},
		{"online at deadline prevents login", true, 30, 120, nil, []int{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r := NewRunner(Auth{}, nil, InterfacePolicy{}, Endpoints{}, DefaultLoginBackoff())
				network := make(chan struct{})
				start := time.Now()
				var attempts []int
				var checks []int
				s := Scheduler{CheckInterval: time.Duration(tc.interval) * time.Second, Network: network, LoginRetryAt: r.LoginRetryAt, Check: func(context.Context) error {
					sec := int(time.Since(start) / time.Second)
					checks = append(checks, sec)
					code := "not_online_error"
					if tc.onlineAt >= 0 && sec >= tc.onlineAt {
						code = "ok"
					}
					return r.handleStatus(code, func() error {
						attempts = append(attempts, sec)
						if tc.fail {
							return errors.New("login failed")
						}
						return nil
					})
				}}
				go s.Run(ctx)
				synctest.Wait()
				for _, sec := range tc.events {
					time.Sleep(time.Until(start.Add(time.Duration(sec) * time.Second)))
					network <- struct{}{}
					synctest.Wait()
				}
				time.Sleep(time.Until(start.Add(95 * time.Second)))
				synctest.Wait()
				if !slices.Equal(attempts, tc.want) {
					t.Fatalf("attempts %v; checks %v", attempts, checks)
				}
				if tc.onlineAt == 17 && slices.Contains(checks, 30) {
					t.Fatal("retry was not canceled")
				}
				if tc.onlineAt == 30 && !slices.Contains(checks, 30) {
					t.Fatal("retry did not verify status")
				}
			})
		})
	}
}
