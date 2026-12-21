// SPDX-License-Identifier: Apache-2.0

package flowclient

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	a "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	f "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
)

// WorkerTrace is the only runner entry point. Synthetic v1 has no issuer:
// neither config, worker credentials nor an attempt ID can enable it.
func WorkerTrace(ctx context.Context, item string, secret func(string) bool) *Trace {
	return NewTrace(ctx, item, os.Getenv("ADJUTANT_WORKER_TRACE_JSON"), "", secret, func() (*Client, error) { return NewFromEnv(os.Getenv) })
}

const traceBudget = 32 << 20

var traceID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

// NewTrace requires an explicit, separate capability. Only synthetic tests
// provide one; never look for one in the environment or filesystem.
func NewTrace(ctx context.Context, item, raw, capability string, secret func(string) bool, client func() (*Client, error)) *Trace {
	var cfg a.WorkerTraceConfig
	if capability == "" || secret == nil || !traceID.MatchString(item) || len(raw) > 4096 || protojson.Unmarshal([]byte(raw), &cfg) != nil || !cfg.Enabled || !traceID.MatchString(cfg.AttemptId) || cfg.MaxBytes < 0 || strings.Contains(cfg.AttemptId, capability) || secret(cfg.AttemptId) {
		return nil
	}
	c, err := client()
	if err != nil {
		return nil
	}
	if cfg.MaxBytes == 0 {
		cfg.MaxBytes = traceBudget
	}
	ctx, cancel := context.WithCancel(ctx)
	t := &Trace{
		queue: make(chan packet, 16), done: make(chan struct{}), ctx: ctx, cancel: cancel,
		client: c, item: item, attempt: cfg.AttemptId, capability: capability,
		secret: secret, left: min(cfg.MaxBytes, traceBudget),
	}
	go t.send()
	return t
}

type packet struct {
	body    []byte
	seq     int64
	barrier chan struct{}
}

// Trace queues only encoded sanitized single-event batches. The sole sender
// requires an exact ack before advancing. No I/O on the ACP reader goroutine.
type Trace struct {
	mu                          sync.Mutex
	queue                       chan packet
	done                        chan struct{}
	ctx                         context.Context
	cancel                      context.CancelFunc
	client                      *Client
	item, attempt, capability   string
	secret                      func(string) bool
	left, seq                   int64
	pending                     string
	hideResult, stopped, closed bool
	truncated                   bool
}

func (t *Trace) emit(e *a.WorkerTraceEvent) {
	if t.stopped {
		return
	}
	e.Version, e.AttemptId, e.Seq = 1, t.attempt, t.seq+1
	b, err := wire.Marshal(e)
	if err != nil || len(b) > 64<<10 || int64(len(b)) > t.left || bytes.Contains(b, []byte(t.capability)) {
		t.stopped = true
		return
	}
	body, err := wire.Marshal(&f.AppendWorkerTraceRequest{AttemptId: t.attempt, Events: []*a.WorkerTraceEvent{e}})
	if err != nil || len(body) > 1<<20 {
		t.stopped = true
		return
	}
	select {
	case t.queue <- packet{body: body, seq: e.Seq}:
	case <-t.done:
		t.stopped = true
		return
	default:
		t.stopped = true
		return
	}
	t.left -= int64(len(b))
	t.seq = e.Seq
}

func (t *Trace) send() {
	defer close(t.done)
	defer t.cancel()
	for {
		select {
		case <-t.ctx.Done():
			return
		case p, ok := <-t.queue:
			if !ok {
				return
			}
			if p.barrier != nil {
				close(p.barrier)
				continue
			}
			if !t.append(p.body, p.seq) {
				return
			}
		}
	}
}

// Flush waits only up to the hand-in deadline, even after queue overflow.
func (t *Trace) Flush() {
	if t == nil {
		return
	}
	timer := time.NewTimer(600 * time.Millisecond)
	defer timer.Stop()
	barrier := make(chan struct{})
	t.mu.Lock()
	if !t.closed {
		select {
		case t.queue <- packet{barrier: barrier}:
		case <-t.done:
			t.mu.Unlock()
			return
		case <-timer.C:
			t.mu.Unlock()
			return
		}
	}
	t.mu.Unlock()
	select {
	case <-barrier:
	case <-t.done:
	case <-timer.C:
	}
}

func (t *Trace) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.stopped = true
	if !t.closed {
		t.closed = true
		close(t.queue)
	}
	t.mu.Unlock()
	select {
	case <-t.done:
	case <-time.After(600 * time.Millisecond):
		t.cancel()
	}
}

func (t *Trace) append(body []byte, seq int64) bool {
	ctx, cancel := context.WithTimeout(t.ctx, 500*time.Millisecond)
	defer cancel()
	h := *t.client.http
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for range 2 {
		req, err := t.client.newRequest(ctx, http.MethodPost, "/v1/items/"+t.item+"/traces", nil, body)
		if err != nil {
			return false
		}
		req.Header.Set("X-Flow-Trace-Capability", t.capability)
		resp, err := h.Do(req)
		if err != nil {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 8193))
		resp.Body.Close()
		if resp.StatusCode >= 500 || resp.StatusCode == 429 {
			continue
		}
		if err != nil || len(data) > 8192 {
			return false
		}
		var ack f.AppendWorkerTraceResponse
		switch resp.StatusCode {
		case 200:
			return protojson.Unmarshal(data, &ack) == nil && ack.AcceptedThroughSeq == seq
		case 413:
			_ = protojson.Unmarshal(data, &ack)
		case 409:
			_ = protojson.Unmarshal(data, &f.WorkerTraceAppendError{})
		}
		return false
	}
	return false
}

// Never copy arbitrary argument objects (including nested Structs), session
// identifiers, images or file contents. Only single-command check/edit calls
// can release output. Drop entire suspect fields, not just matched spans.
var unsafeTrace = regexp.MustCompile(`(?i)secret|token|password|passwd|credential|bearer|authorization|cookie|private.key|api.key|\.env|\.ssh|\.config|/proc/|-----BEGIN|(?:^|\n)[A-Z_][A-Z_0-9]+=|\[truncated|bytes dropped`)
var traceCommand = regexp.MustCompile(`^(?:(?:go test|go vet|mise run|cargo test|pytest|npm test)(?: [a-zA-Z0-9_./:=+-]+)*|sed -i 's/[a-zA-Z0-9+* -]+/[a-zA-Z0-9+* -]+/' [a-zA-Z0-9_./-]+\.go)$`)

func (t *Trace) clean(s string, drop bool) (string, *a.WorkerTraceMarkers) {
	m := &a.WorkerTraceMarkers{}
	if len(s) > 10<<10 {
		t.truncated = true
		m.Truncated = true
		m.OriginalBytes = int64(len(s))
		drop = true
	}
	if drop || !utf8.ValidString(s) || unsafeTrace.MatchString(s) || strings.Contains(s, t.capability) || t.secret(s) {
		m.Redacted = true
		return "[REDACTED]", m
	}
	return s, nil
}

// Metadata is optional. Reject paths, endpoints, account labels and anything
// the worker's secret filter recognizes rather than copying profile fields.
var traceLabel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.+-]{0,95}$`)

func (t *Trace) label(value string) string {
	if !traceLabel.MatchString(value) {
		return ""
	}
	if _, markers := t.clean(value, false); markers != nil {
		return ""
	}
	return value
}

func (t *Trace) Start(runner, provider, model, task string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seq != 0 || task == "" || (runner != "acp" && runner != "native") {
		t.stopped = true
		return
	}
	text, m := t.clean(task, false)
	t.emit(&a.WorkerTraceEvent{Body: &a.WorkerTraceEvent_Start{Start: &a.WorkerTraceStart{Runner: runner, Provider: t.label(provider), Model: t.label(model), Task: text, TaskMarkers: m}}})
}

func (t *Trace) Call(name string, input []byte) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seq == 0 || t.pending != "" || name == "" {
		t.stopped = true
		return
	}
	if t.stopped {
		return
	}
	t.pending = "call_" + strconv.FormatInt(t.seq+1, 10)
	c := &a.WorkerTraceToolCall{CallId: t.pending, Name: name}
	var args structpb.Struct
	t.hideResult = true
	switch name {
	case "bash", "Bash", "run_command", "PowerShell":
		if len(input) <= 16<<10 && protojson.Unmarshal(input, &args) == nil && len(args.Fields) == 1 {
			for k, v := range args.Fields {
				s := v.GetStringValue()
				if (k == "command" || k == "CommandLine") && traceCommand.MatchString(s) {
					if _, m := t.clean(s, false); m == nil {
						c.Arguments = &args
						t.hideResult = false
					}
				}
			}
		}
	case "view_image", "record_summary": // metadata only
	default:
		c.Name = "[REDACTED]"
	}
	if t.hideResult {
		c.Markers = &a.WorkerTraceMarkers{Redacted: true}
		if len(input) > 16<<10 {
			c.Markers.Truncated = true
			c.Markers.OriginalBytes = int64(len(input))
			t.truncated = true
		}
	}
	t.emit(&a.WorkerTraceEvent{Body: &a.WorkerTraceEvent_ToolCall{ToolCall: c}})
}

func (t *Trace) Result(output string, failed bool, exit *int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pending == "" {
		t.stopped = true
		return
	}
	if t.stopped {
		return
	}
	text, m := t.clean(output, t.hideResult && output != "")
	r := &a.WorkerTraceToolResult{CallId: t.pending, Text: text, Error: failed, Markers: m}
	if exit != nil && *exit >= 0 && *exit <= 255 {
		code := int32(*exit)
		r.ExitCode = &code
		r.Error = r.Error || code != 0
	}
	t.emit(&a.WorkerTraceEvent{Body: &a.WorkerTraceEvent_ToolResult{ToolResult: r}})
	t.pending = ""
}

// Finish is only called after observing a normal turn and a changed Flow
// step. Cancellation, missing fields and outstanding calls leave no end.
func (t *Trace) Finish(answer string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped || t.seq == 0 || t.pending != "" {
		t.stopped = true
		return
	}
	if answer != "" {
		text, m := t.clean(answer, false)
		t.emit(&a.WorkerTraceEvent{Body: &a.WorkerTraceEvent_FinalAnswer{FinalAnswer: &a.WorkerTraceFinalAnswer{Text: text, Markers: m}}})
	}
	end := &a.WorkerTraceEnd{Status: a.WorkerTraceEndStatus_WORKER_TRACE_END_STATUS_COMPLETE}
	if t.truncated {
		end.Status = a.WorkerTraceEndStatus_WORKER_TRACE_END_STATUS_PARTIAL
		end.Reason = "truncated"
	}
	t.emit(&a.WorkerTraceEvent{Body: &a.WorkerTraceEvent_End{End: end}})
	t.stopped = true
}

func (t *Trace) Stop() {
	if t != nil {
		t.mu.Lock()
		t.stopped = true
		t.mu.Unlock()
	}
}
