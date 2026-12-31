// SPDX-License-Identifier: Apache-2.0

// Package sharkfinwatch brings Sharkfin messages to the sessions of a
// sharedhost.Host over one WebSocket per agent. It starts no process, unlike
// the watch loop of a standalone runner (package watch).
//
// A message is delivered at least once: the resume cursor only moves past it
// after the Host stored it. Reactions are not requested and wake nobody.
package sharkfinwatch

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/Work-Fort/Adjutant/native/internal/sharedhost"
	"github.com/Work-Fort/Adjutant/native/internal/watch"
)

const (
	defaultRetryDelay    = time.Second
	defaultMaxRetryDelay = 30 * time.Second

	dialTimeout = 30 * time.Second
	// pingInterval is how often either side checks that the other is there.
	pingInterval = time.Minute
	pingTimeout  = 30 * time.Second
	// healthyAfter is how long a connection lasts to count as a success even
	// if no message came.
	healthyAfter = time.Minute
	// maxFrameBytes is far above any message: one that is refused would come
	// again with every reconnect.
	maxFrameBytes = 16 << 20
)

// ErrClosed is returned for a Watcher that is closing.
var ErrClosed = errors.New("sharkfin watch: closed")

// Deliverer stores an event durably for the agent of key: a *sharedhost.Host.
type Deliverer interface {
	Deliver(ctx context.Context, key sharedhost.SessionKey, event sharedhost.Event) error
}

// Options configures a Watcher.
type Options struct {
	// Cursors is required. It holds the last delivered message ID per agent.
	Cursors sharedhost.CursorStore
	// RetryDelay is the wait after a first failed connection; it doubles with
	// each further one up to MaxRetryDelay (defaults 1 and 30 seconds).
	RetryDelay, MaxRetryDelay time.Duration
	// Logf receives connection problems. Lines never hold message content or
	// credentials.
	Logf func(string, ...any)
}

// Subscription is how one agent reaches Sharkfin.
type Subscription struct {
	Key sharedhost.SessionKey
	// URL is Sharkfin's base URL (http or https).
	URL string
	// TLS has the client certificate and roots for mTLS. Nil: Go's defaults.
	TLS *tls.Config
	// Token returns the agent's bearer token for each connection, so that a
	// renewed one is picked up. Nil: no token.
	Token func(context.Context) (string, error)
}

// Watcher holds the connections of all agents. It is safe for concurrent use.
type Watcher struct {
	opts   Options
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu        sync.Mutex
	closed    bool
	watched   map[sharedhost.SessionKey]bool
	connected int
}

// New returns a Watcher without subscriptions. Its Stats fit
// sharedhost.Options.WatcherStats. Close it before the Host.
func New(opts Options) (*Watcher, error) {
	if opts.Cursors == nil {
		return nil, errors.New("sharkfin watch: Cursors is required")
	}
	if opts.RetryDelay <= 0 {
		opts.RetryDelay = defaultRetryDelay
	}
	if opts.MaxRetryDelay <= 0 {
		opts.MaxRetryDelay = defaultMaxRetryDelay
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Watcher{opts: opts, ctx: ctx, cancel: cancel, watched: map[sharedhost.SessionKey]bool{}}, nil
}

// Watch delivers the messages of sub to the Host until ctx is done or the
// Watcher is closed, reconnecting as needed. It returns at once; an agent can
// have only one subscription at a time.
//
// An agent without a stored cursor starts with new messages. Until its first
// one there is nothing to resume from, so messages posted while such a
// connection is down are missed.
func (w *Watcher) Watch(ctx context.Context, to Deliverer, sub Subscription) error {
	if sub.Key.FortID == "" || sub.Key.AgentID == "" {
		return errors.New("sharkfin watch: the Fort ID and the agent ID are required")
	}
	u, err := url.Parse(sub.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("sharkfin watch: invalid URL")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if sub.TLS != nil {
		transport.TLSClientConfig = sub.TLS.Clone()
	}
	s := &subscription{
		w: w, to: to, key: sub.Key, token: sub.Token,
		endpoint: u.JoinPath("notifications", "subscribe"),
		client: &http.Client{
			Transport: transport,
			// The token is for this host only.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return ErrClosed
	}
	if w.watched[sub.Key] {
		return fmt.Errorf("sharkfin watch: %s is watched already", sub.Key)
	}
	w.watched[sub.Key] = true
	w.wg.Go(func() {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(w.ctx, cancel)()
		s.run(ctx)
		transport.CloseIdleConnections()
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.watched, sub.Key)
	})
	return nil
}

// Stats returns the number of watcher processes, always 0, and of open
// connections.
func (w *Watcher) Stats() (processes, connections int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return 0, w.connected
}

func (w *Watcher) countConnection(n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.connected += n
}

// Close ends all subscriptions and waits until their connections are closed.
func (w *Watcher) Close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.cancel()
	w.wg.Wait()
}

// subscription belongs to its goroutine (run).
type subscription struct {
	w        *Watcher
	to       Deliverer
	key      sharedhost.SessionKey
	token    func(context.Context) (string, error)
	endpoint *url.URL
	client   *http.Client

	loaded    bool // cursor was read from the store
	cursor    int64
	hasCursor bool
	delivered bool // a message, since the last failure
}

func (s *subscription) logf(format string, args ...any) {
	s.w.opts.Logf("sharkfin watch: %s: "+format, append([]any{s.key}, args...)...)
}

func (s *subscription) run(ctx context.Context) {
	delay := s.w.opts.RetryDelay
	for {
		start := time.Now()
		s.delivered = false
		err := s.connect(ctx)
		if ctx.Err() != nil {
			return
		}
		if s.delivered || time.Since(start) >= healthyAfter {
			delay = s.w.opts.RetryDelay
		}
		// Spread, so that the agents of a host don't all come back at once.
		wait := delay/2 + rand.N(delay/2+1)
		s.logf("disconnected (retrying in %s): %v", wait, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		delay = min(delay*2, s.w.opts.MaxRetryDelay)
	}
}

// connect reads one connection until it fails, which it always does.
func (s *subscription) connect(ctx context.Context) error {
	if !s.loaded {
		// Not without it: starting anew would lose what came meanwhile.
		id, ok, err := s.w.opts.Cursors.Load(ctx, s.key)
		if err != nil {
			return err
		}
		s.cursor, s.hasCursor, s.loaded = id, ok, true
	}
	conn, err := s.dial(ctx)
	if err != nil {
		return err
	}
	s.w.countConnection(1)
	defer s.w.countConnection(-1)
	defer conn.CloseNow()
	conn.SetReadLimit(maxFrameBytes)

	readCtx, cancel := context.WithCancelCause(ctx)
	var pinger sync.WaitGroup
	defer pinger.Wait()
	defer cancel(nil)
	pinger.Go(func() { ping(readCtx, conn, cancel) })
	for {
		kind, frame, err := conn.Read(readCtx)
		if err != nil {
			if cause := context.Cause(readCtx); cause != nil {
				return cause
			}
			return err
		}
		if kind != websocket.MessageText {
			continue
		}
		if err := s.handle(ctx, frame); err != nil {
			return err
		}
	}
}

func (s *subscription) dial(ctx context.Context) (*websocket.Conn, error) {
	target := *s.endpoint
	q := url.Values{
		"full_body":     {"true"}, // otherwise long messages are cut
		"ping_interval": {pingInterval.String()},
	}
	if s.hasCursor {
		q.Set("since", strconv.FormatInt(s.cursor, 10))
	}
	target.RawQuery = q.Encode()

	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	header := http.Header{}
	if s.token != nil {
		token, err := s.token(ctx)
		if err != nil {
			return nil, fmt.Errorf("credentials: %w", err)
		}
		header.Set("Authorization", "Bearer "+token)
	}
	conn, resp, err := websocket.Dial(ctx, target.String(), &websocket.DialOptions{HTTPClient: s.client, HTTPHeader: header})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			return nil, fmt.Errorf("sharkfin answered %d", resp.StatusCode)
		}
		// Drop the URL, so that host names stay out of the log.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("connect: %w", err)
	}
	return conn, nil
}

// ping ends the connection through cancel when the other side is gone.
func ping(ctx context.Context, conn *websocket.Conn, cancel context.CancelCauseFunc) {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		pingCtx, end := context.WithTimeout(ctx, pingTimeout)
		err := conn.Ping(pingCtx)
		end()
		if err != nil {
			cancel(fmt.Errorf("no answer to a ping: %w", err))
			return
		}
	}
}

// handle delivers the message in frame, if it is one. With an error it was not
// stored, and has to be read again from the cursor.
func (s *subscription) handle(ctx context.Context, frame []byte) error {
	m, line, ok := watch.ReadFrame(frame)
	if !ok {
		return nil
	}
	sentAt, err := time.Parse(time.RFC3339Nano, m.SentAt)
	if err != nil {
		sentAt = time.Now().UTC()
	}
	event := sharedhost.Event{ID: "sharkfin:" + strconv.FormatInt(m.ID, 10), Body: line, CreatedAt: sentAt}
	if err := s.to.Deliver(ctx, s.key, event); err != nil {
		return fmt.Errorf("deliver message %d: %w", m.ID, err)
	}
	s.delivered = true
	// Messages posted at the same time can arrive out of order: the lower ID
	// is delivered too, but must not move the cursor back.
	if s.hasCursor && m.ID <= s.cursor {
		return nil
	}
	s.cursor, s.hasCursor = m.ID, true
	if err := s.w.opts.Cursors.Save(ctx, s.key, m.ID); err != nil && ctx.Err() == nil {
		// This process goes on from memory; only a restart delivers it again.
		s.logf("saving the cursor failed: %v", err)
	}
	return nil
}
