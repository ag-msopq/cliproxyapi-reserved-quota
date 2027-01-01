package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type account struct {
	identity, problem                 string
	ID, Name, Email, Provider, Source string
	Index                             string `json:"auth_index"`
	AccountType                       string `json:"account_type"`
	Disabled                          bool
}

func (a account) eligible() bool {
	return a.ID != "" && a.Source == "file" && a.AccountType == "oauth" && (a.Provider == "claude" || a.Provider == "codex")
}

func (a account) key() string {
	// A replacement login in the same file must not inherit another user's blocks.
	fields, _ := json.Marshal([4]string{a.Provider, a.ID, a.Email, a.identity})
	return fmt.Sprintf("%x", sha256.Sum256(fields))
}

type connection struct {
	account
	key      string
	policy   policy
	readings samples
	logged   map[window]int64
	*schedule
	firstSeen   time.Time
	retryLog    time.Time
	retrySample time.Time
	failed      bool
}

// Outlives the connection: a login that briefly disappears or cannot be read
// must not lose its rate limit or start a second check.
type schedule struct {
	checked, backoff  time.Time
	cooldown          time.Duration
	recheck, checking bool
}

type engine struct {
	// Serializes admission, sample publication and policy commits. No host calls
	// or provider traffic while locked. The database is local to one CPA instance.
	mu                                    sync.Mutex
	db                                    *store
	byID                                  map[string]*connection
	schedules                             map[string]*schedule
	ready, inventoryFailed, storageFailed bool
	proxy                                 *string
	wake                                  chan struct{}
	cancel                                context.CancelFunc
	done                                  chan struct{}
}

func newEngine(s *store) *engine {
	return &engine{db: s, byID: map[string]*connection{}, schedules: map[string]*schedule{}, wake: make(chan struct{}, 1), done: make(chan struct{})}
}

func (e *engine) signal() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *engine) storageError() {
	if !e.storageFailed {
		log.Print("reserved-quota: local storage failure; check database and disk space")
	}
	e.storageFailed = true
}

func (e *engine) inventory(files []account, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	next := map[string]*connection{}
	for _, a := range files {
		if !a.eligible() {
			continue
		}
		c := e.byID[a.ID]
		if c == nil || c.key != a.key() || c.Index != a.Index {
			var err error
			c, err = e.db.load(a, now)
			if err != nil {
				e.storageError()
				e.inventoryFailed = true
				return
			}
			if s := e.schedules[c.key]; s != nil {
				c.schedule = s
			} else {
				e.schedules[c.key] = c.schedule
			}
		}
		if c.Disabled && !a.Disabled {
			c.recheck = true
		}
		if !c.retrySample.IsZero() && !c.retrySample.After(now) {
			if err := e.db.savePolicy(c, c.policy); err == nil {
				c.retrySample = time.Time{}
			} else {
				c.retrySample = now.Add(time.Minute)
			}
		}
		c.account = a
		next[a.ID] = c
	}
	e.byID = next
	e.ready = true
	e.inventoryFailed = false
}

// The hot path uses passive feedback. The bounded worker below covers startup,
// quiet credentials and transports that omit one or both quota headers.
func (e *engine) observe(c *connection, incoming samples, now time.Time) {
	for w, v := range incoming {
		prev := c.readings[w]
		limit := now.Add(w.duration() + time.Minute).Unix()
		if prev.Anchor > 0 {
			limit = max(limit, prev.Anchor+int64(w.duration()/time.Second))
		}
		if v.Reset <= now.Unix() || v.Reset > limit {
			continue
		}
		v = prev.merge(v, now.Unix())
		if v.same(prev) {
			continue
		}
		c.readings[w] = v
		if c.policy.Revision != 0 && c.retrySample.IsZero() && e.db.saveReading(c.key, w, v) != nil {
			c.retrySample = now.Add(10 * time.Second)
			e.storageError()
		}
	}
}

func (e *engine) usage(raw []byte, now time.Time) error {
	var u struct {
		AuthID, AuthIndex, Provider, Source string
		RequestedAt                         time.Time
		ResponseHeaders                     http.Header
	}
	if err := json.Unmarshal(raw, &u); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.byID[u.AuthID]
	if c == nil || c.problem != "" || u.RequestedAt.Before(c.firstSeen) {
		return nil
	}
	if strings.Contains(u.Source, "@") && c.Email != "" && !strings.EqualFold(strings.TrimSpace(u.Source), c.Email) {
		return nil
	}
	if (u.AuthIndex == "" || c.Index == u.AuthIndex) && (u.Provider == "" || c.Provider == u.Provider) {
		e.observe(c, fromHeaders(c.Provider, u.ResponseHeaders, u.RequestedAt, now), now)
	}
	return nil
}

// The client's time zone is unknown here, so give UTC and the time left. Round up
// to the minute: a retry at the stated time must not be too early.
func resetMessage(w window, reset int64, now time.Time) string {
	name := "Weekly"
	if w == short {
		name = "5-hour"
	}
	at := time.Unix(reset+59, 0).UTC().Truncate(time.Minute)
	minutes := (reset - now.Unix() + 59) / 60
	left := fmt.Sprintf("%dm", minutes)
	if minutes >= 24*60 {
		left = fmt.Sprintf("%dd %dh", minutes/(24*60), minutes/60%24)
	} else if minutes >= 60 {
		left = fmt.Sprintf("%dh %dm", minutes/60, minutes%60)
	}
	return fmt.Sprintf("%s quota reserve reached. Resets %s UTC (in %s).", name, at.Format("Mon 2 Jan 2006, 15:04"), left)
}

// Refuse this credential only. CPA can still select another eligible account.
func (e *engine) intercept(id string, now time.Time) any {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.byID[id]
	if c == nil || c.Disabled || c.problem != "" {
		return struct{}{}
	}
	var until int64
	var last window
	var blocked []window
	for _, w := range windows {
		rule := c.policy.forWindow(w)
		r := c.readings[w]
		if !rule.Enabled {
			continue
		}
		if r.Reset <= now.Unix() || r.Used < 100-float64(rule.Percent) {
			continue
		}
		blocked = append(blocked, w)
		if r.Reset >= until {
			until, last = r.Reset, w
		}
		if c.logged[w] != r.Reset && !c.retryLog.After(now) {
			if err := e.db.activate(c, w, r, now); err != nil {
				c.retryLog = now.Add(10 * time.Second)
				e.storageError()
			} else {
				c.logged[w] = r.Reset
			}
		}
	}
	if len(blocked) == 0 {
		return struct{}{}
	}
	headers := http.Header{"Content-Type": {"application/json"}}
	headers.Set("Retry-After", strconv.FormatInt(until-now.Unix(), 10))
	body, _ := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type": "reserved_quota", "message": resetMessage(last, until, now), "windows": blocked,
		},
	})
	return map[string]any{
		"Terminate": true, "TerminateScope": "credential", "StatusCode": http.StatusTooManyRequests,
		"ResponseHeaders": headers, "ResponseBody": body,
	}
}

func (e *engine) run(ctx context.Context) {
	defer close(e.done)
	var jobs sync.WaitGroup
	defer jobs.Wait()
	slots := make(chan struct{}, 3)
	// CPA can register the plugin before loading any credentials.
	startup := time.NewTimer(500 * time.Millisecond)
	defer startup.Stop()
	scan := time.NewTicker(10 * time.Second)
	defer scan.Stop()
	clean := time.NewTicker(time.Hour)
	defer clean.Stop()
	e.signal()
	for {
		select {
		case <-ctx.Done():
			return
		case <-clean.C:
			if e.db.prune(time.Now()) != nil {
				e.mu.Lock()
				e.storageError()
				e.mu.Unlock()
			}
		case <-startup.C:
		case <-scan.C:
		case <-e.wake:
		}
		var list struct{ Files []account }
		if hostCall("host.auth.list", struct{}{}, &list) != nil {
			e.mu.Lock()
			e.inventoryFailed = true
			e.mu.Unlock()
			continue
		}
		identify(ctx, list.Files)
		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		e.inventory(list.Files, now)
		e.mu.Lock()
		if e.proxy != nil && !e.inventoryFailed {
			for _, c := range e.byID {
				if c.problem != "" || c.Disabled || c.checking || c.due(now).After(now) || (!c.policy.FiveHour.Enabled && !c.policy.Weekly.Enabled) {
					continue
				}
				if len(slots) == cap(slots) {
					break
				}
				slots <- struct{}{}
				// An edit from here on asks for another check.
				c.checking, c.recheck = true, false
				a, proxy := c.account, *e.proxy
				jobs.Go(func() {
					defer func() { <-slots }()
					e.refresh(ctx, c, a, proxy)
				})
			}
		}
		e.mu.Unlock()
	}
}

func (e *engine) refresh(ctx context.Context, c *connection, a account, proxy string) {
	data, err := fetchQuota(ctx, a, proxy)
	e.complete(ctx, c, a, proxy, data, err, time.Now())
}

func (e *engine) complete(ctx context.Context, c *connection, a account, proxy string, data samples, err error, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c.checking = false
	// Even an answer that is no longer usable counts against the limits.
	if !errors.Is(err, errIdentity) {
		c.finish(err, now)
	}
	if e.byID[a.ID] != c || c.Disabled || ctx.Err() != nil || e.proxy == nil || *e.proxy != proxy {
		c.recheck = true
		return
	}
	if errors.Is(err, errIdentity) {
		// Retire the obsolete identity immediately rather than serving its rules
		// until the next scan. The next inventory reads the replacement afresh.
		delete(e.byID, a.ID)
		e.signal()
		return
	}
	if err == nil {
		e.observe(c, data, now)
	}
}
