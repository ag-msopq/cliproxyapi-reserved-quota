package main

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type window string

const (
	short window = "five_hour"
	week  window = "weekly"
)

var windows = [...]window{short, week}

func (w window) duration() time.Duration {
	if w == short {
		return 5 * time.Hour
	}
	return 7 * 24 * time.Hour
}

type rule struct {
	Enabled bool `json:"enabled"`
	Percent int  `json:"percent"` // remaining, not spent
}

func (r rule) valid() bool { return r.Percent >= 1 && r.Percent <= 99 }

type policy struct {
	Weekly   rule  `json:"weekly"`
	FiveHour rule  `json:"five_hour"`
	Revision int64 `json:"revision"`
}

func (p policy) forWindow(w window) rule {
	if w == short {
		return p.FiveHour
	}
	return p.Weekly
}

type reading struct {
	// Preserve the first deadline as a stable event key across corrections.
	Cycle     int64   `json:"-"`
	Used      float64 `json:"used"`
	Reset     int64   `json:"reset"`
	Estimated bool    `json:"estimated,omitempty"`
	// Anchor retains the latest absolute deadline within this cycle.
	Anchor int64 `json:"-"`
}

func (r reading) same(other reading) bool {
	return r.Used == other.Used && r.Reset == other.Reset && r.Estimated == other.Estimated && r.Cycle == other.Cycle && r.Anchor == other.Anchor
}

type samples map[window]reading

// Do not accept negative, nonfinite or implausibly distant provider values.
func (s samples) add(w window, used float64, reset int64, estimated bool, now time.Time) {
	if used < 0 || math.IsNaN(used) || math.IsInf(used, 0) || reset <= now.Unix() || reset > now.Add(w.duration()+time.Minute).Unix() {
		return
	}
	s[w] = reading{Used: min(used, 100), Reset: reset, Estimated: estimated}
}

const correctionSeconds int64 = 60

// Within a live window an older completion must not lower the high-water mark.
// A relative reset is only an estimate: prefer an absolute timestamp, and
// don't carry the old peak across a rollover hidden by a few seconds of drift.
func (old reading) merge(next reading, now int64) reading {
	if next.Cycle == 0 {
		next.Cycle, next.Anchor = next.Reset, next.Reset
	} else if old.Cycle != 0 && next.Cycle != old.Cycle {
		return old
	}
	// A deadline at least a minute away, earlier or later, is a replacement
	// allowance. A smaller movement is a correction of this cycle and must not
	// discard its usage. A later correction must not move this cycle's anchor.
	if old.Reset > now && (next.Reset+correctionSeconds <= old.Reset || next.Reset >= old.Reset+correctionSeconds || old.Anchor != 0 && (next.Reset+correctionSeconds <= old.Anchor || next.Reset >= old.Anchor+correctionSeconds)) {
		if next.Used <= old.Used {
			return next
		}
		return reading{Cycle: next.Reset, Used: next.Used, Reset: next.Reset, Anchor: next.Reset}
	}
	if old.Reset <= now {
		// Correlate a late correction for history only. Never carry the usage
		// watermark or extend the block without a new provider measurement.
		if old.Estimated && now-old.Reset < correctionSeconds && next.Reset-old.Reset <= correctionSeconds {
			next.Cycle = old.Cycle
		}
		return next
	}
	if old.Estimated && old.Reset-now <= correctionSeconds && next.Reset-old.Reset > correctionSeconds {
		return next
	}
	if old.Estimated && (!next.Estimated || next.Reset < old.Reset) {
		old.Reset, old.Estimated = next.Reset, next.Estimated
	}
	if !next.Estimated && (old.Anchor == 0 || next.Reset > old.Anchor && next.Reset < old.Anchor+correctionSeconds) {
		old.Anchor = next.Reset
	}
	old.Used = max(old.Used, next.Used)
	return old
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// Host callbacks can contain lowercase websocket header names alongside canonical HTTP names.
func quotaHeader(headers http.Header, name string) string {
	var value string
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		if value != "" || len(values) != 1 {
			return ""
		}
		value = strings.TrimSpace(values[0])
		if value == "" {
			return ""
		}
	}
	return value
}

func codexWindow(seconds int64) window {
	for _, w := range windows {
		if seconds == int64(w.duration().Seconds()) {
			return w
		}
	}
	return ""
}

func fromHeaders(provider string, h http.Header, requested, now time.Time) samples {
	s := samples{}
	get := func(key string) string { return quotaHeader(h, key) }
	switch provider {
	case "claude":
		for w, prefix := range map[window]string{short: "anthropic-ratelimit-unified-5h-", week: "anthropic-ratelimit-unified-7d-"} {
			reset, err := strconv.ParseInt(get(prefix+"reset"), 10, 64)
			if err != nil {
				continue
			}
			if strings.EqualFold(get(prefix+"status"), "rejected") {
				s.add(w, 100, reset, false, now)
				continue
			}
			if used, err := strconv.ParseFloat(get(prefix+"utilization"), 64); err == nil && used >= 0 {
				// Avoid rounding a fractional utilization such as 0.29 below a cutoff.
				s.add(w, math.Round(used*1e12)/1e10, reset, false, now)
			}
		}
	case "codex":
		// Anchor relative resets to the response, never to delayed callback delivery.
		at, err := http.ParseTime(get("Date"))
		if err != nil || at.After(now) {
			at = requested
		}
		for _, prefix := range []string{"x-codex-primary-", "x-codex-secondary-"} {
			minutes, err := strconv.ParseInt(get(prefix+"window-minutes"), 10, 32)
			if err != nil {
				continue
			}
			w := codexWindow(minutes * 60)
			if w == "" {
				continue
			}
			used, err := strconv.ParseFloat(get(prefix+"used-percent"), 64)
			if err != nil {
				continue
			}
			if value := get(prefix + "reset-at"); value != "" {
				if reset, err := strconv.ParseInt(value, 10, 64); err == nil {
					s.add(w, used, reset, false, now)
				}
			} else if after, err := strconv.ParseInt(get(prefix+"reset-after-seconds"), 10, 32); err == nil && after > 0 && after <= minutes*60 && !at.After(now) {
				s.add(w, used, at.Unix()+after, true, now)
			}
		}
	}
	return s
}

// Parse each window independently: a malformed or absent sibling isn't evidence
// that the other allowance has reset. Provider API values are percentages.
func fromJSON(provider string, raw []byte, now time.Time) samples {
	s := samples{}
	var payload struct {
		Weekly json.RawMessage `json:"seven_day"`
		Short  json.RawMessage `json:"five_hour"`
		Rate   struct {
			Primary   json.RawMessage `json:"primary_window"`
			Secondary json.RawMessage `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return s
	}
	switch provider {
	case "claude":
		for w, data := range map[window]json.RawMessage{short: payload.Short, week: payload.Weekly} {
			var v struct {
				Used  *float64  `json:"utilization"`
				Reset time.Time `json:"resets_at"`
			}
			if json.Unmarshal(data, &v) == nil && v.Used != nil {
				s.add(w, *v.Used, v.Reset.Unix(), false, now)
			}
		}
	case "codex":
		for _, data := range []json.RawMessage{payload.Rate.Primary, payload.Rate.Secondary} {
			var v struct {
				Seconds int64    `json:"limit_window_seconds"`
				Used    *float64 `json:"used_percent"`
				Reset   int64    `json:"reset_at"`
				After   int64    `json:"reset_after_seconds"`
			}
			if json.Unmarshal(data, &v) != nil || v.Used == nil {
				continue
			}
			w := codexWindow(v.Seconds)
			if w == "" {
				continue
			}
			if v.Reset == 0 && v.After > 0 && v.After <= v.Seconds {
				s.add(w, *v.Used, now.Unix()+v.After, true, now)
			} else {
				s.add(w, *v.Used, v.Reset, false, now)
			}
		}
	}
	return s
}
