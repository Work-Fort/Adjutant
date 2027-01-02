// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/pkg/sharedhost"
)

const defaultSleepAfter = 10 * time.Minute

// fileConfig is the JSON configuration file.
type fileConfig struct {
	// Settings are ADJUTANT_* settings for all agents, such as
	// ADJUTANT_PROVIDER. They come before the environment of the process.
	Settings map[string]string `json:"settings"`
	// Paused pauses all agents of a Fort: "after_turn" or "immediate" by
	// Fort ID.
	Paused map[string]sharedhost.PauseMode `json:"paused"`
	Agents []agentConfig                   `json:"agents"`
}

type agentConfig struct {
	FortID  string `json:"fort_id"`
	AgentID string `json:"agent_id"`
	// Exactly one of the two. The file is read with the configuration.
	SystemPrompt     string `json:"system_prompt"`
	SystemPromptFile string `json:"system_prompt_file"`
	// Settings are settings for this agent, before those for all.
	Settings map[string]string `json:"settings"`
	// SleepAfter is a duration such as "10m" (the default); "0s" is never.
	SleepAfter string    `json:"sleep_after"`
	Sharkfin   *endpoint `json:"sharkfin"`
	// Combine and Compute grant the repository tools and run_compute.
	Combine *endpoint        `json:"combine"`
	Compute *computeEndpoint `json:"compute"`

	sleepAfter time.Duration
}

// endpoint is how an agent reaches a service.
type endpoint struct {
	URL string `json:"url"`
	// TokenFile holds the bearer token. It is read for every request.
	TokenFile string `json:"token_file"`
	CertFile  string `json:"cert_file"`
	KeyFile   string `json:"key_file"`
	CAFile    string `json:"ca_file"`
}

type computeEndpoint struct {
	endpoint
	// Hosted says that URL is a submission endpoint, not a Nexus.
	Hosted bool `json:"hosted"`
}

func (a agentConfig) key() sharedhost.SessionKey {
	return sharedhost.SessionKey{FortID: a.FortID, AgentID: a.AgentID}
}

// loadConfig reads and checks the file at path.
func loadConfig(path string) (*fileConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields() // a misspelled field must not go unnoticed
	c := &fileConfig{}
	if err := d.Decode(c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: more than one JSON value", path)
	}
	if len(c.Agents) == 0 {
		return nil, fmt.Errorf("%s: no agents", path)
	}
	for fort, mode := range c.Paused {
		if mode != sharedhost.PauseAfterTurn && mode != sharedhost.PauseImmediate {
			return nil, fmt.Errorf("%s: paused: Fort %s: unknown mode %q", path, fort, mode)
		}
	}
	seen := map[sharedhost.SessionKey]bool{}
	for i := range c.Agents {
		a := &c.Agents[i]
		if err := c.check(a); err != nil {
			return nil, fmt.Errorf("%s: agent %d (%s): %w", path, i+1, a.key(), err)
		}
		if seen[a.key()] {
			return nil, fmt.Errorf("%s: agent %d: %s is listed twice", path, i+1, a.key())
		}
		seen[a.key()] = true
	}
	return c, nil
}

// check validates a and fills in what it leaves out.
func (c *fileConfig) check(a *agentConfig) error {
	if strings.TrimSpace(a.FortID) == "" || strings.TrimSpace(a.AgentID) == "" {
		return errors.New("fort_id and agent_id are required")
	}
	if (a.SystemPrompt == "") == (a.SystemPromptFile == "") {
		return errors.New("give either system_prompt or system_prompt_file")
	}
	if a.SystemPromptFile != "" {
		raw, err := os.ReadFile(a.SystemPromptFile)
		if err != nil {
			return err
		}
		a.SystemPrompt = string(raw)
	}
	if strings.TrimSpace(a.SystemPrompt) == "" {
		return errors.New("the system prompt is empty")
	}
	a.sleepAfter = defaultSleepAfter
	if a.SleepAfter != "" {
		d, err := time.ParseDuration(a.SleepAfter)
		if err != nil || d < 0 {
			return fmt.Errorf("invalid sleep_after %q", a.SleepAfter)
		}
		a.sleepAfter = d
	}
	if a.Sharkfin == nil {
		return errors.New("sharkfin.url is required")
	}
	if u, err := url.Parse(a.Sharkfin.URL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("sharkfin.url is not the base URL of a service")
	}
	if _, err := a.Sharkfin.tls(); err != nil {
		return fmt.Errorf("sharkfin: %w", err)
	}
	if _, err := a.tools(); err != nil {
		return err
	}
	_, _, err := c.model(*a)
	return err
}

// model returns the model settings of a and its client.
func (c *fileConfig) model(a agentConfig) (sharedhost.Config, sharedhost.Completer, error) {
	conf, err := sharedhost.LoadConfig(func(name string) (string, bool) {
		if v, ok := a.Settings[name]; ok {
			return v, true
		}
		if v, ok := c.Settings[name]; ok {
			return v, true
		}
		return os.LookupEnv(name)
	})
	if err != nil {
		return conf, nil, err
	}
	if conf.OpenAIModel == "" {
		return conf, nil, errors.New("ADJUTANT_NATIVE_MODEL is required")
	}
	client, err := sharedhost.NewCompleter(conf)
	return conf, client, err
}

// tools returns the tools that a is granted.
func (a agentConfig) tools() (*sharedhost.ToolRegistry, error) {
	registry := sharedhost.NewToolRegistry()
	if e := a.Combine; e != nil {
		tlsConfig, err := e.tls()
		if err != nil {
			return nil, fmt.Errorf("combine: %w", err)
		}
		reader, err := sharedhost.NewCombineReader(sharedhost.CombineConfig{URL: e.URL, TLS: tlsConfig, Token: e.token()})
		if err != nil {
			return nil, err
		}
		if err := sharedhost.RegisterCombineTools(registry, reader); err != nil {
			return nil, err
		}
	}
	if e := a.Compute; e != nil {
		tlsConfig, err := e.tls()
		if err != nil {
			return nil, fmt.Errorf("compute: %w", err)
		}
		newSubmitter := sharedhost.NewDirectComputeSubmitter
		if e.Hosted {
			newSubmitter = sharedhost.NewHostedComputeSubmitter
		}
		submitter, err := newSubmitter(sharedhost.ComputeConfig{URL: e.URL, TLS: tlsConfig, Token: e.token()})
		if err != nil {
			return nil, err
		}
		if err := sharedhost.RegisterComputeTool(registry, submitter); err != nil {
			return nil, err
		}
	}
	return registry, nil
}

// sameTools reports whether tools returns the same for a and b.
func (a agentConfig) sameTools(b agentConfig) bool {
	return equal(a.Combine, b.Combine) && equal(a.Compute, b.Compute)
}

func equal[T comparable](a, b *T) bool {
	return a == b || a != nil && b != nil && *a == *b
}

// readGrant identifies what a may read: "" for nothing. What was read under a
// grant must not outlive it.
func (a agentConfig) readGrant() string {
	if a.Combine == nil {
		return ""
	}
	raw, _ := json.Marshal(a.Combine)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (e endpoint) tls() (*tls.Config, error) {
	files := config.TLSConfig{CertFile: e.CertFile, KeyFile: e.KeyFile, CAFile: e.CAFile}
	if !files.Enabled() {
		return nil, nil
	}
	return config.BuildTLSConfig(files)
}

func (e endpoint) token() func(context.Context) (string, error) {
	if e.TokenFile == "" {
		return nil
	}
	return func(context.Context) (string, error) { return config.ReadSecretFile(e.TokenFile) }
}
