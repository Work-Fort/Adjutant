// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// SetTransport lets tests answer requests for real provider hosts.
func (c *Client) SetTransport(rt http.RoundTripper) { c.httpClient.Transport = rt }

// HasEncryptedReasoning reports whether m holds an encrypted reasoning item.
func HasEncryptedReasoning(m Message) bool {
	items, _ := m.Native.(responseItems)
	for _, item := range items {
		if strings.Contains(string(item), `"encrypted_content"`) {
			return true
		}
	}
	return false
}

// SetVsockClient replaces the vsock HTTP client constructor until the test ends.
func SetVsockClient(t interface{ Cleanup(func()) }, f func(port uint32, timeout time.Duration) *http.Client) {
	old := newVsockClient
	newVsockClient = f
	t.Cleanup(func() { newVsockClient = old })
}

// NativeItems returns raw Responses output items as a Message.Native value.
func NativeItems(raw ...string) any {
	items := make(responseItems, len(raw))
	for i, r := range raw {
		items[i] = json.RawMessage(r)
	}
	return items
}

// IncludesReasoning reports whether c asks for encrypted reasoning by default.
func IncludesReasoning(c *ResponsesClient) bool { return c.includeReasoning }
