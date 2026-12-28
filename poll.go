package main

import (
	"errors"
	"time"
)

// Check quota every 4 minutes, closing in linearly to once a minute over the
// last 15 points before a reserve. The worker adds up to 10 seconds.
const (
	minPoll       = time.Minute
	maxPoll       = 4 * time.Minute
	firstCooldown = 12 * time.Minute
	maxCooldown   = 96 * time.Minute
	nearPoints    = 15.0
)

func (c *connection) interval(now time.Time) time.Duration {
	gap := nearPoints
	for _, w := range windows {
		rule, r := c.policy.forWindow(w), c.readings[w]
		if !rule.Enabled || r.Reset <= now.Unix() {
			continue
		}
		left := 100 - float64(rule.Percent) - r.Used
		if left <= 0 {
			// Already held until reset, so another reading cannot matter sooner.
			return maxPoll
		}
		gap = min(gap, left)
	}
	return minPoll + time.Duration(gap/nearPoints*float64(maxPoll-minPoll))
}

// Derived on every scan, so passive readings and policy edits apply at once.
// An active provider backoff outranks proximity, resets and edits.
func (c *connection) due(now time.Time) time.Time {
	earliest := c.checked.Add(minPoll)
	wait := max(c.interval(now), c.cooldown)
	if c.failed {
		wait = max(wait, maxPoll)
	}
	next := c.checked.Add(wait)
	for _, w := range windows {
		reset := time.Unix(c.readings[w].Reset, 0).Add(time.Second)
		if c.policy.forWindow(w).Enabled && reset.After(c.checked) && reset.Before(next) {
			next = reset
		}
	}
	if c.recheck || next.Before(earliest) {
		next = earliest
	}
	if next.Before(c.backoff) {
		next = c.backoff
	}
	return next
}

// Rate limits double the cooldown; successes halve it, so checks do not return
// to full speed straight after a 429. Other failures wait the normal interval.
func (c *connection) finish(err error, now time.Time) {
	c.checked, c.failed = now, err != nil
	var limited *quotaBackoff
	if errors.As(err, &limited) {
		c.cooldown = min(max(firstCooldown, 2*c.cooldown), maxCooldown)
		c.backoff = now.Add(max(c.cooldown, limited.delay))
	} else if err == nil {
		c.cooldown /= 2
		if c.cooldown < minPoll {
			c.cooldown = 0
		}
	}
}
