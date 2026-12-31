// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/protoread"
)

const (
	pauseWatchPath = "/v1/agents/me/pause/watch"
	// pausePollTimeout bounds one long poll, so that a dead connection is
	// noticed. Hive answers earlier when its own wait ends.
	pausePollTimeout = 90 * time.Second
	// pauseMinPoll is the least time between two polls without news, in case
	// Hive answers them at once.
	pauseMinPoll    = time.Second
	pauseMinBackoff = time.Second
	pauseMaxBackoff = 30 * time.Second
	maxPauseBytes   = 64 << 10
)

// errPauseUnsupported means that this Hive has no agent pauses.
var errPauseUnsupported = errors.New("this Hive has no agent pauses")

// PauseWatcherOptions set up a PauseWatcher.
type PauseWatcherOptions struct {
	BaseURL, Token string
	TLS            config.TLSConfig
	// Revision is the newest revision that the runner knows. Required.
	Revision func() uint64
	// Deliver takes each newer state, one at a time and in order. Required.
	Deliver func(context.Context, *hivev1.AgentPauseState)
	Logf    func(string, ...any)
	// MinBackoff, MaxBackoff and MinPoll override the waits after an error and
	// between polls without news (tests).
	MinBackoff, MaxBackoff, MinPoll time.Duration
}

// PauseWatcher follows the pause state of the runner's own agent with
// GET /v1/agents/me/pause/watch. It needs only Hive, not Flow.
type PauseWatcher struct {
	opts PauseWatcherOptions
	http *http.Client
}

// NewPauseWatcher returns a watcher with the same token and TLS settings as
// FetchProvisioning.
func NewPauseWatcher(opts PauseWatcherOptions) (*PauseWatcher, error) {
	if opts.BaseURL == "" || opts.Revision == nil || opts.Deliver == nil {
		return nil, errors.New("hive pause watch: BaseURL, Revision and Deliver are required")
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.MinBackoff <= 0 {
		opts.MinBackoff = pauseMinBackoff
	}
	if opts.MaxBackoff < opts.MinBackoff {
		opts.MaxBackoff = max(pauseMaxBackoff, opts.MinBackoff)
	}
	if opts.MinPoll <= 0 {
		opts.MinPoll = pauseMinPoll
	}
	client, err := newHTTPClient(opts.TLS)
	if err != nil {
		return nil, err
	}
	client.Timeout = pausePollTimeout
	// Never follow a redirect: the credential stays with Hive.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &PauseWatcher{opts: opts, http: client}, nil
}

// Run follows the state until ctx ends. An error never changes the state that
// the runner has: a paused runner stays paused while Hive is away.
func (w *PauseWatcher) Run(ctx context.Context) {
	backoff, logged := time.Duration(0), ""
	for ctx.Err() == nil {
		started, after := time.Now(), w.opts.Revision()
		st, err := w.poll(ctx, after)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			backoff = min(max(2*backoff, w.opts.MinBackoff), w.opts.MaxBackoff)
			if msg := err.Error(); msg != logged {
				logged = msg
				w.opts.Logf("hive pause watch: %s; retrying every %s at most", msg, w.opts.MaxBackoff)
			}
			// Up to half of it more, so that not all agents of a Fort come back
			// at the same moment.
			sleep(ctx, backoff+rand.N(backoff/2+1))
			continue
		case logged != "":
			logged = ""
			w.opts.Logf("hive pause watch: following again")
		}
		backoff = 0
		if st.GetRevision() > after {
			w.opts.Deliver(ctx, st)
			if w.opts.Revision() > after {
				continue
			}
		}
		sleep(ctx, w.opts.MinPoll-time.Since(started))
	}
}

// poll sends one long poll. It returns nil without an error when the wait ended
// without news.
func (w *PauseWatcher) poll(ctx context.Context, after uint64) (*hivev1.AgentPauseState, error) {
	endpoint := strings.TrimRight(w.opts.BaseURL, "/") + pauseWatchPath + "?after_revision=" + strconv.FormatUint(after, 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("invalid HIVE_URL")
	}
	req.Header.Set("Accept", "application/json")
	if w.opts.Token != "" {
		req.Header.Set("Authorization", "Bearer "+w.opts.Token)
	}
	resp, err := w.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			if ue.Timeout() && ctx.Err() == nil {
				return nil, nil
			}
			err = ue.Err // without the URL: host names stay out of the log
		}
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNoContent, http.StatusNotModified, http.StatusRequestTimeout:
		return nil, nil
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return nil, errPauseUnsupported
	default:
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPauseBytes+1))
	if err != nil {
		return nil, errors.New("the answer was cut off")
	}
	if len(body) > maxPauseBytes {
		return nil, errors.New("the answer is too large")
	}
	return decodePause(body)
}

// decodePause reads a workfort.hive.v1.AgentPauseState. Fields for people may be
// odd, and so may the mode of a pause (a newer Hive can have more of them), but
// not what decides whether the agent runs.
func decodePause(body []byte) (*hivev1.AgentPauseState, error) {
	st := &hivev1.AgentPauseState{}
	dropped, err := protoread.Decode(body, st)
	if err != nil {
		return nil, fmt.Errorf("invalid answer: %w", err)
	}
	for _, field := range []string{"paused", "revision", "last_stop_revision"} {
		if slices.Contains(dropped, field) {
			return nil, fmt.Errorf("invalid answer: %s", field)
		}
	}
	return st, checkPause(st)
}

// checkPause refuses a state that has a mode although it is not paused: it lost
// its paused field, and must not be taken for a running one.
func checkPause(st *hivev1.AgentPauseState) error {
	if !st.GetPaused() && st.GetMode() != hivev1.AgentPauseMode_AGENT_PAUSE_MODE_UNSPECIFIED {
		return errors.New("invalid pause state: a mode without a pause")
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
