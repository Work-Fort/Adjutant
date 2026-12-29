// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

// MaxHandoffBytes is the largest note Hive accepts.
const MaxHandoffBytes = 32 << 10

const handoffAttempts = 3

// HandoffContextEnv carries the session's writer proof to the hive CLI, which
// sends it with `hive handoff set`. It is never a command-line argument.
const HandoffContextEnv = "HIVE_HANDOFF_CONTEXT_REF"

var (
	// ErrHandoffUnsupported means this Hive predates the handoff endpoints.
	ErrHandoffUnsupported = errors.New("hive has no handoff endpoints")
	// ErrHandoffStale means Hive refused the session's writer proof (HTTP 409
	// or 412): the agent's permissions changed since the session booted. It
	// is final: the text comes from history built with the old permissions
	// and must never be sent again.
	ErrHandoffStale = errors.New("hive refused the handoff note: the session's authorization is stale")
	// ErrHandoffChanged means the note is another version by now (HTTP 412 on
	// DELETE): nothing was deleted.
	ErrHandoffChanged = errors.New("the handoff note changed since it was read")
	// ErrHandoffUnconfirmed means Hive answered a PUT with 2xx, so it
	// committed the note, but its receipt could not be read: the note's
	// version is unknown. It is final: the PUT is never repeated (another
	// writer may have replaced the note since) and the note is never deleted.
	ErrHandoffUnconfirmed = errors.New("hive stored the handoff note but its receipt is unreadable")
	// ErrHandoffWritesDisabled means writes were turned off for this boot
	// after a revocation (DisableWrites): nothing was sent.
	ErrHandoffWritesDisabled = errors.New("handoff writes are disabled for this session: its authorization was revoked")
)

// HandoffNote is the note an agent left for its next boot. Version is Hive's
// opaque note_version, new for every committed write; it identifies the note
// and is the only thing a delete may name. A note without one comes from a
// Hive that does not fence notes against permission changes: it is
// unverified, so it is neither resumed nor deleted. UpdatedAt is kept exactly
// as Hive sent it, for display.
type HandoffNote struct {
	Content   string `json:"content"`
	UpdatedAt string `json:"updated_at"`
	Version   string `json:"note_version,omitempty"`
}

// Verified reports whether Hive vouches for the note (it has a note_version).
func (n HandoffNote) Verified() bool { return validNoteVersion(n.Version) }

// HandoffClient reads and writes /v1/agents/me/handoff. Requests are retried a
// few times on network errors and HTTP 5xx. Errors never contain note content
// or the writer proof.
type HandoffClient struct {
	http       *http.Client
	endpoint   string
	token      string
	interval   time.Duration
	contextRef string // writer proof of the boot provisioning; secret

	writesOff atomic.Bool // set for good by DisableWrites
}

// NewHandoffClient returns a client for the Hive at baseURL. contextRef is the
// boot provisioning's handoff_context_ref: every Put sends it unchanged, also
// after provisioning was read again, so that Hive refuses notes derived from
// history built with permissions the agent has lost since.
func NewHandoffClient(baseURL, token string, tlsCfg config.TLSConfig, interval time.Duration, contextRef string) (*HandoffClient, error) {
	httpClient, err := newHTTPClient(tlsCfg)
	if err != nil {
		return nil, err
	}
	// Redirects are never followed: Go would send the PUT body, with the
	// writer proof, again to wherever Hive points.
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &HandoffClient{
		http:       httpClient,
		endpoint:   strings.TrimRight(baseURL, "/") + "/v1/agents/me/handoff",
		token:      token,
		interval:   interval,
		contextRef: contextRef,
	}, nil
}

// DisableWrites turns Put off for good: after a revocation no note derived
// from this session's history is ever sent with its writer proof, also not
// once access was restored. It is safe for concurrent use.
func (c *HandoffClient) DisableWrites() {
	c.writesOff.Store(true)
}

// Get returns the stored note; found is false when there is none.
func (c *HandoffClient) Get(ctx context.Context) (note HandoffNote, found bool, err error) {
	status, body, err := c.do(ctx, http.MethodGet, nil, "")
	switch {
	case err != nil:
		return note, false, err
	case status == http.StatusNotFound:
		return note, false, nil
	case status != http.StatusOK:
		return note, false, fmt.Errorf("get handoff note: HTTP %d", status)
	}
	if note, err = decodeHandoff(body); err != nil {
		return HandoffNote{}, false, errors.New("get handoff note: invalid response")
	}
	return note, true, nil
}

// Put stores content as the note, replacing any other, with the session's
// writer proof. ErrHandoffStale: Hive refused the proof; discard the content.
// ErrHandoffUnconfirmed: Hive committed it without a readable receipt, or
// with one that has no valid note_version. ErrHandoffWritesDisabled: nothing was sent (DisableWrites).
func (c *HandoffClient) Put(ctx context.Context, content string) (HandoffNote, error) {
	var note HandoffNote
	if c.writesOff.Load() {
		return note, ErrHandoffWritesDisabled
	}
	payload, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(&hivev1.PutHandoffRequest{Content: content, ContextRef: c.contextRef})
	if err != nil {
		return note, err
	}
	status, body, err := c.do(ctx, http.MethodPut, payload, "")
	switch {
	case err != nil:
		return note, err
	case status == http.StatusConflict, status == http.StatusPreconditionFailed:
		return note, ErrHandoffStale
	case status == http.StatusMethodNotAllowed, status == http.StatusNotImplemented:
		return note, ErrHandoffUnsupported
	case status < 200 || status >= 300:
		return note, fmt.Errorf("put handoff note: HTTP %d", status)
	}
	// Committed: without a readable receipt (a body cut off or empty, not a
	// note, or a note without a valid note_version) the version is unknown,
	// and the PUT is not repeated.
	if len(body) == 0 {
		return note, ErrHandoffUnconfirmed
	}
	if note, err = decodeHandoff(body); err != nil || !note.Verified() {
		return HandoffNote{}, ErrHandoffUnconfirmed
	}
	return note, nil
}

// Delete removes the note of version (If-Match), and only that one. nil means
// Hive confirmed that this version is gone. ErrHandoffChanged: the note is
// another version by now and stays. A version that is not a valid
// note_version sends nothing: a caller that does not know the version leaves
// the note alone, and Hive itself invalidates notes of revoked permissions.
// Hive answers 204 even without a note, so a 404 means the endpoint is missing.
func (c *HandoffClient) Delete(ctx context.Context, version string) error {
	if !validNoteVersion(version) {
		return errors.New("delete handoff note: no note version")
	}
	status, _, err := c.do(ctx, http.MethodDelete, nil, `"`+version+`"`)
	switch {
	case err != nil:
		return err
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusPreconditionFailed:
		return ErrHandoffChanged
	case status == http.StatusNotFound, status == http.StatusMethodNotAllowed, status == http.StatusNotImplemented:
		return ErrHandoffUnsupported
	}
	return fmt.Errorf("delete handoff note: HTTP %d", status)
}

// validNoteVersion reports whether v can be sent as one strong entity tag:
// printable ASCII without spaces, '"' and '\'.
func validNoteVersion(v string) bool {
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; c <= ' ' || c > '~' || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

func (c *HandoffClient) do(ctx context.Context, method string, payload []byte, ifMatch string) (int, []byte, error) {
	for attempt := 1; ; attempt++ {
		status, body, err := c.once(ctx, method, payload, ifMatch)
		retryable := err != nil || (status >= 500 && status != http.StatusNotImplemented)
		if !retryable || attempt == handoffAttempts || ctx.Err() != nil {
			return status, body, err
		}
		select {
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		case <-time.After(c.interval):
		}
	}
}

func (c *HandoffClient) once(ctx context.Context, method string, payload []byte, ifMatch string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil && terminalStatus(method, resp.StatusCode) {
		// The status alone is the answer: a cut-off body must not turn a
		// final refusal (409, 412, ...) or a committed write (2xx PUT) into
		// a retry that sends again.
		return resp.StatusCode, nil, nil
	}
	return resp.StatusCode, body, err
}

// terminalStatus reports whether status answers method without its body:
// every non-2xx status below 500 (redirects included, which are never
// followed), and any 2xx status of a DELETE or PUT: Hive committed it, and a
// repeated PUT could overwrite a note another writer saved since.
func terminalStatus(method string, status int) bool {
	switch {
	case status >= 200 && status < 300:
		return method != http.MethodGet
	case status >= 500:
		return status == http.StatusNotImplemented
	}
	return status >= 100
}
