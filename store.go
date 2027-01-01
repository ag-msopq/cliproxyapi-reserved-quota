package main

import (
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const retention = 30 * 24 * time.Hour
const pageSize = 50

type store struct{ *sql.DB }

// SQLite expects file:///C:/dir/state.sqlite for a Windows path.
func databaseURI(path string) string {
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "_journal_mode=WAL&_busy_timeout=50&_synchronous=FULL&_secure_delete=on"}
	return u.String()
}

func openStore(path string, now time.Time) (*store, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("database must be an absolute path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", databaseURI(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &store{db}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS policies(
  owner TEXT PRIMARY KEY, revision INTEGER NOT NULL,
  weekly BOOLEAN NOT NULL, weekly_percent INTEGER NOT NULL CHECK(weekly_percent BETWEEN 1 AND 99),
  short BOOLEAN NOT NULL, short_percent INTEGER NOT NULL CHECK(short_percent BETWEEN 1 AND 99));
 CREATE TABLE IF NOT EXISTS samples(
  owner TEXT NOT NULL, kind TEXT NOT NULL, used REAL NOT NULL, reset INTEGER NOT NULL, estimated BOOLEAN NOT NULL,cycle INTEGER NOT NULL,
  PRIMARY KEY(owner,kind));
 CREATE TABLE IF NOT EXISTS events(
  id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, owner TEXT NOT NULL, provider TEXT NOT NULL,
  name TEXT NOT NULL, kind TEXT NOT NULL, reserve INTEGER NOT NULL, used REAL NOT NULL, reset INTEGER NOT NULL,
  cycle INTEGER NOT NULL, UNIQUE(owner,kind,cycle));
 CREATE INDEX IF NOT EXISTS expiry ON events(at);`)
	if err == nil {
		err = s.migrate()
	}
	if err == nil {
		err = s.prune(now)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *store) migrate() error {
	rows, err := s.Query(`PRAGMA table_info(samples)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	hasAnchor := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, kind string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &kind, &notNull, &dflt, &pk); err != nil {
			return err
		}
		hasAnchor = hasAnchor || name == "anchor"
	}
	if err := rows.Err(); err != nil || hasAnchor {
		return err
	}
	_, err = s.Exec(`ALTER TABLE samples ADD COLUMN anchor INTEGER NOT NULL DEFAULT 0`)
	return err
}

func (s *store) prune(now time.Time) error {
	if _, err := s.Exec(`DELETE FROM events WHERE at<=?`, now.Add(-retention).Unix()); err != nil {
		return err
	}
	_, err := s.Exec(`DELETE FROM samples WHERE reset<=?`, now.Unix()-correctionSeconds)
	return err
}

func (s *store) load(a account, now time.Time) (*connection, error) {
	c := &connection{schedule: &schedule{}, account: a, firstSeen: now, key: a.key(), readings: samples{}, logged: map[window]int64{}}
	p := &c.policy
	row := s.QueryRow(`SELECT revision,weekly,weekly_percent,short,short_percent
        FROM policies WHERE owner=?`, c.key)
	err := row.Scan(&p.Revision, &p.Weekly.Enabled, &p.Weekly.Percent, &p.FiveHour.Enabled, &p.FiveHour.Percent)
	if errors.Is(err, sql.ErrNoRows) {
		p.Weekly.Percent = 5
		p.FiveHour.Percent = 5
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.Query(`SELECT kind,used,reset,estimated,cycle,anchor FROM samples WHERE owner=? AND reset>?`, c.key, now.Unix()-correctionSeconds)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var w window
		var r reading
		if err := rows.Scan(&w, &r.Used, &r.Reset, &r.Estimated, &r.Cycle, &r.Anchor); err != nil {
			return nil, err
		}
		c.readings[w] = r
	}
	return c, rows.Err()
}

// Save the first known balances with the policy, so a crash after a successful
// edit cannot silently release an already reached reserve on restart.
func (s *store) savePolicy(c *connection, p policy) error {
	tx, err := s.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT OR REPLACE INTO policies
        (owner,revision,weekly,weekly_percent,short,short_percent) VALUES(?,?,?,?,?,?)`,
		c.key, p.Revision, p.Weekly.Enabled, p.Weekly.Percent, p.FiveHour.Enabled, p.FiveHour.Percent)
	if err != nil {
		return err
	}
	for w, r := range c.readings {
		if _, err := tx.Exec(writeSample, c.key, w, r.Used, r.Reset, r.Estimated, r.Cycle, r.Anchor); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const writeSample = `INSERT OR REPLACE INTO samples(owner,kind,used,reset,estimated,cycle,anchor) VALUES(?,?,?,?,?,?,?)`

func (s *store) saveReading(owner string, w window, r reading) error {
	_, err := s.Exec(writeSample, owner, w, r.Used, r.Reset, r.Estimated, r.Cycle, r.Anchor)
	return err
}

func (s *store) activate(c *connection, w window, r reading, now time.Time) error {
	_, err := s.Exec(`INSERT INTO events(at,owner,provider,name,kind,reserve,used,reset,cycle)
        VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(owner,kind,cycle) DO UPDATE SET reset=excluded.reset`,
		now.Unix(), c.key, c.Provider, c.Name, w, c.policy.forWindow(w).Percent, r.Used, r.Reset, r.Cycle)
	return err
}

func (s *store) clearHistory() error {
	_, err := s.Exec(`DELETE FROM events`)
	return err
}

type event struct {
	ID       int64   `json:"id"`
	At       int64   `json:"at"`
	Provider string  `json:"provider"`
	Name     string  `json:"name"`
	Kind     window  `json:"kind"`
	Reserve  int     `json:"reserve"`
	Used     float64 `json:"used"`
	Reset    int64   `json:"reset"`
}

func (s *store) history(before int64, now time.Time) ([]event, error) {
	rows, err := s.Query(`SELECT id,at,provider,name,kind,reserve,used,reset
        FROM events WHERE at>? AND id<? ORDER BY id DESC LIMIT ?`,
		now.Add(-retention).Unix(), before, pageSize+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []event{}
	for rows.Next() {
		var e event
		if err := rows.Scan(&e.ID, &e.At, &e.Provider, &e.Name, &e.Kind, &e.Reserve, &e.Used, &e.Reset); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
