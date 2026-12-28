package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func polled(used float64) *connection {
	return &connection{
		schedule: &schedule{checked: epoch},
		policy:   policy{FiveHour: rule{true, 10}, Weekly: rule{false, 5}},
		readings: samples{short: {Used: used, Reset: epoch.Add(4 * time.Hour).Unix()}},
	}
}

func TestPollInterval(t *testing.T) {
	// The cutoff is at 90% used.
	for used, want := range map[float64]time.Duration{
		0: maxPoll, 74: maxPoll, 75: maxPoll,
		78.75: 3*time.Minute + 15*time.Second, 82.5: 2*time.Minute + 30*time.Second,
		90: maxPoll, 100: maxPoll,
	} {
		if got := polled(used).interval(epoch); got != want {
			t.Errorf("%v%% used: %v, want %v", used, got, want)
		}
	}
	previous := polled(75).interval(epoch)
	for used := 75.5; used < 90; used += 0.5 {
		got := polled(used).interval(epoch)
		if got >= previous || got < minPoll {
			t.Errorf("%v%% used: %v after %v", used, got, previous)
		}
		previous = got
	}
	if got := polled(89.999).interval(epoch); got > minPoll+time.Second {
		t.Errorf("at the cutoff: %v", got)
	}

	c := polled(10)
	c.readings[week] = reading{Used: 94, Reset: epoch.Add(48 * time.Hour).Unix()}
	if got := c.interval(epoch); got != maxPoll {
		t.Errorf("disabled window changed the interval: %v", got)
	}
	c.policy.Weekly.Enabled = true
	if got := c.interval(epoch); got >= 2*time.Minute {
		t.Errorf("nearest window ignored: %v", got)
	}
	if got := c.interval(epoch.Add(49 * time.Hour)); got != maxPoll {
		t.Errorf("expired reading changed the interval: %v", got)
	}
}

func TestPollDue(t *testing.T) {
	c := polled(10)
	expect := func(want time.Duration) {
		t.Helper()
		if got := c.due(epoch).Sub(epoch); got != want {
			t.Errorf("due after %v, want %v", got, want)
		}
	}
	expect(maxPoll)
	c.readings[short] = reading{Used: 82.5, Reset: c.readings[short].Reset}
	expect(2*time.Minute + 30*time.Second)
	c.recheck = true
	expect(minPoll)
	c.recheck = false
	c.readings[short] = reading{Used: 10, Reset: epoch.Add(3 * time.Minute).Unix()}
	expect(3*time.Minute + time.Second)
	c.readings[short] = reading{Used: 10, Reset: epoch.Add(5 * time.Second).Unix()}
	expect(minPoll)
	c.recheck, c.backoff = true, epoch.Add(time.Hour)
	expect(time.Hour)
	if (&connection{schedule: &schedule{}, policy: c.policy}).due(epoch).After(epoch) {
		t.Error("first check delayed")
	}
}

func TestPollCooldown(t *testing.T) {
	c := polled(89.999)
	limited := &quotaBackoff{delay: time.Second}
	for _, want := range []time.Duration{12, 24, 48, 96, 96} {
		c.finish(limited, epoch)
		if got := c.due(epoch).Sub(epoch); got != want*time.Minute || !c.failed {
			t.Errorf("rate limited: due after %v, want %v", got, want*time.Minute)
		}
	}
	c.finish(&quotaBackoff{delay: 3 * time.Hour}, epoch)
	if got := c.due(epoch).Sub(epoch); got != 3*time.Hour {
		t.Errorf("Retry-After ignored: %v", got)
	}
	now := epoch.Add(3 * time.Hour)
	for _, want := range []time.Duration{48 * time.Minute, 24 * time.Minute, 12 * time.Minute, 6 * time.Minute, 3 * time.Minute, 90 * time.Second} {
		c.finish(nil, now)
		if got := c.due(now).Sub(now); got != want {
			t.Errorf("recovering: due after %v, want %v", got, want)
		}
	}
	c.finish(nil, now)
	if got := c.due(now).Sub(now); got > minPoll+time.Second || c.failed {
		t.Errorf("not recovered: %v", got)
	}
	for range 3 {
		c.finish(errors.New("unreachable"), now)
		if got := c.due(now).Sub(now); got != maxPoll {
			t.Errorf("after failure: %v", got)
		}
	}
	c.finish(nil, now)
	if got := c.due(now).Sub(now); got > minPoll+time.Second {
		t.Errorf("an ordinary failure left a cooldown: %v", got)
	}
}

func TestPolicyEditRechecks(t *testing.T) {
	e := fixture(t, filepath.Join(t.TempDir(), "state.sqlite"))
	c := e.byID[claude.ID]
	for revision, edit := range []struct {
		short   rule
		recheck bool
	}{{rule{true, 15}, true}, {rule{true, 15}, false}, {rule{true, 10}, true}, {rule{false, 10}, false}} {
		c.recheck = false
		change(t, e, claude, policy{Weekly: rule{false, 5}, FiveHour: edit.short, Revision: int64(revision)}, 200)
		if c.recheck != edit.recheck {
			t.Errorf("edit %d: recheck %v", revision, c.recheck)
		}
	}
}

func TestPollStateSurvivesReload(t *testing.T) {
	e := fixture(t, filepath.Join(t.TempDir(), "s.sqlite"))
	a := claude
	a.identity = "org\x00acct"
	e.inventory([]account{a}, epoch)
	change(t, e, a, policy{FiveHour: rule{true, 10}, Weekly: rule{false, 5}}, 200)
	e.byID[a.ID].finish(&quotaBackoff{delay: 3 * time.Hour}, epoch)
	bad := a
	bad.identity, bad.problem = "", "Cannot verify OAuth identity"
	e.inventory([]account{bad}, epoch.Add(10*time.Second))
	n := epoch.Add(20 * time.Second)
	e.inventory([]account{a}, n)
	c := e.byID[a.ID]
	if !c.due(n).After(n) {
		t.Error("transient identity failure lost backoff")
	}

	c.finish(&quotaBackoff{delay: 3 * time.Hour}, epoch)
	e.inventory(nil, epoch.Add(10*time.Second))
	e.inventory([]account{a}, n)
	if !e.byID[a.ID].due(n).After(n) {
		t.Error("missing listing lost backoff")
	}
}

func TestDiscardedCheckCounts(t *testing.T) {
	for _, mode := range []string{"disabled", "proxy", "replaced"} {
		e := fixture(t, filepath.Join(t.TempDir(), "s.sqlite"))
		proxy, a := "", claude
		e.proxy = &proxy
		c := e.byID[a.ID]
		c.checking = true
		x := a
		switch mode {
		case "disabled":
			x.Disabled = true
		case "proxy":
			other := "direct"
			e.proxy = &other
		case "replaced":
			x.identity, x.problem = "gone", "Cannot verify OAuth identity"
		}
		e.inventory([]account{x}, epoch)
		e.inventory([]account{x}, epoch)
		if mode == "replaced" {
			e.inventory([]account{a}, epoch)
			if !e.byID[a.ID].checking {
				t.Error("second check could start")
			}
		}
		e.complete(context.Background(), c, a, "", nil, &quotaBackoff{delay: time.Hour}, epoch)
		e.inventory([]account{a}, epoch.Add(10*time.Second))
		if got := e.byID[a.ID].due(epoch).Sub(epoch); got != time.Hour {
			t.Errorf("%s: %v", mode, got)
		}
	}
}

func TestEditDuringCheck(t *testing.T) {
	e := fixture(t, filepath.Join(t.TempDir(), "state.sqlite"))
	proxy := ""
	e.proxy = &proxy
	c := e.byID[claude.ID]
	c.checking = true
	change(t, e, claude, policy{Weekly: rule{false, 5}, FiveHour: rule{true, 10}}, 200)
	e.complete(context.Background(), c, claude, "", nil, errors.New("unreachable"), epoch)
	if got := c.due(epoch).Sub(epoch); got != minPoll || c.checking {
		t.Errorf("edit during a check lost: due after %v", got)
	}
}
