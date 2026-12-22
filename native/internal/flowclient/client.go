// SPDX-License-Identifier: Apache-2.0

// Package flowclient talks to Flow's schedule and wake API (Work-Fort/Proto
// workfort.flow.v1, "Option B" centralized heartbeat): `adjutant cron` keeps
// its schedules in Flow, and a persistent runner follows its wakes over one
// outbound Server-Sent Events stream.
//
// The package is the same in adjutant-acp and adjutant-native (checked by
// copy_test.go in adjutant-native).
package flowclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/clientcert"
)

// RequestTimeout bounds a single REST request. The wake stream has none.
const RequestTimeout = 30 * time.Second

// Config is how to reach Flow. Flow mode is on when URL is set.
type Config struct {
	URL      string
	CertFile string
	KeyFile  string
	CAFile   string
	Token    string // optional bearer token
}

// Enabled reports whether Flow manages the schedules (FLOW_URL is set).
func (c Config) Enabled() bool { return c.URL != "" }

// Enabled reports whether FLOW_URL is set in the environment.
func Enabled(getenv func(string) string) bool {
	return strings.TrimSpace(getenv("FLOW_URL")) != ""
}

// ConfigFromEnv reads FLOW_URL, the client certificate (FLOW_CLIENT_CERT,
// FLOW_CLIENT_KEY, FLOW_CA_CERT, falling back to ADJUTANT_TLS_CERT,
// ADJUTANT_TLS_KEY, ADJUTANT_TLS_CA) and an optional bearer token (FLOW_TOKEN,
// else the file named by FLOW_TOKEN_FILE or FLOW_CREDENTIALS_FILE, holding the
// raw token or JSON {"token": ...}).
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	env := func(k string) string { return strings.TrimSpace(getenv(k)) }
	pick := func(primary, fallback string) string {
		if v := env(primary); v != "" {
			return v
		}
		return env(fallback)
	}
	c := Config{URL: strings.TrimRight(env("FLOW_URL"), "/")}
	if c.URL == "" {
		return c, nil
	}
	// A pair is taken together, so a Flow cert is never mixed with another key.
	if env("FLOW_CLIENT_CERT") != "" || env("FLOW_CLIENT_KEY") != "" {
		c.CertFile, c.KeyFile = env("FLOW_CLIENT_CERT"), env("FLOW_CLIENT_KEY")
	} else {
		c.CertFile, c.KeyFile = env("ADJUTANT_TLS_CERT"), env("ADJUTANT_TLS_KEY")
	}
	c.CAFile = pick("FLOW_CA_CERT", "ADJUTANT_TLS_CA")
	c.Token = env("FLOW_TOKEN")
	if c.Token == "" {
		if file := pick("FLOW_TOKEN_FILE", "FLOW_CREDENTIALS_FILE"); file != "" {
			token, err := readToken(file)
			if err != nil {
				return Config{}, err
			}
			c.Token = token
		}
	}
	return c, nil
}

// readToken reads a raw token or JSON {"token": ...}.
func readToken(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("flow token: %w", err)
	}
	text := strings.TrimSpace(string(data))
	if strings.HasPrefix(text, "{") {
		var v struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			return "", fmt.Errorf("flow token: %s is not valid JSON", path)
		}
		text = strings.TrimSpace(v.Token)
	}
	if text == "" {
		return "", fmt.Errorf("flow token: %s holds no token", path)
	}
	return text, nil
}

// TLSConfig builds the client TLS settings: TLS 1.3, the client certificate if
// set, and the system roots plus the configured CA.
func (c Config) TLSConfig() (*tls.Config, error) {
	if (c.CertFile == "") != (c.KeyFile == "") {
		return nil, errors.New("flow: both the client certificate and its key must be set")
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13}
	if c.CertFile != "" {
		getCert, err := clientcert.GetClientCertificate(c.CertFile, c.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("flow: load client certificate: %w", err)
		}
		cfg.GetClientCertificate = getCert
	}
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("flow: read CA: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("flow: no certificates in CA file %s", c.CAFile)
		}
		cfg.RootCAs = pool
	}
	return cfg, nil
}

// Client calls Flow's REST API.
type Client struct {
	base   *url.URL
	token  string
	http   *http.Client // REST, with RequestTimeout
	stream *http.Client // wake stream: no body read timeout
}

// New returns a Client for c.
func New(c Config) (*Client, error) {
	if c.URL == "" {
		return nil, errors.New("flow: FLOW_URL is not set")
	}
	base, err := url.Parse(c.URL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, fmt.Errorf("flow: invalid FLOW_URL")
	}
	tlsCfg, err := c.TLSConfig()
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsCfg
	transport.ForceAttemptHTTP2 = true
	return &Client{
		base:   base,
		token:  c.Token,
		http:   &http.Client{Transport: transport, Timeout: RequestTimeout},
		stream: &http.Client{Transport: transport},
	}, nil
}

// NewFromEnv is ConfigFromEnv followed by New.
func NewFromEnv(getenv func(string) string) (*Client, error) {
	c, err := ConfigFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	return New(c)
}

func (c *Client) endpoint(path string, query url.Values) string {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawQuery = query.Encode()
	return u.String()
}

func (c *Client) newRequest(ctx context.Context, method, path string, query url.Values, body []byte) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint(path, query), r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return req, nil
}

// do sends a REST request and returns the body of a response with the wanted
// status, or an error that carries Flow's problem detail.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body []byte, want int) ([]byte, error) {
	req, err := c.newRequest(ctx, method, path, query, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("flow: %s %s: %w", method, path, redact(err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("flow: %s %s: %w", method, path, err)
	}
	if resp.StatusCode != want {
		return nil, &StatusError{Method: method, Path: path, Code: resp.StatusCode, Detail: problemDetail(data)}
	}
	return data, nil
}

// StatusError is an unexpected answer from Flow.
type StatusError struct {
	Method, Path string
	Code         int
	Detail       string
}

func (e *StatusError) Error() string {
	msg := fmt.Sprintf("flow: %s %s: %d %s", e.Method, e.Path, e.Code, http.StatusText(e.Code))
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

// problemDetail extracts the message of an RFC 9457 problem (Huma error model).
func problemDetail(data []byte) string {
	var p struct {
		Title  string `json:"title"`
		Detail string `json:"detail"`
		Errors []struct {
			Message  string `json:"message"`
			Location string `json:"location"`
		} `json:"errors"`
	}
	if json.Unmarshal(data, &p) != nil {
		s := strings.TrimSpace(string(data))
		if len(s) > 200 {
			s = s[:200] + "..."
		}
		return s
	}
	msg := p.Detail
	if msg == "" {
		msg = p.Title
	}
	for _, e := range p.Errors {
		part := e.Message
		if e.Location != "" {
			part = e.Location + ": " + part
		}
		msg += "; " + part
	}
	return strings.TrimPrefix(msg, "; ")
}

// redact drops the URL from transport errors, so host names stay out of the
// agent's terminal and logs.
func redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// HasCapability tells whether Flow's /ui/health answer lists capability, in
// "capabilities" as a list of names or as an object of flags. Any failure
// counts as no.
func (c *Client) HasCapability(ctx context.Context, capability string) bool {
	if c == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	data, err := c.do(ctx, http.MethodGet, "/ui/health", nil, nil, http.StatusOK)
	if err != nil {
		return false
	}
	return HealthHasCapability(data, capability)
}

// HealthHasCapability reads a /ui/health answer for HasCapability.
func HealthHasCapability(data []byte, capability string) bool {
	var health struct {
		Capabilities json.RawMessage `json:"capabilities"`
	}
	if json.Unmarshal(data, &health) != nil || len(health.Capabilities) == 0 {
		return false
	}
	var list []string
	if json.Unmarshal(health.Capabilities, &list) == nil {
		return slices.Contains(list, capability)
	}
	var flags map[string]any
	if json.Unmarshal(health.Capabilities, &flags) == nil {
		v, ok := flags[capability]
		b, isBool := v.(bool)
		return ok && (!isBool || b)
	}
	return false
}
