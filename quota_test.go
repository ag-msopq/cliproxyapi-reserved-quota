package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFeedback(t *testing.T) {
	reset := fmt.Sprint(epoch.Unix() + 600)
	h := http.Header{"anthropic-ratelimit-unified-5h-utilization": {"0.29"}, "Anthropic-Ratelimit-Unified-5h-Reset": {reset}, "anthropic-ratelimit-unified-7d-status": {"rejected"}, "anthropic-ratelimit-unified-7d-reset": {reset}}
	got := fromHeaders("claude", h, epoch, epoch)
	if got[short].Used != 29 || got[week].Used != 100 {
		t.Fatal(got)
	}
	h["Anthropic-Ratelimit-Unified-5h-Utilization"] = []string{"0.90"}
	if got = fromHeaders("claude", h, epoch, epoch); len(got) != 1 || got[week].Used != 100 {
		t.Fatal("ambiguous duplicate", got)
	}
	h = http.Header{"X-Codex-Primary-Window-Minutes": {"10080"}, "X-Codex-Primary-Used-Percent": {"90"}, "X-Codex-Primary-Reset-At": {reset}, "x-codex-secondary-window-minutes": {"300"}, "x-codex-secondary-used-percent": {"95"}, "x-codex-secondary-reset-after-seconds": {"120"}}
	got = fromHeaders("codex", h, epoch, epoch.Add(time.Minute))
	if got[week].Used != 90 || got[short].Used != 95 || got[short].Reset != epoch.Unix()+120 {
		t.Fatal(got)
	}
	if got = fromHeaders("codex", h, epoch, epoch.Add(120*time.Second)); len(got) != 1 {
		t.Fatal(got)
	}
	for _, bad := range []string{"-1", "NaN", "+Inf", "x", ""} {
		h["X-Codex-Primary-Used-Percent"] = []string{bad}
		if len(fromHeaders("codex", h, epoch, epoch)) != 1 {
			t.Fatal(bad)
		}
	}
}

func TestQuotaJSON(t *testing.T) {
	got := fromJSON("codex", []byte(`{"rate_limit":{"secondary_window":{"limit_window_seconds":18000,"used_percent":97,"reset_after_seconds":600},"primary_window":{"limit_window_seconds":604800,"used_percent":76,"reset_at":1800000300}}}`), epoch)
	if got[week].Used != 76 || got[short].Reset != epoch.Unix()+600 {
		t.Fatal(got)
	}
	raw := fmt.Sprintf(`{"five_hour":{"utilization":95,"resets_at":%q},"seven_day":{"utilization":"bad"}}`, epoch.Add(time.Hour).Format(time.RFC3339))
	got = fromJSON("claude", []byte(raw), epoch)
	if len(got) != 1 || got[short].Used != 95 {
		t.Fatal(got)
	}
}

func TestRollover(t *testing.T) {
	peak := reading{Cycle: 150, Used: 96, Reset: 150, Estimated: true}
	absolute := reading{Used: 85, Reset: 130, Estimated: false}
	if got := peak.merge(absolute, 100); got.Estimated || got.Used != 96 || got.Reset != 130 || got.Anchor != 130 {
		t.Fatal(got)
	}
	// A corrected deadline can move by a minute while usage rises. The movement
	// starts another cycle, but its higher measurement must not be discarded.
	corrected := reading{Used: 97, Reset: 210}
	wantCorrected := reading{Cycle: 210, Used: 97, Reset: 210, Anchor: 210}
	if got := absolute.merge(corrected, 100); got != wantCorrected {
		t.Fatalf("replacement dropped increased usage: got %+v", got)
	}
	fresh := reading{Used: 1, Reset: 18120, Estimated: false}
	want := reading{Cycle: fresh.Reset, Used: fresh.Used, Reset: fresh.Reset, Anchor: fresh.Reset}
	if got := peak.merge(fresh, 150+correctionSeconds); got != want {
		t.Fatalf("estimated reset leaked into next window: got %+v", got)
	}
	if got := absolute.merge(fresh, 130); got != want {
		t.Fatal(got)
	}
}

func TestProviderRedirectAndBackoff(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/leak", 302)
		case "/busy":
			w.Header().Set("Retry-After", "1800")
			w.WriteHeader(429)
		default:
			t.Error("followed redirect")
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	c := credential{AccessToken: "fixture", LegacyProxy: "direct"}
	if _, err := readProvider(t.Context(), "claude", c, server.URL+"/redirect", ""); err == nil {
		t.Fatal("accepted redirect")
	}
	_, err := readProvider(t.Context(), "claude", c, server.URL+"/busy", "")
	var b *quotaBackoff
	if !errors.As(err, &b) || b.delay != 30*time.Minute {
		t.Fatal(err)
	}
}

func TestCanonicalNullUsesHostProxy(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("direct request bypassed the host proxy")
		w.WriteHeader(403)
	}))
	defer target.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.IsAbs() || r.URL.String() != target.URL+"/usage" {
			t.Errorf("unexpected proxy request: %s", r.URL)
		}
		fmt.Fprint(w, `{"five_hour":{"utilization":95,"resets_at":"`+time.Now().UTC().Add(time.Hour).Format(time.RFC3339)+`"}}`)
	}))
	defer proxy.Close()
	var c credential
	if err := json.Unmarshal([]byte(`{"access_token":"fixture","proxy_url":null,"proxy-url":"direct"}`), &c); err != nil {
		t.Fatal(err)
	}
	got, err := readProvider(t.Context(), "claude", c, target.URL+"/usage", proxy.URL)
	if err != nil || got[short].Used != 95 {
		t.Fatal(got, err)
	}
}
