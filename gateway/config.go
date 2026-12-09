package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

//go:embed routes.json
var defaultConfig []byte

type duration struct{ time.Duration }

func (d *duration) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	value, err := time.ParseDuration(text)
	if err != nil || value <= 0 {
		return errors.New("expected a positive duration such as 5s")
	}
	d.Duration = value
	return nil
}

type routeConfig struct {
	Method              string `json:"method"`
	Path                string `json:"path"`
	Upstream            string `json:"upstream"`
	Auth                string `json:"auth"`
	PaymentServiceToken bool   `json:"payment_service_token,omitempty"`
}

type jwksConfig struct {
	URL             string   `json:"url"`
	Issuer          string   `json:"issuer"`
	Audience        string   `json:"audience"`
	RefreshInterval duration `json:"refresh_interval"`
	MaxAge          duration `json:"max_age"`
	Timeout         duration `json:"timeout"`
}

type rateConfig struct {
	IPRate    float64 `json:"ip_requests_per_second"`
	IPBurst   int     `json:"ip_burst"`
	UserRate  float64 `json:"user_requests_per_second"`
	UserBurst int     `json:"user_burst"`
}

type config struct {
	Listen          string            `json:"listen"`
	Upstreams       map[string]string `json:"upstreams"`
	JWKS            jwksConfig        `json:"jwks"`
	CORSOrigins     []string          `json:"cors_origins"`
	MaxBodyBytes    int64             `json:"max_body_bytes"`
	UpstreamTimeout duration          `json:"upstream_timeout"`
	Rate            rateConfig        `json:"rate_limit"`
	Routes          []routeConfig     `json:"routes"`
}

func loadConfig(filename, bindOverride string) (config, error) {
	raw := defaultConfig
	if filename != "" {
		data, err := os.ReadFile(filename)
		if err != nil {
			return config{}, fmt.Errorf("read gateway config: %w", err)
		}
		raw = data
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var cfg config
	if err := dec.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("decode gateway config: %w", err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return cfg, errors.New("gateway config must contain one JSON object")
	}
	if bindOverride != "" {
		cfg.Listen = bindOverride
	}
	return cfg, cfg.validate()
}

var literalPath = regexp.MustCompile(`^/[A-Za-z0-9._/-]*$`)

func (c config) validate() error {
	if _, port, err := net.SplitHostPort(c.Listen); err != nil || port == "" {
		return errors.New("listen must contain a host and port")
	}
	jwksURL, err := httpURL(c.JWKS.URL)
	if err != nil || jwksURL.Path == "" || c.JWKS.Issuer == "" || c.JWKS.Audience == "" ||
		c.JWKS.Timeout.Duration <= 0 || c.JWKS.RefreshInterval.Duration <= 0 || c.JWKS.MaxAge.Duration <= c.JWKS.RefreshInterval.Duration {
		return errors.New("jwks requires an HTTP(S) URL, issuer, audience, and positive timings with max_age above refresh_interval")
	}
	if c.MaxBodyBytes < 1 || c.MaxBodyBytes > 16<<20 || c.UpstreamTimeout.Duration <= 0 {
		return errors.New("max_body_bytes must be between 1 and 16777216 and upstream_timeout must be positive")
	}
	if c.Rate.IPRate <= 0 || c.Rate.UserRate <= 0 || math.IsInf(c.Rate.IPRate, 0) || math.IsInf(c.Rate.UserRate, 0) ||
		c.Rate.IPBurst < 1 || c.Rate.UserBurst < 1 {
		return errors.New("rate limits and bursts must be positive")
	}
	for name, value := range c.Upstreams {
		target, err := httpURL(value)
		if err != nil || (target.Path != "" && target.Path != "/") {
			return fmt.Errorf("upstream %q must be an HTTP(S) origin", name)
		}
	}
	for _, origin := range c.CORSOrigins {
		target, err := httpURL(origin)
		if err != nil || target.Path != "" {
			return errors.New("cors_origins must contain exact HTTP(S) origins")
		}
	}
	if len(c.Routes) == 0 {
		return errors.New("at least one gateway route is required")
	}
	seen := make(map[string]bool)
	for _, r := range c.Routes {
		literal := strings.TrimSuffix(r.Path, "/{id}")
		if !supportedMethod(r.Method) || !literalPath.MatchString(literal) || path.Clean(r.Path) != r.Path ||
			r.Path == "/healthz" || r.Path == "/readyz" {
			return fmt.Errorf("invalid gateway route %s %q", r.Method, r.Path)
		}
		key := r.Method + " " + r.Path
		if seen[key] || c.Upstreams[r.Upstream] == "" || (r.Auth != "public" && r.Auth != "required") {
			return fmt.Errorf("route %s must be unique and specify a configured upstream and auth mode", key)
		}
		if r.PaymentServiceToken && r.Auth != "required" {
			return fmt.Errorf("route %s requires edge authentication to delegate a payment token", key)
		}
		seen[key] = true
	}
	return nil
}

func supportedMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return true
	default:
		return false
	}
}

func httpURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || u.RawPath != "" {
		return nil, errors.New("expected an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	return u, nil
}
