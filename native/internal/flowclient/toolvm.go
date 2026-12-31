// SPDX-License-Identifier: Apache-2.0

package flowclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"github.com/Work-Fort/Proto/wire"
)

// maxToolVmResponse bounds the answer of CreateWorkerToolVm.
const maxToolVmResponse = 64 << 10

// CreateWorkerToolVm creates the tool VM of a worker's attempt, or returns the
// one it has, with a new exec token: POST /v1/items/{id}/worker/tool-vm. Only
// adjutant-native has this call; it is not in adjutant-acp's copy of the
// package.
//
// Every successful call revokes the VM's earlier exec tokens and closes the
// streams that use them, so call it through nexusexec.TokenManager. A refusal
// (a *StatusError with 403 or 404 for a stale attempt) rotates nothing.
//
// The answer's exec_token is a secret: never log the message, store it or pass
// it to a child process. Errors never carry any part of an answer. Redirects
// are not followed.
func (c *Client) CreateWorkerToolVm(ctx context.Context, itemID, spawnAttemptID string) (*flowv1.CreateWorkerToolVmResponse, error) {
	if itemID == "" || spawnAttemptID == "" {
		return nil, errors.New("flow: create tool VM: the item ID and the spawn attempt ID are required")
	}
	body, err := wire.Marshal(&flowv1.CreateWorkerToolVmRequest{SpawnAttemptId: spawnAttemptID})
	if err != nil {
		return nil, fmt.Errorf("flow: create tool VM: %w", err)
	}
	path := "/v1/items/" + url.PathEscape(itemID) + "/worker/tool-vm"
	req, err := c.newRequest(ctx, http.MethodPost, path, nil, body)
	if err != nil {
		return nil, fmt.Errorf("flow: create tool VM: %w", redact(err))
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("flow: create tool VM: %w", redact(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return nil, &StatusError{Method: http.MethodPost, Path: path, Code: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxToolVmResponse+1))
	if err != nil {
		return nil, fmt.Errorf("flow: create tool VM: read answer: %w", err)
	}
	if len(data) > maxToolVmResponse {
		return nil, errors.New("flow: create tool VM: the answer is too large")
	}
	out := &flowv1.CreateWorkerToolVmResponse{}
	if wire.Unmarshal(data, out) != nil {
		// The decoder's error can quote the answer.
		return nil, errors.New("flow: create tool VM: the answer does not decode")
	}
	out.Node = strings.TrimRight(out.GetNode(), "/")
	switch {
	case out.GetVmId() == "":
		return nil, errors.New("flow: create tool VM: the answer has no vm_id")
	case !validNode(out.GetNode()):
		return nil, errors.New("flow: create tool VM: the answer's node is not an http:// or https:// base URL")
	case out.GetExecToken() == "":
		return nil, errors.New("flow: create tool VM: the answer has no exec_token")
	case out.GetExecTokenExpiresAt() == nil || !out.GetExecTokenExpiresAt().IsValid():
		return nil, errors.New("flow: create tool VM: the answer has no valid exec_token_expires_at")
	}
	return out, nil
}

func validNode(node string) bool {
	u, err := url.Parse(node)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" &&
		u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}
