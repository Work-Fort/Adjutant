// SPDX-License-Identifier: Apache-2.0

// Package nexusexec runs commands in a VM over Nexus's binary exec stream
// (Work-Fort/Proto workfort.nexus.v1, vm_api.proto "Exec stream"), and keeps
// the short-lived exec token of a worker's tool VM that Flow hands out.
//
// The runner and its tools live in different VMs then, so nothing of the runner
// may cross over: a command gets only the environment it is given, and
// variables that look like credentials are refused.
package nexusexec

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Adjutant/native/internal/hold"
)

const (
	// dialTimeout bounds connecting, up to the WebSocket upgrade.
	dialTimeout = 30 * time.Second
	// cancelWriteTimeout is how long a cancel waits behind a blocked stdin
	// write. After it the connection is cut, which kills the command too.
	cancelWriteTimeout = time.Second
	// cancelGrace is how long Nexus has to answer a cancel. Less than
	// hold.DefaultDeadline, so that a hold sees the stream end.
	cancelGrace = 3 * time.Second
	// closeGrace is how long Nexus has to close the stream after its terminal
	// message.
	closeGrace = time.Second
	// maxMessageBytes bounds one message from Nexus (its default is 4 MiB).
	maxMessageBytes = 64 << 20
)

// Options set up a Client.
type Options struct {
	// TLS has the roots to verify the node with (TLSConfigFromEnv). Client
	// certificates in it are not used: the node is named by an answer of Flow,
	// and the exec token is the only credential it gets. Nil: the system roots.
	TLS *tls.Config
	// Gate refuses new commands and cancels the running ones on a hold or an
	// emergency stop. May be nil.
	Gate *hold.Gate
}

// Client runs commands over exec streams, one connection each.
type Client struct {
	http  *http.Client
	gate  *hold.Gate
	grace time.Duration // cancelGrace
}

// New returns a Client.
func New(opts Options) *Client {
	conf := &tls.Config{MinVersion: tls.VersionTLS13}
	if opts.TLS != nil {
		conf = opts.TLS.Clone()
		conf.Certificates, conf.GetClientCertificate = nil, nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = conf
	return &Client{
		http: &http.Client{
			Transport: transport,
			// The token is for this node only.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		gate:  opts.Gate,
		grace: cancelGrace,
	}
}

// TLSConfigFromEnv trusts the system roots and the CA in NEXUS_CA_CERT, else
// ADJUTANT_TLS_CA. It never has the runner's client certificate.
func TLSConfigFromEnv(getenv func(string) string) (*tls.Config, error) {
	conf := &tls.Config{MinVersion: tls.VersionTLS13}
	file := strings.TrimSpace(getenv("NEXUS_CA_CERT"))
	if file == "" {
		file = strings.TrimSpace(getenv("ADJUTANT_TLS_CA"))
	}
	if file == "" {
		return conf, nil
	}
	pem, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("nexus exec: read CA: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("nexus exec: no certificates in CA file %s", file)
	}
	conf.RootCAs = pool
	return conf, nil
}

// Endpoint is a VM and the exec token for it. Printing one in any format never
// shows the token.
type Endpoint struct {
	VMID      string
	Node      string // base URL of the VM's Nexus node
	ExpiresAt time.Time
	// token is a pointer because fmt does not follow one below the top level.
	token *string
}

// NewEndpoint returns the Endpoint of a VM.
func NewEndpoint(vmID, node, execToken string, expiresAt time.Time) Endpoint {
	return Endpoint{VMID: vmID, Node: node, ExpiresAt: expiresAt, token: &execToken}
}

func (e Endpoint) secret() string {
	if e.token == nil {
		return ""
	}
	return *e.token
}

func (e Endpoint) streamURL() (string, error) {
	u, err := url.Parse(e.Node)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("nexus exec: invalid node URL")
	}
	if e.VMID == "" || e.secret() == "" {
		return "", errors.New("nexus exec: the VM ID and the exec token are required")
	}
	return strings.TrimRight(u.String(), "/") + "/v1/vms/" + url.PathEscape(e.VMID) + "/exec/stream", nil
}

// Command is what to run.
type Command struct {
	// Args are the command and its arguments. Required.
	Args []string
	// Dir is the working directory; empty uses the VM's default.
	Dir string
	// Env is set on top of the VM's own environment. Nothing of the runner's is
	// added. A name that looks like a credential or a WorkFort setting fails the
	// call (ErrSecretEnv).
	Env map[string]string
	// TimeoutSec kills the command in the VM. 0: no timeout.
	TimeoutSec int32
	// MaxOutputBytes bounds stdout and stderr together. 0: Nexus's limit.
	MaxOutputBytes int64
	// Stdin is sent until its EOF; nil for none. Run does not wait for a Read
	// that is still blocked when the command ends.
	Stdin io.Reader
	// Stdout and Stderr get the output as it arrives. Nil collects it in the
	// Result.
	Stdout, Stderr io.Writer
}

// Result is what is known of a command, also when Run fails.
type Result struct {
	// Stdout and Stderr are what was collected, possibly only a part.
	Stdout, Stderr []byte
	// Exited is set when Nexus reported the end of the command. The next three
	// are only meaningful then.
	Exited    bool
	ExitCode  int32
	TimedOut  bool
	Truncated bool

	// broken is set when the call was cancelled, or the stream did not end as
	// it has to.
	broken bool
}

// Complete reports whether the output may be used as a whole file or bundle:
// the caller did not cancel, and the command ended with exit code 0, in time
// and with all its output. Run returns a nil error exactly then.
func (r *Result) Complete() bool {
	return r != nil && !r.broken && r.Exited && r.ExitCode == 0 && !r.TimedOut && !r.Truncated
}

var (
	// ErrCancelled is in the error of a call that the caller, a hold or an
	// emergency stop cancelled, whatever Nexus answered.
	ErrCancelled = errors.New("nexus exec: cancelled")
	// ErrNoTerminal is in the error of a stream that ended before Nexus said how
	// the command ended.
	ErrNoTerminal = errors.New("nexus exec: the stream ended without a result")
	// ErrProtocol is in the error of a stream that broke the contract.
	ErrProtocol = errors.New("nexus exec: protocol error")
	// ErrSecretEnv is in the error of a command that would carry a credential.
	ErrSecretEnv = errors.New("nexus exec: refused to send a credential to the VM")
)

// ExitError is a command that ended without a complete result.
type ExitError struct {
	ExitCode  int32
	TimedOut  bool
	Truncated bool
}

func (e *ExitError) Error() string {
	msg := fmt.Sprintf("nexus exec: exit code %d", e.ExitCode)
	if e.TimedOut {
		msg += ", timed out"
	}
	if e.Truncated {
		msg += ", output truncated"
	}
	return msg
}

// StreamError is an ExecStreamError: Nexus rejected the stream, or it failed.
type StreamError struct {
	Code    string // one of the contract's codes; an unknown one is "internal"
	Message string
}

func (e *StreamError) Error() string {
	return strings.TrimSuffix("nexus exec: "+e.Code+": "+e.Message, ": ")
}

// StatusError is a refusal before the upgrade: nothing ran.
type StatusError struct{ Code int }

func (e *StatusError) Error() string {
	return strings.TrimSpace(fmt.Sprintf("nexus exec: refused with %d %s", e.Code, http.StatusText(e.Code)))
}

var streamErrorCodes = []string{
	"invalid_argument", "not_found", "failed_precondition", "input_limit_exceeded",
	"message_too_large", "protocol_error", "internal",
}

// Names (in upper case) of variables that never go to the VM.
var (
	secretEnvPrefixes = []string{"ADJUTANT_", "ALLOT_", "COMBINE_", "FLOW_", "HIVE_", "NEXUS_", "SHARKFIN_", "STARPORT_"}
	secretEnvSuffixes = []string{
		"_API_KEY", "_API_KEY_FILE", "_TOKEN", "_TOKEN_FILE", "_CREDENTIALS_FILE", "_PASSWORD", "_SECRET", "_PRIVATE_KEY",
	}
)

func secretEnv(name string) bool {
	n := strings.ToUpper(strings.TrimSpace(name))
	return slices.ContainsFunc(secretEnvPrefixes, func(p string) bool { return strings.HasPrefix(n, p) }) ||
		// With "_", so that a bare TOKEN or PASSWORD counts too.
		slices.ContainsFunc(secretEnvSuffixes, func(s string) bool { return strings.HasSuffix("_"+n, s) })
}

// startMessage checks cmd and encodes its first message.
func startMessage(cmd Command) ([]byte, error) {
	if len(cmd.Args) == 0 || cmd.Args[0] == "" {
		return nil, errors.New("nexus exec: no command")
	}
	if cmd.TimeoutSec < 0 || cmd.MaxOutputBytes < 0 {
		return nil, errors.New("nexus exec: a limit is negative")
	}
	for name := range cmd.Env {
		if name == "" || strings.ContainsAny(name, "=\x00") {
			return nil, errors.New("nexus exec: invalid environment variable name")
		}
		if secretEnv(name) {
			return nil, fmt.Errorf("%w: environment variable %s", ErrSecretEnv, name)
		}
	}
	msg, err := proto.Marshal(&nexusv1.ExecStreamClientMessage{Payload: &nexusv1.ExecStreamClientMessage_Start{
		Start: &nexusv1.ExecStreamStart{
			Cmd: cmd.Args, Cwd: cmd.Dir, Env: cmd.Env,
			TimeoutSec: cmd.TimeoutSec, MaxOutputBytes: cmd.MaxOutputBytes, StdinEof: cmd.Stdin == nil,
		},
	}})
	if err != nil {
		return nil, fmt.Errorf("nexus exec: encode the command: %w", err)
	}
	return msg, nil
}

// carries reports whether the token is anywhere in cmd.
func carries(cmd Command, token string) bool {
	has := func(s string) bool { return strings.Contains(s, token) }
	if slices.ContainsFunc(cmd.Args, has) || has(cmd.Dir) {
		return true
	}
	for k, v := range cmd.Env {
		if has(k) || has(v) {
			return true
		}
	}
	return false
}

// Run runs cmd in ep's VM and waits for its end. The error is nil only for a
// complete result (Result.Complete); otherwise it is, or wraps, ErrCancelled,
// ErrNoTerminal, ErrProtocol, ErrSecretEnv, *ExitError, *StreamError,
// *StatusError, hold.ErrLatched or the error of connecting or of a reader or
// writer in cmd. The Result is never nil.
//
// When ctx ends, or the Gate cancels, the command is killed with its process
// tree.
func (c *Client) Run(ctx context.Context, ep Endpoint, cmd Command) (*Result, error) {
	start, err := startMessage(cmd)
	if err != nil {
		return &Result{}, err
	}
	ctx, end, err := c.admit(ctx)
	if err != nil {
		return &Result{}, err
	}
	defer end()
	return c.run(ctx, ep, cmd, start)
}

// admit registers a call with the gate: the returned context ends when the gate
// cancels, and the gate then waits until end is called.
func (c *Client) admit(ctx context.Context) (_ context.Context, end func(), err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	remove, err := c.gate.OnCancel("tool VM command", func(limit context.Context) error {
		cancel(hold.ErrInterrupted)
		select {
		case <-done:
			return nil
		case <-limit.Done():
			return limit.Err()
		}
	})
	end = func() {
		cancel(nil)
		close(done)
		remove()
	}
	if err != nil {
		end()
		return nil, nil, fmt.Errorf("nexus exec: %w", err)
	}
	return ctx, end, nil
}

func (c *Client) dial(ctx context.Context, ep Endpoint) (*websocket.Conn, error) {
	target, err := ep.streamURL()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, target, &websocket.DialOptions{
		HTTPClient: c.http,
		HTTPHeader: http.Header{"Authorization": {"Bearer " + ep.secret()}},
	})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			return nil, &StatusError{Code: resp.StatusCode}
		}
		// Drop the URL, so that host names stay out of the log.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("nexus exec: connect: %w", err)
	}
	conn.SetReadLimit(maxMessageBytes)
	return conn, nil
}
