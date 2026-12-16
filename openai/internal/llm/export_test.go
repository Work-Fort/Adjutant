// SPDX-License-Identifier: Apache-2.0

package llm

import "net/http"

// SetTransport lets tests answer requests for real provider hosts.
func (c *Client) SetTransport(rt http.RoundTripper) { c.httpClient.Transport = rt }
