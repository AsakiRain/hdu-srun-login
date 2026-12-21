package srun

import (
	"context"
	"errors"
	"time"
)

type Scheduler struct {
	Check              func(context.Context) error
	LoginRetryAt       func() time.Time
	Refresh            func(context.Context) error
	Network            <-chan struct{}
	NetworkMinInterval time.Duration
	Logger             Logger

	CheckInterval       time.Duration
	RefreshInterval     time.Duration
	UnreachableInterval time.Duration
}

func (s *Scheduler) Run(ctx context.Context) {
	logger := s.Logger
	if logger == nil {
		logger = noopLogger{}
	}

	checkInterval := s.CheckInterval
	if checkInterval <= 0 {
		checkInterval = 2 * time.Minute
	}
	unreachableInterval := s.UnreachableInterval
	if unreachableInterval <= 0 {
		unreachableInterval = DefaultUnreachableCheckInterval
	}

	var lastFinished time.Time
	var unreachable bool
	checkTimer := time.NewTimer(0)
	defer checkTimer.Stop()

	var refreshTicker *time.Ticker
	var refreshChan <-chan time.Time
	if s.RefreshInterval > 0 && s.Refresh != nil {
		refreshTicker = time.NewTicker(s.RefreshInterval)
		refreshChan = refreshTicker.C
		defer refreshTicker.Stop()
	}

	// One timer serves the periodic check and any pending login verification.
	var periodic time.Time
	reason := "scheduled"
	resetTimer := func() {
		next := periodic
		reason = "scheduled"
		if !unreachable && s.LoginRetryAt != nil {
			if retry := s.LoginRetryAt(); !retry.IsZero() && retry.Before(next) {
				next = retry
				reason = "login retry"
			}
		}
		checkTimer.Reset(time.Until(next))
	}
	runCheck := func(reason string) {
		logger.Logf("INFO", "Running status check (%s)", reason)
		var err error
		if s.Check != nil {
			err = s.Check(ctx)
		}
		lastFinished = time.Now()
		// Only the most recent probe result determines whether events bypass
		// suppression. The two configured timer intervals may be identical.
		wasUnreachable := unreachable
		unreachable = errors.Is(err, ErrNoLoginHost)
		if unreachable {
			logger.Logf("INFO", "No login endpoint available; next check in %v or on network change", unreachableInterval)
			periodic = lastFinished.Add(unreachableInterval)
			resetTimer()
			return
		}
		if wasUnreachable {
			logger.Logf("INFO", "Restoring normal check interval of %v", checkInterval)
		}
		if err != nil && ctx.Err() == nil {
			logger.Logf("ERROR", "check failed: %v", err)
		}
		periodic = lastFinished.Add(checkInterval)
		resetTimer()
	}

	networkEvents := s.Network
	for {
		select {
		case <-ctx.Done():
			logger.Logf("INFO", "Process stopped")
			return
		case <-checkTimer.C:
			runCheck(reason)
		case _, ok := <-networkEvents:
			if !ok {
				networkEvents = nil
				continue
			}
			if lastFinished.IsZero() {
				continue // The initial check is already due.
			}
			if !unreachable && time.Since(lastFinished) < s.NetworkMinInterval {
				logger.Logf("INFO", "Network event suppressed within %v of last check", s.NetworkMinInterval)
				continue
			}
			runCheck("network changed")
		case <-refreshChan:
			if err := s.Refresh(ctx); err != nil {
				logger.Logf("ERROR", "refresh failed: %v", err)
			}
			if !periodic.IsZero() {
				resetTimer()
			}
		}
	}
}
