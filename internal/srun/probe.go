package srun

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

type probeResult struct {
	host    string
	elapsed time.Duration
	err     error
}

func (p *networkPath) probe(ctx context.Context, host string) probeResult {
	start := time.Now()
	_, err := p.checkHost(ctx, host)
	return probeResult{host, time.Since(start), err}
}

func (r probeResult) log(logger Logger, path *networkPath, endpoint string) {
	result := "ok"
	if errors.Is(r.err, context.DeadlineExceeded) {
		result = "timeout"
	} else if r.err != nil {
		result = r.err.Error()
	}
	logger.Logf("INFO", "Probe interface=%q index=%d endpoint=%s host=%s elapsed=%v result=%s", path.name, path.index, endpoint, r.host, r.elapsed.Round(time.Millisecond), result)
}

func (c *Client) ensureHost(ctx context.Context) error {
	if c.selected != nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, c.endpoints.ProbeTimeout)
	defer cancel()
	type pair struct{ login, portal probeResult }
	results := make([]pair, len(c.paths))
	var wg sync.WaitGroup
	for i, path := range c.paths {
		wg.Go(func() { results[i].login = path.probe(probeCtx, "http://"+c.endpoints.LoginIP) })
		wg.Go(func() { results[i].portal = path.probe(probeCtx, "http://"+c.endpoints.PortalIP) })
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Preserve configured priority regardless of which response arrived first.
	var candidates []string
	var selectedArea string
	conflict := false
	for i, r := range results {
		path := c.paths[i]
		r.login.log(c.logger, path, "login")
		r.portal.log(c.logger, path, "portal")
		var area, host string
		switch {
		case r.portal.err == nil:
			area, host = "residential", r.portal.host
			if r.login.err != nil {
				c.logger.Logf("WARNING", "Only portal responded on interface=%q", path.name)
			}
		case r.login.err == nil:
			area, host = "teaching", r.login.host
		default:
			continue
		}
		candidates = append(candidates, fmt.Sprintf("%q[%d]=%s", path.name, path.index, area))
		if c.selected == nil {
			c.selected, c.Host, selectedArea = path, host, area
		} else if area != selectedArea {
			conflict = true
		}
	}
	if c.selected == nil {
		c.logger.Logf("WARNING", "No SRun endpoint available across %d paths", len(c.paths))
		return ErrNoLoginHost
	}
	if conflict {
		c.logger.Logf("WARNING", "Multiple campus areas detected: %s. Using first available interface=%q area=%s only", strings.Join(candidates, ", "), c.selected.name, selectedArea)
	}
	c.logger.Logf("INFO", "Selected interface=%q index=%d area=%s host=%s", c.selected.name, c.selected.index, selectedArea, c.Host)
	return nil
}
