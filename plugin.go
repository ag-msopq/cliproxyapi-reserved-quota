package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const pluginID = "reserved-quota"
const pluginVersion = "0.1.1"

func main() {}

type plugin struct {
	sync.RWMutex
	engine *engine
	path   string
}

// CPA's default plugins directory is relative to its working directory, which is
// /CLIProxyAPI in the official image. Prefer that one even if a container starts
// elsewhere, so that existing installations keep their data.
func defaultDatabase() (string, error) {
	root := "/CLIProxyAPI/plugins"
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		root = "plugins"
	}
	return filepath.Abs(filepath.Join(root, "data", pluginID, "state.sqlite"))
}

func (p *plugin) register(raw []byte) (any, error) {
	var req struct {
		Config []byte `json:"config_yaml"`
		Schema int    `json:"schema_version"`
	}
	if json.Unmarshal(raw, &req) != nil || req.Schema < 12 {
		return nil, errors.New("reserved-quota requires CPA schema 12 or later")
	}
	var cfg struct {
		Database string `yaml:"database"`
		Enabled  bool   `yaml:"enabled"`
		Priority int    `yaml:"priority"`
		// CPA passes its installation manifest alongside plugin settings.
		Store yaml.Node `yaml:"store"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(req.Config))
	decoder.KnownFields(true)
	if len(req.Config) > 0 && (decoder.Decode(&cfg) != nil || decoder.Decode(new(any)) != io.EOF) {
		return nil, errors.New("invalid reserved-quota configuration")
	}
	if cfg.Database == "" {
		path, err := defaultDatabase()
		if err != nil {
			return nil, err
		}
		cfg.Database = path
	}
	p.Lock()
	defer p.Unlock()
	if p.engine != nil && cfg.Database != p.path {
		return nil, errors.New("restart CPA to change reserved-quota database")
	}
	if p.engine == nil {
		db, err := openStore(cfg.Database, time.Now())
		if err != nil {
			return nil, err
		}
		e := newEngine(db)
		ctx, cancel := context.WithCancel(context.Background())
		e.cancel = cancel
		p.engine, p.path = e, cfg.Database
		go e.run(ctx)
	}
	return map[string]any{
		"schema_version": 12,
		"metadata": map[string]string{
			"Name": pluginID, "Version": pluginVersion,
			"Author":           "Reserved Quota contributors",
			"GitHubRepository": "https://github.com/ag-msopq/cliproxyapi-reserved-quota",
		},
		"capabilities": map[string]bool{
			"request_interceptor":                  true,
			"request_interceptor_omit_body_before": true,
			"request_interceptor_omit_body_after":  true,
			"management_api":                       true,
			"usage_plugin":                         true,
			"model_provider":                       true,
		},
	}, nil
}

func (p *plugin) stop() {
	p.Lock()
	defer p.Unlock()
	if e := p.engine; e != nil {
		e.cancel()
		<-e.done
		e.db.Close()
		p.engine = nil
	}
}

func (p *plugin) handle(method string, raw []byte) (any, error) {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		return p.register(raw)
	case "plugin.quiesce", "plugin.shutdown":
		p.stop()
		return struct{}{}, nil
	case "management.register":
		return managementRegistration(), nil
	case "request.intercept_before", "model.for_auth":
		return struct{}{}, nil
	}
	p.RLock()
	defer p.RUnlock()
	e := p.engine
	if e == nil {
		return nil, errors.New("reserved-quota not running")
	}
	switch method {
	case "model.static":
		// Only learn the host's network policy; don't supply or alter models.
		var req struct{ Host struct{ ProxyURL *string } }
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		e.mu.Lock()
		e.proxy = req.Host.ProxyURL
		e.mu.Unlock()
		e.signal()
	case "request.intercept_after":
		var req struct {
			Metadata struct {
				ID string `json:"selected_auth_id"`
			}
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		return e.intercept(req.Metadata.ID, time.Now()), nil
	case "usage.handle":
		return struct{}{}, e.usage(raw, time.Now())
	case "management.handle":
		return e.management(raw)
	default:
		return nil, errors.New("unsupported method")
	}
	return struct{}{}, nil
}
