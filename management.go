package main

import (
	"bytes"
	"cmp"
	"embed"
	"encoding/json"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"
)

//go:embed web/*
var assets embed.FS

const resource = "/v0/resource/plugins/" + pluginID
const route = "/plugins/" + pluginID
const admin = "/v0/management" + route

func managementRegistration() any {
	return map[string]any{
		"Resources": []map[string]string{
			{"Path": "/overview", "Menu": "Reserved quota", "Description": "OAuth reserves and activations"},
			{"Path": "/app.js"}, {"Path": "/style.css"},
		},
		"Routes": []map[string]string{
			{"Method": "GET", "Path": route + "/status"},
			{"Method": "POST", "Path": route + "/settings"},
			{"Method": "POST", "Path": route + "/clear"},
		},
	}
}

func webResponse(code int, contentType string, body []byte) any {
	return map[string]any{"StatusCode": code, "Body": body, "Headers": http.Header{
		"Content-Type": {contentType}, "Cache-Control": {"no-store"}, "Referrer-Policy": {"no-referrer"}, "X-Content-Type-Options": {"nosniff"},
		"Content-Security-Policy": {"default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; form-action 'none'; frame-ancestors 'self'; base-uri 'none'"},
	}}
}

func respond(code int, value any) any {
	b, _ := json.Marshal(value)
	return webResponse(code, "application/json", b)
}

type accountView struct {
	Problem  string  `json:"problem,omitempty"`
	Key      string  `json:"key"`
	Provider string  `json:"provider"`
	Name     string  `json:"name"`
	Disabled bool    `json:"disabled"`
	Failed   bool    `json:"failed"`
	Policy   policy  `json:"policy"`
	Readings samples `json:"readings"`
}

func (e *engine) status(before int64, now time.Time) any {
	e.mu.Lock()
	accounts := make([]accountView, 0, len(e.byID))
	for _, c := range e.byID {
		view := accountView{c.problem, c.key, c.Provider, c.Name, c.Disabled, c.failed, c.policy, maps.Clone(c.readings)}
		maps.DeleteFunc(view.Readings, func(_ window, r reading) bool { return r.Reset <= now.Unix() })
		accounts = append(accounts, view)
	}
	ready, inventoryFailed, storageFailed, passive := e.ready, e.inventoryFailed, e.storageFailed, e.proxy == nil
	e.mu.Unlock()
	slices.SortFunc(accounts, func(a, b accountView) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Key, b.Key))
	})
	events, err := e.db.history(before, now)
	if err != nil {
		return respond(503, "Cannot read activation history")
	}
	more := len(events) > pageSize
	if more {
		events = events[:pageSize]
	}
	return respond(200, map[string]any{
		"accounts": accounts, "events": events, "more": more, "ready": ready,
		"inventory_failed": inventoryFailed, "storage_failed": storageFailed, "passive": passive,
	})
}

func (e *engine) update(body []byte) any {
	var change struct {
		Key    string `json:"key"`
		Policy policy `json:"policy"`
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if len(body) > 4096 || d.Decode(&change) != nil || d.Decode(new(any)) != io.EOF || !change.Policy.Weekly.valid() || !change.Policy.FiveHour.valid() {
		return respond(400, "Invalid reserve settings")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.ready || e.inventoryFailed {
		return respond(503, "OAuth accounts unavailable")
	}
	for _, c := range e.byID {
		if c.key != change.Key {
			continue
		}
		if c.problem != "" {
			return respond(409, c.problem)
		}
		p := change.Policy
		if c.policy.Revision != p.Revision {
			return respond(409, "Settings changed elsewhere. Reload before saving.")
		}
		p.Revision++
		if err := e.db.savePolicy(c, p); err != nil {
			e.storageError()
			return respond(503, "Settings not saved")
		}
		for _, w := range windows {
			if p.forWindow(w).Enabled && p.forWindow(w) != c.policy.forWindow(w) {
				c.recheck = true
			}
		}
		c.policy = p
		e.signal()
		return respond(200, p)
	}
	return respond(404, "OAuth account no longer available")
}

// Reserves stay in force. An ongoing block is recorded again on its next request,
// as it would be after a restart.
func (e *engine) clearHistory() any {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.db.clearHistory(); err != nil {
		e.storageError()
		return respond(503, "Activations not cleared")
	}
	for _, c := range e.byID {
		clear(c.logged)
	}
	return respond(200, struct{}{})
}

func (e *engine) management(raw []byte) (any, error) {
	var req struct {
		Path, Method string
		Body         []byte
		Query        url.Values
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if req.Method == "GET" {
		files := map[string][2]string{
			resource + "/overview":  {"web/index.html", "text/html; charset=utf-8"},
			resource + "/style.css": {"web/style.css", "text/css"},
			resource + "/app.js":    {"web/app.js", "text/javascript"},
		}
		if file, ok := files[req.Path]; ok {
			b, err := assets.ReadFile(file[0])
			return webResponse(200, file[1], b), err
		}
		if req.Path == admin+"/status" {
			before := int64(math.MaxInt64)
			if v := req.Query.Get("before"); v != "" {
				var err error
				before, err = strconv.ParseInt(v, 10, 64)
				if err != nil || before <= 0 {
					return respond(400, "Invalid cursor"), nil
				}
			}
			return e.status(before, time.Now()), nil
		}
	}
	if req.Method == "POST" && req.Path == admin+"/settings" {
		return e.update(req.Body), nil
	}
	if req.Method == "POST" && req.Path == admin+"/clear" {
		return e.clearHistory(), nil
	}
	return respond(404, "Not found"), nil
}
