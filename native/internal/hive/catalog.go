// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/Work-Fort/Adjutant/native/internal/catalog"
	"github.com/Work-Fort/Adjutant/native/internal/config"
)

var accountPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Hive's REST endpoint expects numeric JSON, not ProtoJSON int64 strings.
func marshalPush(models []catalog.Model, complete bool) ([]byte, error) {
	req := &hivev1.PutCatalogModelsRequest{Complete: complete}
	for _, m := range models {
		d := &hivev1.DiscoveredModel{Id: m.ID, DisplayName: m.DisplayName, Features: m.Features}
		if m.ContextWindow > 0 {
			d.ContextWindow = new(int64(m.ContextWindow))
		}
		if m.MaxContextWindow > 0 {
			d.MaxContextWindow = new(int64(m.MaxContextWindow))
		}
		if m.AutoCompactTokenLimit > 0 {
			d.AutoCompactTokenLimit = new(int64(m.AutoCompactTokenLimit))
		}
		if m.EffectiveContextWindowPercent > 0 {
			d.EffectiveContextWindowPercent = new(m.EffectiveContextWindowPercent)
		}
		if m.DefaultSettings != nil {
			// Preserve the allowlisted settings' JSON tags and nested extra_body.
			raw, err := json.Marshal(m.DefaultSettings)
			if err != nil {
				return nil, err
			}
			d.DefaultSettings = &structpb.Struct{}
			if err := json.Unmarshal(raw, d.DefaultSettings); err != nil {
				return nil, err
			}
		}
		req.Models = append(req.Models, d)
	}
	return json.Marshal(req)
}

// PushModels sends discovered models to Hive's model catalog for account (PUT
// /v1/catalog/accounts/{account}/models). Hive adds them; with complete, models
// is the whole current list of the account and Hive also retires the ones not
// in it. The push sends only what the provider's model list reports (IDs,
// display names, context windows, default settings and features), never
// base_url, credential_ref or presets.
func PushModels(ctx context.Context, hiveURL, token string, tlsCfg config.TLSConfig, account string, models []catalog.Model, complete bool) error {
	if !accountPattern.MatchString(account) {
		return fmt.Errorf("invalid account name %q", account)
	}
	if len(models) == 0 {
		return errors.New("no valid models to push")
	}
	if len(models) > catalog.HardMaxModels {
		return fmt.Errorf("refusing to push %d models (cap %d)", len(models), catalog.HardMaxModels)
	}
	body, err := marshalPush(models, complete)
	if err != nil {
		return err
	}
	transport := &http.Transport{} // Hive is never behind the proxy
	if tlsCfg.Enabled() {
		tc, err := config.BuildTLSConfig(tlsCfg)
		if err != nil {
			return err
		}
		transport.TLSClientConfig = tc
	}
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	endpoint := strings.TrimRight(hiveURL, "/") + "/v1/catalog/accounts/" + url.PathEscape(account) + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("push catalog: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("push catalog: HTTP %d: %s", resp.StatusCode, truncate(strings.TrimSpace(string(respBody)), 300))
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
