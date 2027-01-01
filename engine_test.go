package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

var epoch = time.Unix(1800000000, 0).UTC()
var claude = account{ID: "a", Name: "personal.json", Index: "i1", Email: "a@example.invalid", Provider: "claude", Source: "file", AccountType: "oauth"}
var codex = account{ID: "b", Name: "work.json", Index: "i2", Email: "b@example.invalid", Provider: "codex", Source: "file", AccountType: "oauth"}

func fixture(t *testing.T, path string) *engine {
	t.Helper()
	s, err := openStore(path, epoch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	e := newEngine(s)
	e.inventory([]account{claude, codex}, epoch)
	if !e.ready {
		t.Fatal("inventory unavailable")
	}
	return e
}

func encode(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func change(t *testing.T, e *engine, a account, p policy, want int) {
	t.Helper()
	res := e.update(encode(t, map[string]any{"key": a.key(), "policy": p})).(map[string]any)
	if res["StatusCode"] != want {
		t.Fatalf("want %d: %s", want, res["Body"])
	}
}

func check(t *testing.T, e *engine, id string, now time.Time, seconds int) {
	t.Helper()
	v := e.intercept(id, now)
	if seconds == 0 {
		if _, ok := v.(struct{}); !ok {
			t.Errorf("unexpected rejection %v", v)
		}
		return
	}
	m, ok := v.(map[string]any)
	if !ok || m["TerminateScope"] != "credential" || m["StatusCode"] != 429 || m["ResponseHeaders"].(http.Header).Get("Retry-After") != fmt.Sprint(seconds) {
		t.Errorf("want scoped 429 with delay %d: %v", seconds, v)
	}
}

func TestAdmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	e := fixture(t, path)
	for _, a := range []account{claude, codex} {
		p := policy{Weekly: rule{true, 20}, FiveHour: rule{true, 5}}
		change(t, e, a, p, 200)
		change(t, e, a, p, 409)
		c := e.byID[a.ID]
		check(t, e, a.ID, epoch, 0)
		readings := samples{short: {Cycle: epoch.Unix() + 120, Used: 94.99, Reset: epoch.Unix() + 120, Estimated: false}, week: {Cycle: epoch.Unix() + 600, Used: 79.99, Reset: epoch.Unix() + 600, Estimated: false}}
		e.observe(c, readings, epoch)
		check(t, e, a.ID, epoch, 0)
		e.observe(c, samples{short: {Cycle: epoch.Unix() + 120, Used: 95, Reset: epoch.Unix() + 120, Estimated: false}}, epoch)
		check(t, e, a.ID, epoch, 120)
		e.observe(c, readings, epoch)
		check(t, e, a.ID, epoch, 120)
		e.observe(c, samples{week: {Cycle: epoch.Unix() + 600, Used: 80, Reset: epoch.Unix() + 600, Estimated: false}}, epoch)
		check(t, e, a.ID, epoch, 600)
		p.Weekly.Enabled = false
		p.Revision++
		change(t, e, a, p, 200)
		check(t, e, a.ID, epoch, 120)
	}
	check(t, e, "unrelated", epoch, 0)
	if err := e.db.Close(); err != nil {
		t.Fatal(err)
	}
	e = fixture(t, path)
	for _, a := range []account{claude, codex} {
		check(t, e, a.ID, epoch, 120)
		check(t, e, a.ID, epoch.Add(120*time.Second), 0)
	}
	rows, err := e.db.history(math.MaxInt64, epoch)
	if err != nil || len(rows) != 4 {
		t.Fatalf("events %v: %v", rows, err)
	}
	replacement := claude
	replacement.Email = "new@example.invalid"
	e.inventory([]account{replacement}, epoch)
	check(t, e, claude.ID, epoch, 0)
	if e.byID[claude.ID].policy.Revision != 0 {
		t.Fatal("inherited settings")
	}
}

func TestHistoryRetentionAndPaging(t *testing.T) {
	e := fixture(t, filepath.Join(t.TempDir(), "test.sqlite"))
	c := e.byID[claude.ID]
	for i := range pageSize + 2 {
		when := epoch.Add(-retention).Add(time.Duration(i) * time.Second)
		if err := e.db.activate(c, week, reading{Cycle: when.Unix() + 300, Used: 96, Reset: when.Unix() + 300, Estimated: false}, when); err != nil {
			t.Fatal(err)
		}
	}
	recent, err := e.db.history(math.MaxInt64, epoch)
	if err != nil || len(recent) != pageSize+1 {
		t.Fatal(recent, err)
	}
	last, err := e.db.history(recent[pageSize-1].ID, epoch)
	if err != nil || len(last) != 1 || last[0].ID != recent[pageSize].ID {
		t.Fatal(last, err)
	}
	if err := e.db.prune(epoch); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.db.QueryRow("SELECT count(*) FROM events").Scan(&n); err != nil || n != pageSize+1 {
		t.Fatal(n, err)
	}
}

func TestResetMessage(t *testing.T) {
	// epoch is Fri 15 Jan 2027, 08:00:00 UTC.
	for _, v := range []struct {
		w     window
		after int64
		want  string
	}{
		{short, 1, "5-hour quota reserve reached. Resets Fri 15 Jan 2027, 08:01 UTC (in 1m)."},
		{short, 60, "5-hour quota reserve reached. Resets Fri 15 Jan 2027, 08:01 UTC (in 1m)."},
		{short, 3*3600 + 61, "5-hour quota reserve reached. Resets Fri 15 Jan 2027, 11:02 UTC (in 3h 2m)."},
		{week, 2*86400 + 5*3600, "Weekly quota reserve reached. Resets Sun 17 Jan 2027, 13:00 UTC (in 2d 5h)."},
	} {
		if got := resetMessage(v.w, epoch.Unix()+v.after, epoch); got != v.want {
			t.Errorf("got %q, want %q", got, v.want)
		}
	}
	e := fixture(t, filepath.Join(t.TempDir(), "state.sqlite"))
	change(t, e, claude, policy{Weekly: rule{true, 5}, FiveHour: rule{true, 5}}, 200)
	c := e.byID[claude.ID]
	message := func() string {
		body := e.intercept(claude.ID, epoch).(map[string]any)["ResponseBody"].([]byte)
		var reply struct{ Error struct{ Message string } }
		if err := json.Unmarshal(body, &reply); err != nil {
			t.Fatal(err)
		}
		return reply.Error.Message
	}
	e.observe(c, samples{short: {Used: 100, Reset: epoch.Unix() + 3600}}, epoch)
	if got := message(); !strings.HasPrefix(got, "5-hour") || !strings.Contains(got, "09:00 UTC (in 1h 0m)") {
		t.Error(got)
	}
	e.observe(c, samples{week: {Used: 100, Reset: epoch.Unix() + 3*86400}}, epoch)
	if got := message(); !strings.HasPrefix(got, "Weekly") || !strings.Contains(got, "Mon 18 Jan 2027, 08:00 UTC (in 3d 0h)") {
		t.Error(got)
	}
}

func TestClearHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	e := fixture(t, path)
	reset := epoch.Unix() + 600
	change(t, e, claude, policy{Weekly: rule{false, 5}, FiveHour: rule{true, 5}}, 200)
	e.observe(e.byID[claude.ID], samples{short: {Used: 96, Reset: reset}}, epoch)
	expect := func(want int) {
		t.Helper()
		if rows, err := e.db.history(math.MaxInt64, epoch); err != nil || len(rows) != want {
			t.Fatalf("want %d events: %v %v", want, rows, err)
		}
	}
	send := func(method string, want int) {
		t.Helper()
		reply, err := e.management(encode(t, map[string]string{"Method": method, "Path": admin + "/clear"}))
		if err != nil || reply.(map[string]any)["StatusCode"] != want {
			t.Fatal(reply, err)
		}
	}
	check(t, e, claude.ID, epoch, 600)
	expect(1)
	send("GET", 404)
	expect(1)
	send("POST", 200)
	expect(0)
	// The reserve and reading survive; the ongoing block is recorded afresh, once.
	check(t, e, claude.ID, epoch, 600)
	check(t, e, claude.ID, epoch, 600)
	expect(1)
	send("POST", 200)
	e.db.Close()
	e = fixture(t, path)
	expect(0)
	if !e.byID[claude.ID].policy.FiveHour.Enabled {
		t.Fatal("settings cleared")
	}
	e.db.Close()
	send("POST", 503)
}

func TestConcurrentRetries(t *testing.T) {
	e := fixture(t, filepath.Join(t.TempDir(), "state.sqlite"))
	change(t, e, codex, policy{Weekly: rule{false, 5}, FiveHour: rule{true, 5}}, 200)
	raw := encode(t, map[string]any{"RequestedAt": epoch, "AuthID": codex.ID, "Provider": "codex", "ResponseHeaders": http.Header{"x-codex-primary-window-minutes": {"300"}, "x-codex-primary-used-percent": {"96"}, "x-codex-primary-reset-at": {fmt.Sprint(epoch.Unix() + 100)}}})
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if err := e.usage(raw, epoch); err != nil {
				t.Error(err)
			}
			check(t, e, codex.ID, epoch, 100)
			e.status(math.MaxInt64, epoch)
		})
	}
	wg.Wait()
	rows, err := e.db.history(math.MaxInt64, epoch)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
}

func TestManagement(t *testing.T) {
	e := fixture(t, filepath.Join(t.TempDir(), "state.sqlite"))
	api := claude
	api.AccountType = "api_key"
	other := codex
	other.Provider = "other"
	e.inventory([]account{api, other}, epoch)
	if len(e.byID) != 0 {
		t.Fatal("non-OAuth or unsupported provider")
	}
	e.inventory([]account{claude}, epoch)
	for _, invalid := range []int{-1, 0, 100, 101} {
		change(t, e, claude, policy{FiveHour: rule{true, invalid}, Weekly: rule{true, 5}}, 400)
	}
	for _, path := range []string{resource + "/status", resource + "/settings", resource + "/../status"} {
		reply, err := e.management(encode(t, map[string]string{"Method": "GET", "Path": path}))
		if err != nil || reply.(map[string]any)["StatusCode"] != 404 {
			t.Fatal(path, err)
		}
	}
	status := string(e.status(math.MaxInt64, epoch).(map[string]any)["Body"].([]byte))
	if strings.Contains(status, claude.Email) || strings.Contains(status, "access_token") {
		t.Fatal("unnecessary data in response")
	}
}

func TestAtomicPolicyChange(t *testing.T) {
	e := fixture(t, filepath.Join(t.TempDir(), "state.sqlite"))
	c := e.byID[claude.ID]
	e.observe(c, samples{short: {Cycle: epoch.Unix() + 600, Used: 95, Reset: epoch.Unix() + 600, Estimated: false}}, epoch)
	if _, err := e.db.Exec(`CREATE TRIGGER simulate_error BEFORE INSERT ON samples
  BEGIN SELECT RAISE(FAIL,'sample storage failed'); END`); err != nil {
		t.Fatal(err)
	}
	p := policy{Weekly: rule{true, 5}, FiveHour: rule{true, 5}}
	change(t, e, claude, p, 503)
	restored, err := e.db.load(claude, epoch)
	if err != nil || restored.policy.Revision != 0 || c.policy.Revision != 0 {
		t.Fatal("partial policy write", err)
	}
	if _, err = e.db.Exec("DROP TRIGGER simulate_error"); err != nil {
		t.Fatal(err)
	}
	change(t, e, claude, p, 200)
	restored, err = e.db.load(claude, epoch)
	if err != nil || restored.policy.Revision != 1 || restored.readings[short].Used != 95 {
		t.Fatal("missing persisted reading", err)
	}
}

func TestResetCorrection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	e := fixture(t, path)
	change(t, e, codex, policy{Weekly: rule{false, 5}, FiveHour: rule{true, 5}}, 200)
	for i, seconds := range []int{600, 598, 603} {
		e.observe(e.byID[codex.ID], samples{short: {Used: 96, Reset: epoch.Unix() + int64(seconds), Estimated: i < 2}}, epoch)
		check(t, e, codex.ID, epoch, seconds)
		rows, err := e.db.history(math.MaxInt64, epoch)
		if err != nil || len(rows) != 1 || rows[0].Reset != epoch.Unix()+int64(seconds) {
			t.Fatal(rows, err)
		}
		if err := e.db.Close(); err != nil {
			t.Fatal(err)
		}
		e = fixture(t, path)
	}
}

func TestReplacement(t *testing.T) {
	e := fixture(t, filepath.Join(t.TempDir(), "state.sqlite"))
	p := policy{Weekly: rule{false, 5}, FiveHour: rule{true, 5}}
	change(t, e, codex, p, 200)
	e.observe(e.byID[codex.ID], samples{short: {Used: 99, Reset: epoch.Unix() + 600}}, epoch)
	other := codex
	other.identity = "another workspace"
	now := epoch.Add(time.Minute)
	e.inventory([]account{other}, now)
	change(t, e, other, p, 200)
	for _, source := range []string{codex.Email, "old@example.invalid"} {
		at := now
		if source == codex.Email {
			at = epoch
		}
		err := e.usage(encode(t, map[string]any{"Source": source, "RequestedAt": at, "AuthID": codex.ID,
			"ResponseHeaders": http.Header{"x-codex-primary-window-minutes": {"300"}, "x-codex-primary-used-percent": {"96"}, "x-codex-primary-reset-at": {fmt.Sprint(epoch.Unix() + 600)}},
		}), now)
		if err != nil {
			t.Fatal(err)
		}
		check(t, e, codex.ID, now, 0)
	}
}

func TestProxyAndConfiguration(t *testing.T) {
	for input, want := range map[string]string{
		`{"proxy-url":"legacy"}`:                       "legacy",
		`{"proxy_url":"current","proxy-url":"legacy"}`: "current",
		`{"proxy_url":"","proxy-url":"legacy"}`:        "host",
		`{"proxy_url":null,"proxy-url":"direct"}`:      "host",
	} {
		var c credential
		if json.Unmarshal([]byte(input), &c) != nil || c.proxySetting("host") != want {
			t.Fatal(input)
		}
	}
	for _, bad := range []string{"databse: /tmp/example", "enabled: true\n---\nenabled: false"} {
		var p plugin
		if _, err := p.register(encode(t, map[string]any{"schema_version": 12, "config_yaml": []byte(bad)})); err == nil {
			t.Fatal("accepted invalid settings")
		}
	}
}

func TestLateCorrection(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.sqlite")
			e := fixture(t, path)
			change(t, e, codex, policy{Weekly: rule{false, 5}, FiveHour: rule{true, 5}}, 200)
			e.observe(e.byID[codex.ID], samples{short: {Used: 96, Reset: epoch.Unix() + 600, Estimated: true}}, epoch)
			check(t, e, codex.ID, epoch, 600)
			now := epoch.Add(601 * time.Second)
			if restart {
				if err := e.db.Close(); err != nil {
					t.Fatal(err)
				}
				s, err := openStore(path, now)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				e = newEngine(s)
				e.inventory([]account{codex}, now)
			}
			check(t, e, codex.ID, now, 0)
			e.observe(e.byID[codex.ID], samples{short: {Used: 96, Reset: epoch.Unix() + 603}}, now)
			check(t, e, codex.ID, now, 2)
			rows, err := e.db.history(math.MaxInt64, now)
			if err != nil || len(rows) != 1 || rows[0].At != epoch.Unix() || rows[0].Reset != epoch.Unix()+603 {
				t.Fatal(rows, err)
			}
			now = epoch.Add(604 * time.Second)
			e.observe(e.byID[codex.ID], samples{short: {Used: 1, Reset: now.Unix() + 18000}}, now)
			check(t, e, codex.ID, now, 0)
			e.observe(e.byID[codex.ID], samples{short: {Used: 95, Reset: now.Unix() + 18000}}, now)
			check(t, e, codex.ID, now, 18000)
			rows, err = e.db.history(math.MaxInt64, now)
			if err != nil || len(rows) != 2 {
				t.Fatal(rows, err)
			}
		})
	}
}

func TestLegacySampleSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.sqlite")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE samples(
 owner TEXT NOT NULL, kind TEXT NOT NULL, used REAL NOT NULL, reset INTEGER NOT NULL,
 estimated BOOLEAN NOT NULL, cycle INTEGER NOT NULL, PRIMARY KEY(owner,kind))`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := openStore(path, epoch)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestQuotaResetReleasesHold(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.sqlite")
			e := fixture(t, path)
			change(t, e, claude, policy{Weekly: rule{true, 10}, FiveHour: rule{true, 5}}, 200)
			original := epoch.Unix() + 4*3600
			e.observe(e.byID[claude.ID], samples{
				short: {Used: 96, Reset: original},
				week:  {Used: 91, Reset: epoch.Unix() + 5*86400},
			}, epoch)
			check(t, e, claude.ID, epoch, 5*86400)
			now := epoch.Add(time.Minute)
			if restart {
				if err := e.db.Close(); err != nil {
					t.Fatal(err)
				}
				e = fixture(t, path)
			}
			// A manual reset starts another full window, so its deadline is much earlier.
			reset := now.Unix() + int64((5 * time.Hour).Seconds()) - 3*3600
			e.observe(e.byID[claude.ID], samples{short: {Used: 0, Reset: reset}}, now)
			check(t, e, claude.ID, now, 5*86400-60)
			if got := e.byID[claude.ID].readings[short]; got.Used != 0 || got.Reset != reset || got.Cycle != reset {
				t.Fatal("five-hour hold survived reset", got)
			}
			// The other window is independent. A delayed report of the replaced
			// allowance is at least a minute earlier and must not restore its hold.
			e.observe(e.byID[claude.ID], samples{short: {Cycle: original, Used: 96, Reset: reset - correctionSeconds - 1}}, now)
			check(t, e, claude.ID, now, 5*86400-60)
			if got := e.byID[claude.ID].readings[short].Reset; got != reset {
				t.Fatal("old cycle replaced the reset", got)
			}
			// A plan upgrade starts a full weekly allowance from its effective time.
			upgraded := now.Unix() + int64((7 * 24 * time.Hour).Seconds())
			e.observe(e.byID[claude.ID], samples{week: {Used: 2, Reset: upgraded}}, now)
			check(t, e, claude.ID, now, 0)
			if got := e.byID[claude.ID].readings[week]; got.Used != 2 || got.Reset != upgraded || got.Cycle != upgraded {
				t.Fatal("weekly hold survived upgrade", got)
			}
			e.observe(e.byID[claude.ID], samples{short: {Used: 95, Reset: reset}}, now)
			check(t, e, claude.ID, now, int(reset-now.Unix()))
			rows, err := e.db.history(math.MaxInt64, now)
			if err != nil || len(rows) != 3 {
				t.Fatal(rows, err)
			}
			for _, row := range rows {
				if row.Kind == short && row.Reset == reset && row.At == now.Unix() {
					return
				}
			}
			t.Fatal("replacement cycle was not recorded separately", rows)
		})
	}
}

func TestDatabaseURI(t *testing.T) {
	for path, want := range map[string]string{
		"/data/a b?#%.sqlite": "file:///data/a%20b%3F%23%25.sqlite?",
		"C:/Users/a b/state":  "file:///C:/Users/a%20b/state?",
	} {
		if got := databaseURI(path); !strings.HasPrefix(got, want) {
			t.Errorf("%s: %s", path, got)
		}
	}
	// SQLite must open exactly this file, also with characters special in URIs.
	path := filepath.Join(t.TempDir(), "a b#%.sqlite")
	s, err := openStore(path, epoch)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if info, err := os.Stat(path); err != nil || info.Size() == 0 {
		t.Fatal("database opened elsewhere", err)
	}
}

func TestDatabasePath(t *testing.T) {
	t.Chdir(t.TempDir())
	local, err := filepath.Abs("plugins/data/reserved-quota/state.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat("/CLIProxyAPI/plugins"); err == nil && info.IsDir() {
		local = "/CLIProxyAPI/plugins/data/reserved-quota/state.sqlite"
	}
	for config, want := range map[string]string{
		"enabled: true": local,
		`enabled: true
priority: 1
store:
  id: reserved-quota
  version: 0.1.1
  install:
    type: github-release`: local,
		"database: /var/lib/reserved-quota/state.sqlite": "/var/lib/reserved-quota/state.sqlite",
	} {
		// Reconfigure an existing engine so the test never touches the real paths.
		p := plugin{engine: &engine{}, path: want}
		raw := encode(t, map[string]any{"schema_version": 12, "config_yaml": []byte(config)})
		if _, err := p.handle("plugin.reconfigure", raw); err != nil {
			t.Errorf("%q: %v", config, err)
		}
	}
}
