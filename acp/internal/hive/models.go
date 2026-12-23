// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/protoread"
)

// CatalogModel is a model of an account in Hive's catalog.
type CatalogModel struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name,omitempty"`
	// UnavailableSince is set by Hive for a model that it retired.
	UnavailableSince string `json:"unavailable_since,omitempty"`
}

// CatalogClient reads and writes the model catalog of Hive's accounts. It
// needs a catalog identity, not an agent.
type CatalogClient struct {
	http  *http.Client
	base  string
	token string
}

// NewCatalogClient returns a client for the Hive at baseURL.
func NewCatalogClient(baseURL, token string, tlsCfg config.TLSConfig) (*CatalogClient, error) {
	client, err := newHTTPClient(tlsCfg)
	if err != nil {
		return nil, err
	}
	return &CatalogClient{http: client, base: strings.TrimRight(baseURL, "/") + "/v1/catalog/accounts", token: token}, nil
}

// StatusError is an answer of Hive that is not a success.
type StatusError struct {
	Op     string
	Status int
}

func (e *StatusError) Error() string { return fmt.Sprintf("hive %s: HTTP %d", e.Op, e.Status) }

func (c *CatalogClient) do(ctx context.Context, method, path string, payload any) ([]byte, error) {
	var reader io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("hive %s %s: %w", strings.ToLower(method), strings.TrimPrefix(path, "/"), err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("hive %s %s: %w", strings.ToLower(method), strings.TrimPrefix(path, "/"), err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &StatusError{Op: strings.ToLower(method) + " " + strings.TrimPrefix(path, "/"), Status: resp.StatusCode}
	}
	return body, nil
}

// list returns the entries of a bare list or of the field (one of keys) of an
// object. Its errors never quote the answer.
func list(body []byte, keys ...string) ([]json.RawMessage, error) {
	raw := json.RawMessage(bytes.TrimSpace(body))
	if bytes.HasPrefix(raw, []byte("{")) {
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil {
			return nil, fmt.Errorf("malformed answer: not JSON")
		}
		raw = nil
		for _, key := range keys {
			if v, ok := object[key]; ok {
				raw = v
				break
			}
		}
	}
	var items []json.RawMessage
	if !bytes.HasPrefix(raw, []byte("[")) || json.Unmarshal(raw, &items) != nil {
		return nil, fmt.Errorf("malformed answer: no list")
	}
	return items, nil
}

// AccountModels is the answer of GET .../{account}/models.
type AccountModels struct {
	// Kind is the kind of the account; empty if Hive does not tell it here.
	Kind   string
	Models []CatalogModel
}

// AccountModels returns the models of account, also those with
// UnavailableSince, and its kind if the answer has it.
func (c *CatalogClient) AccountModels(ctx context.Context, account string) (AccountModels, error) {
	body, err := c.do(ctx, http.MethodGet, "/"+url.PathEscape(account)+"/models", nil)
	if err != nil {
		return AccountModels{}, err
	}
	var kind struct {
		Kind string `json:"kind"`
	}
	if t := bytes.TrimSpace(body); bytes.HasPrefix(t, []byte("{")) {
		_ = json.Unmarshal(t, &kind)
	}
	items, err := list(body, "models", "items")
	if err != nil {
		return AccountModels{}, fmt.Errorf("hive get models: %w", err)
	}
	out := make([]CatalogModel, 0, len(items))
	for _, item := range items {
		var m CatalogModel
		if json.Unmarshal(item, &m) != nil || m.ID == "" {
			return AccountModels{}, fmt.Errorf("hive get models: malformed answer: an entry has no id")
		}
		out = append(out, m)
	}
	return AccountModels{Kind: kind.Kind, Models: out}, nil
}

// Models returns the models of account, also those with UnavailableSince.
func (c *CatalogClient) Models(ctx context.Context, account string) ([]CatalogModel, error) {
	r, err := c.AccountModels(ctx, account)
	return r.Models, err
}

// Account is one account of the catalog.
type Account struct {
	Name string
	Kind string
}

// legacyAccount is the key older Hive servers named the account by.
type legacyAccount struct {
	Account string `json:"account"`
}

// Accounts lists the accounts of the catalog: a bare list (today) or a
// ListProviderAccountsResponse, of workfort.hive.v1.ProviderAccount.
func (c *CatalogClient) Accounts(ctx context.Context) ([]Account, error) {
	body, err := c.do(ctx, http.MethodGet, "", nil)
	if err != nil {
		return nil, err
	}
	items, err := list(body, "accounts", "items")
	if err != nil {
		return nil, fmt.Errorf("hive list accounts: %w", err)
	}
	out := make([]Account, 0, len(items))
	for _, item := range items {
		var in hivev1.ProviderAccount
		var legacy legacyAccount
		_ = json.Unmarshal(item, &legacy)
		name := legacy.Account
		if _, err := protoread.Decode(item, &in); err == nil && name == "" {
			name = in.GetName()
		}
		if name == "" {
			return nil, fmt.Errorf("hive list accounts: malformed answer: an entry has no name")
		}
		out = append(out, Account{Name: name, Kind: in.GetKind()})
	}
	return out, nil
}

// PutModel is a model sent to Hive. Only the ID and the name are sent: the
// context window and default settings are not known here.
type PutModel struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name,omitempty"`
	// ContextWindow is the model's real size, informational: nil leaves the
	// field out, and Hive keeps the value that it has stored.
	ContextWindow *int `json:"context_window,omitempty"`
}

// PutModels sends models for account. With complete the list is the whole
// current list, and Hive retires the models of the account that are not in it.
func (c *CatalogClient) PutModels(ctx context.Context, account string, models []PutModel, complete bool) error {
	_, err := c.do(ctx, http.MethodPut, "/"+url.PathEscape(account)+"/models", map[string]any{"models": models, "complete": complete})
	return err
}
