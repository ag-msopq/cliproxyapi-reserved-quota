package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type credential struct {
	Type         string          `json:"type"`
	Email        string          `json:"email"`
	AccessToken  string          `json:"access_token"`
	AccountID    string          `json:"account_id"`
	IDToken      string          `json:"id_token"`
	Proxy        json.RawMessage `json:"proxy_url"`
	LegacyProxy  string          `json:"proxy-url"`
	Organization string          `json:"organization_uuid"`
	AccountUUID  string          `json:"account_uuid"`
	SIWC         any             `json:"use_siwc"`
}

// Only fixed provider URLs receive credentials. Redirects never carry bearer tokens.
func quotaURL(provider string) string {
	if provider == "claude" {
		return "https://api.anthropic.com/api/oauth/usage"
	}
	return "https://chatgpt.com/backend-api/wham/usage"
}

func (c credential) proxySetting(host string) string {
	value := c.LegacyProxy
	if c.Proxy != nil {
		// Even explicit null takes precedence over the legacy alias in CPA.
		value = ""
		_ = json.Unmarshal(c.Proxy, &value)
	}
	if v := strings.TrimSpace(value); v != "" {
		return v
	}
	return strings.TrimSpace(host)
}

func (c credential) identity() string {
	if strings.EqualFold(strings.TrimSpace(c.Type), "codex") {
		return workspaceID(c)
	}
	return c.Organization + "\x00" + c.AccountUUID
}

func getCredential(a account) (credential, error) {
	var stored struct {
		JSON credential `json:"json"`
	}
	if err := hostCall("host.auth.get", map[string]string{"auth_index": a.Index}, &stored); err != nil {
		return credential{}, err
	}
	c := stored.JSON
	c.Type = strings.ToLower(strings.TrimSpace(c.Type))
	c.Email = strings.TrimSpace(c.Email)
	if c.Type != a.Provider || c.Email != a.Email || (c.Type != "claude" && c.Type != "codex") {
		return credential{}, errIdentity
	}
	return c, nil
}

func fetchQuota(ctx context.Context, a account, hostProxy string) (samples, error) {
	c, err := getCredential(a)
	if err != nil {
		return nil, err
	}
	if c.identity() != a.identity || c.mixed() {
		return nil, errIdentity
	}
	return readProvider(ctx, a.Provider, c, quotaURL(a.Provider), hostProxy)
}

var errIdentity = errors.New("OAuth identity changed")
var quotaUnreachable = errors.New("quota service unavailable")
var invalidQuota = errors.New("no usable provider reading")

func workspaceID(c credential) string {
	if c.AccountID != "" {
		return c.AccountID
	}
	parts := strings.Split(c.IDToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Auth struct {
			ID string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return claims.Auth.ID
}

func readProvider(ctx context.Context, provider string, c credential, endpoint, hostProxy string) (samples, error) {
	if c.AccessToken == "" {
		return nil, errors.New("Missing OAuth token")
	}
	if provider == "codex" {
		c.AccountID = workspaceID(c)
	}
	if provider == "codex" && c.AccountID == "" {
		return nil, errors.New("Missing Codex account ID")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.AccessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", pluginID+"/"+pluginVersion)
	if provider == "claude" {
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	} else {
		req.Header.Set("ChatGPT-Account-Id", c.AccountID)
	}
	client := http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	proxySetting := c.proxySetting(hostProxy)
	if proxySetting != "" {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		defer tr.CloseIdleConnections()
		if strings.EqualFold(proxySetting, "direct") || strings.EqualFold(proxySetting, "none") {
			tr.Proxy = nil
		} else {
			proxy, err := url.Parse(proxySetting)
			if err != nil || proxy.Hostname() == "" || !strings.Contains("|http|https|socks5|socks5h|", "|"+proxy.Scheme+"|") {
				return nil, errors.New("Invalid quota proxy URL")
			}
			tr.Proxy = http.ProxyURL(proxy)
		}
		client.Transport = tr
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, quotaUnreachable
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		if resp.StatusCode == 429 {
			return nil, &quotaBackoff{quotaRetryDelay(resp.Header.Get("Retry-After"), time.Now(), firstCooldown)}
		}
		return nil, fmt.Errorf("Quota service returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1048577))
	if err != nil {
		return nil, quotaUnreachable
	}
	if len(raw) > 1048576 {
		return nil, invalidQuota
	}
	s := fromJSON(provider, raw, time.Now())
	if len(s) == 0 {
		return nil, invalidQuota
	}
	return s, nil
}

func quotaRetryDelay(header string, now time.Time, fallback time.Duration) time.Duration {
	header = strings.TrimSpace(header)
	if seconds, err := strconv.ParseUint(header, 10, 64); err == nil {
		return time.Duration(min(seconds, uint64(math.MaxInt64/int64(time.Second)))) * time.Second
	}
	if date, err := http.ParseTime(header); err == nil {
		return max(0, date.Sub(now))
	}
	return fallback
}

type quotaBackoff struct{ delay time.Duration }

func (*quotaBackoff) Error() string { return "quota service rate limited" }

func (c credential) mixed() bool {
	if c.Type != "codex" || c.SIWC == nil {
		return false
	}
	v := strings.ToLower(strings.TrimSpace(fmt.Sprint(c.SIWC)))
	return v != "false" && v != "0" && v != "" && v != "no" && v != "off"
}

// Host auth indexes identify paths, not workspaces. Recheck the local file
// even if a replacement preserved its mtime. Never retain token material.
func identify(ctx context.Context, files []account) {
	for i := range files {
		if ctx.Err() != nil {
			return
		}
		a := &files[i]
		if !a.eligible() {
			continue
		}
		a.Email = strings.TrimSpace(a.Email)
		c, err := getCredential(*a)
		if err != nil {
			a.problem = "Cannot verify OAuth identity"
			continue
		}
		if c.mixed() {
			a.problem = "Mixed SIWC credentials are not supported"
		}
		a.identity = c.identity()
		if a.Email == "" && strings.Trim(a.identity, "\x00") == "" {
			a.problem = "Missing OAuth identity"
		}
	}
}
