package srun

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

func DefaultLoginBackoff() []time.Duration {
	return []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute}
}

// Shared by scheduled checks, network-triggered checks and session refreshes.
// A successful login response alone does not confirm an online session.
type loginLimit struct {
	backoff []time.Duration
	step    int
	last    time.Time
	delay   time.Duration
}

func (l *loginLimit) record(now time.Time) {
	l.last = now
	l.delay = l.backoff[l.step]
	l.step = min(l.step+1, len(l.backoff)-1)
}

func (l *loginLimit) confirmedOnline() {
	l.delay = 0
	l.step = 0
}

func (l loginLimit) deadline() time.Time {
	return l.last.Add(max(l.backoff[0], l.delay))
}

func (l loginLimit) remaining(now time.Time) time.Duration {
	return max(0, l.deadline().Sub(now))
}

type Runner struct {
	auth      Auth
	logger    Logger
	mu        sync.Mutex
	policy    InterfacePolicy
	endpoints Endpoints
	limit     loginLimit
	retryAt   time.Time
}

func NewRunner(auth Auth, logger Logger, policy InterfacePolicy, endpoints Endpoints, backoff []time.Duration) *Runner {
	if len(backoff) == 0 {
		backoff = DefaultLoginBackoff()
	}
	if logger == nil {
		logger = noopLogger{}
	}
	return &Runner{
		limit:     loginLimit{backoff: backoff},
		auth:      auth,
		logger:    logger,
		policy:    policy,
		endpoints: endpoints,
	}
}

func (r *Runner) limited() bool {
	if wait := r.limit.remaining(time.Now()); wait > 0 {
		r.logger.Logf("INFO", "Login rate limited, retry allowed in %v", wait.Round(time.Millisecond))
		return true
	}
	return false
}

func (r *Runner) LoginRetryAt() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.retryAt
}

// Multiple offline reports share the original deadline, never a sliding delay.
func (r *Runner) queueRetry() {
	at := r.limit.deadline()
	if !r.retryAt.Equal(at) {
		r.retryAt = at
		r.logger.Logf("INFO", "Login retry queued for %s; will recheck status first", at.Format("15:04:05.000"))
	}
}

func (r *Runner) recordAttempt(err error) {
	r.limit.record(time.Now())
	r.retryAt = time.Time{}
	r.logger.Logf("INFO", "Login cooldown: %v", r.limit.delay)
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrNoLoginHost) {
		r.queueRetry()
	}
}

func (r *Runner) Refresh(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Never log out if the replacement login would be blocked.
	if r.limited() {
		return nil
	}
	r.logger.Logf("INFO", "Refreshing login session...")
	client, err := NewClient(r.auth.Username, r.auth.Password, r.logger, r.policy, r.endpoints)
	if err != nil {
		return err
	}
	defer client.Close()
	if _, err := client.Logout(ctx); err != nil {
		r.recordAttempt(err)
		return err
	}

	_, err = client.Login(ctx)
	r.recordAttempt(err)
	return err
}

func (r *Runner) Check(ctx context.Context) (err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Consume a due retry even if the verification request fails. An
	// unreachable network uses its own periodic interval until a new event.
	defer func() {
		if errors.Is(err, ErrNoLoginHost) || !r.retryAt.After(time.Now()) {
			r.retryAt = time.Time{}
		}
	}()

	r.logger.Logf("INFO", "Checking online status...")
	client, err := NewClient("", "", r.logger, r.policy, r.endpoints)
	if err != nil {
		return err
	}
	defer client.Close()
	status, err := client.Check(ctx)
	if err != nil {
		return err
	}
	return r.handleStatus(stringValue(status, "error"), func() error {
		client.Username = r.auth.Username
		client.Password = r.auth.Password
		_, err := client.Login(ctx)
		return err
	})
}

// Caller holds r.mu throughout the check and any resulting login.
func (r *Runner) handleStatus(code string, login func() error) error {
	switch code {
	case "ok":
		if !r.retryAt.IsZero() {
			r.logger.Logf("INFO", "Online, canceling queued login retry")
		}
		r.retryAt = time.Time{}
		r.limit.confirmedOnline()
		return nil
	case "not_online_error":
		if r.limited() {
			r.queueRetry()
			return nil
		}
	default:
		return fmt.Errorf("unexpected SRun status %.80q, skipping login", code)
	}

	r.logger.Logf("WARNING", "Not online (%s), attempting login...", code)
	err := login()
	r.recordAttempt(err)
	return err
}
