// SPDX-License-Identifier: Apache-2.0

// Package webhook emits the runner's workfort.adjutant.v1 events
// (turn.finished, agent.state_changed) as Standard Webhooks to the sinks in
// ADJUTANT_WEBHOOK_URLS.
//
// Delivery is strictly fail-open and bounded: events are queued without
// blocking (a full queue drops the event with a warning), every request is
// bounded by the configured timeout, and Close flushes the queue within the
// caller's deadline. A failing sink never fails or delays a turn, a drain
// transition or the runner's start.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"
)

// DefaultQueueSize is how many events may wait for delivery.
const DefaultQueueSize = 256

// maxResponseBytes is how much of a sink's response body is read (and dropped).
const maxResponseBytes = 64 << 10

// Source is the EventMeta.source of every event.
const Source = "adjutant"

// Options configures an Emitter.
type Options struct {
	Config Config
	// Client sends the requests; nil uses NewHTTPClient(nil).
	Client *http.Client
	// Labels are added to every event that does not set the same label.
	Labels map[string]string
	// Logf receives one line per failed delivery or dropped event.
	Logf func(string, ...any)
	// Redact turns a delivery error into a short line without secrets;
	// nil uses err.Error().
	Redact func(error) string
	// QueueSize is the delivery queue length; <= 0 uses DefaultQueueSize.
	QueueSize int
	// Now is the clock (tests); nil uses time.Now.
	Now func() time.Time
}

// Emitter delivers events. A nil *Emitter is valid and does nothing.
type Emitter struct {
	cfg    Config
	client *http.Client
	labels map[string]string
	logf   func(string, ...any)
	redact func(error) string
	now    func() time.Time

	mu     sync.RWMutex
	closed bool
	queue  chan delivery
	full   atomic.Bool // a drop was logged and the queue had no room since

	ctx    context.Context // ends when Close gives up on the queue
	cancel context.CancelFunc
	done   chan struct{}
}

type delivery struct {
	event string
	id    string
	ts    time.Time
	body  []byte
}

// New returns an Emitter, or nil when opts.Config has no sink.
func New(opts Options) *Emitter {
	if !opts.Config.Enabled() {
		return nil
	}
	if opts.Config.Timeout <= 0 {
		opts.Config.Timeout = DefaultTimeout
	}
	if opts.Client == nil {
		opts.Client = NewHTTPClient(nil)
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.Redact == nil {
		opts.Redact = func(err error) string { return err.Error() }
	}
	if opts.QueueSize <= 0 {
		opts.QueueSize = DefaultQueueSize
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &Emitter{
		cfg:    opts.Config,
		client: opts.Client,
		labels: opts.Labels,
		logf:   opts.Logf,
		redact: opts.Redact,
		now:    opts.Now,
		queue:  make(chan delivery, opts.QueueSize),
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go e.run()
	return e
}

// NewHTTPClient returns the client used for deliveries. tlsCfg (from the
// runner's config.BuildTLSConfig) adds a CA bundle and an mTLS client
// certificate; without one the system roots apply, which include
// ADJUTANT_EXTRA_CA_FILE through SSL_CERT_FILE. Redirects are not followed.
func NewHTTPClient(tlsCfg *tls.Config) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if tlsCfg != nil {
		tr.TLSClientConfig = tlsCfg
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Wants reports whether event would be sent.
func (e *Emitter) Wants(event string) bool {
	return e != nil && e.cfg.Wants(event)
}

// Close stops accepting events and delivers the queued ones until ctx ends,
// when the remaining requests are abandoned. It is idempotent.
func (e *Emitter) Close(ctx context.Context) {
	if e == nil {
		return
	}
	e.mu.Lock()
	if !e.closed {
		e.closed = true
		close(e.queue)
	}
	e.mu.Unlock()
	select {
	case <-e.done:
	case <-ctx.Done():
		e.cancel()
		<-e.done
	}
	e.cancel()
}

// NewEventID returns a new Standard Webhooks message ID.
func NewEventID() string { return "msg_" + rand.Text() }

// emit encodes payload and queues it without blocking.
func (e *Emitter) emit(event, id string, ts time.Time, payload proto.Message) {
	body, err := wire.MarshalStandardWebhook(event, ts, payload)
	if err != nil {
		e.logf("webhook %s not sent: encode: %v", event, err)
		return
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		e.logf("webhook %s not sent: the emitter is closed", event)
		return
	}
	select {
	case e.queue <- delivery{event: event, id: id, ts: ts, body: body}:
		e.full.Store(false)
	default:
		if !e.full.Swap(true) {
			e.logf("webhook %s dropped: the delivery queue is full (further drops are not logged until it has room)", event)
		}
	}
}

func (e *Emitter) run() {
	defer close(e.done)
	for d := range e.queue {
		e.deliver(d)
	}
}

// deliver sends d to every sink at once and waits for all of them.
func (e *Emitter) deliver(d delivery) {
	var wg sync.WaitGroup
	for i, u := range e.cfg.URLs {
		wg.Go(func() {
			if err := e.post(u, d); err != nil {
				e.logf("webhook %s (%s) to sink %d failed (continuing): %s", d.event, d.id, i+1, e.redact(err))
			}
		})
	}
	wg.Wait()
}

func (e *Emitter) post(target string, d delivery) error {
	if e.ctx.Err() != nil {
		return errors.New("abandoned at shutdown")
	}
	ctx, cancel := context.WithTimeout(e.ctx, e.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(d.body))
	if err != nil {
		return errors.New("invalid request")
	}
	SetHeaders(req.Header, e.cfg.Key, d.id, d.ts, d.body)
	resp, err := e.client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) { // drop the URL, which may carry a token
			err = uerr.Err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("timed out after %s", e.cfg.Timeout)
		}
		return withoutAddress(err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// withoutAddress drops the sink's host name and address from a network error.
func withoutAddress(err error) error {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return errors.New("host name lookup failed")
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		return fmt.Errorf("%s: %w", opErr.Op, opErr.Err)
	}
	return err
}

// SetHeaders sets the Standard Webhooks headers of a delivery of body. Without
// a key there is no webhook-signature header.
func SetHeaders(h http.Header, key []byte, id string, ts time.Time, body []byte) {
	h.Set("Content-Type", "application/json")
	h.Set("User-Agent", "adjutant-webhook")
	h.Set(wire.HeaderWebhookID, id)
	h.Set(wire.HeaderWebhookTimestamp, strconv.FormatInt(ts.Unix(), 10))
	if len(key) > 0 {
		h.Set(wire.HeaderWebhookSignature, Sign(key, id, ts, body))
	}
}

// Sign returns the Standard Webhooks signature "v1,<base64 HMAC-SHA256>" of
// "<id>.<unix seconds>.<body>".
func Sign(key []byte, id string, ts time.Time, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + strconv.FormatInt(ts.Unix(), 10) + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
