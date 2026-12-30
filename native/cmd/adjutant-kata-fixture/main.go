// SPDX-License-Identifier: Apache-2.0

// Command adjutant-kata-fixture is the workload of Nexus's trusted Kata
// inference fixture (ghcr.io/work-fort/adjutant-kata-fixture). It turns the
// generic NEXUS_VSOCK_HOST_CID / NEXUS_VSOCK_INFERENCE_PORT handoff into one
// adjutant-native --prompt-file run with a clean environment, and proves the
// inference channel in one of three modes:
//
//	allow          one inference turn through adjutant-native (default)
//	off-route      one request to a route no grant allows; must be denied
//	cancel-stream  one streaming request held open until the host cuts it
//
// allow and off-route write a non-secret JSON marker under /out, and only
// after the result was validated. Nexus discards stderr, so every kind of
// failure also has its own exit code.
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/network"
)

// Exit codes.
const (
	exitOK        = 0
	exitRefused   = 2 // flags, environment, prompt or /out refused; nothing was sent
	exitNative    = 3 // adjutant-native failed
	exitResponse  = 4 // adjutant-native replied something else
	exitNotDenied = 5 // no explicit route denial (a transport failure is not one)
	exitStream    = 6 // the stream was not established, or ended by itself
	exitStreamCut = 7 // the established stream was cut: what cancel-stream waits for
	exitMarker    = 8 // the marker could not be written
)

const (
	modeAllow        = "allow"
	modeOffRoute     = "off-route"
	modeCancelStream = "cancel-stream"

	envHostCID = "NEXUS_VSOCK_HOST_CID"
	envPort    = "NEXUS_VSOCK_INFERENCE_PORT"

	// vsockPortAny is VMADDR_PORT_ANY, a wildcard and never an issued port.
	vsockPortAny = 1<<32 - 1
)

// bakedPrompt is the only prompt of allow mode. The image holds the same file
// read-only at fixture.promptFile.
//
//go:embed prompt.txt
var bakedPrompt string

// expectedReply is the one reply bakedPrompt asks for.
const expectedReply = "KATA-FIXTURE-OK"

// failure is an error with its exit code.
type failure struct {
	code int
	err  error
}

func (f *failure) Error() string { return f.err.Error() }
func (f *failure) Unwrap() error { return f.err }

func fail(code int, format string, args ...any) error {
	return &failure{code, fmt.Errorf(format, args...)}
}

// fixture holds the fixed paths and the vsock client; tests replace them.
type fixture struct {
	nativeBin  string
	promptFile string
	outDir     string
	workspace  string
	home       string
	tmpDir     string
	client     func(port uint32) *http.Client
}

func newFixture() fixture {
	return fixture{
		nativeBin:  "/usr/local/bin/adjutant-native",
		promptFile: "/usr/local/share/adjutant-kata-fixture/prompt.txt",
		outDir:     "/out",
		workspace:  "/workspace",
		home:       "/home/agent",
		tmpDir:     "/tmp",
		client:     func(port uint32) *http.Client { return network.VsockClient(port, 0) },
	}
}

// options are the checked command line flags.
type options struct {
	mode            string
	model           string
	harness         string
	maxOutputTokens int
	out             string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	os.Exit(newFixture().main(ctx, os.Args[1:], os.Environ(), os.Stderr))
}

// main runs the fixture and reports the outcome on stderr, without any
// prompt, reply or response body.
func (f fixture) main(ctx context.Context, args, environ []string, stderr io.Writer) int {
	err := f.run(ctx, args, environ)
	if err == nil {
		_, _ = fmt.Fprintln(stderr, "adjutant-kata-fixture: ok")
		return exitOK
	}
	_, _ = fmt.Fprintf(stderr, "adjutant-kata-fixture: %v\n", err)
	var fl *failure
	if errors.As(err, &fl) {
		return fl.code
	}
	return exitRefused
}

func (f fixture) run(ctx context.Context, args, environ []string) error {
	opts, err := parseOptions(args)
	if err != nil {
		return fail(exitRefused, "%w", err)
	}
	port, err := handoffPort(environ)
	if err != nil {
		return fail(exitRefused, "%w", err)
	}
	// Refuse an unusable /out before anything is sent.
	var out *outFile
	if opts.out != "" {
		if out, err = openOut(f.outDir, opts.out); err != nil {
			return fail(exitRefused, "%w", err)
		}
		defer out.Close()
	}
	m := marker{
		Schema: markerSchema, Mode: opts.mode, Result: "pass",
		Harness: opts.harness, Model: opts.model, MaxOutputTokens: opts.maxOutputTokens,
		HostCID: network.VsockHostCID, Port: port,
	}
	switch opts.mode {
	case modeAllow:
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		if err := f.runNative(ctx, opts, port); err != nil {
			return err
		}
		m.Response = "validated"
	case modeOffRoute:
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if err := probeOffRoute(ctx, f.client(port)); err != nil {
			return err
		}
		m.DeniedRoute, m.DeniedStatus = offRoutePath, http.StatusForbidden
	case modeCancelStream:
		return holdStream(ctx, f.client(port), opts)
	}
	if err := out.write(m); err != nil {
		return fail(exitMarker, "%w", err)
	}
	return nil
}

var (
	decimalRE = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)
	modelRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,255}$`)
)

func parseOptions(args []string) (options, error) {
	var o options
	fs := flag.NewFlagSet("adjutant-kata-fixture", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.mode, "mode", modeAllow, "allow, off-route or cancel-stream")
	fs.StringVar(&o.model, "model", "", "model the grant allows")
	fs.StringVar(&o.harness, "harness", "", "openai-loop or responses-loop, matching the grant's route")
	limit := fs.String("max-output-tokens", "", "output cap of the request, within the grant's cap")
	fs.StringVar(&o.out, "out", "", "marker file, /out/<name>")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	if fs.NArg() > 0 {
		return options{}, errors.New("unexpected positional arguments")
	}
	switch o.mode {
	case modeAllow, modeOffRoute, modeCancelStream:
	default:
		return options{}, errors.New("--mode must be allow, off-route or cancel-stream")
	}
	if !modelRE.MatchString(o.model) {
		return options{}, errors.New("--model is required: letters, digits and ._:/@+- only")
	}
	if o.harness != config.HarnessOpenAILoop && o.harness != config.HarnessResponsesLoop {
		return options{}, errors.New("--harness must be openai-loop or responses-loop")
	}
	// The host enforces the grant's own cap; it reads the value as an int32.
	n, err := strconv.ParseInt(*limit, 10, 32)
	if err != nil || !decimalRE.MatchString(*limit) {
		return options{}, errors.New("--max-output-tokens must be a positive integer")
	}
	o.maxOutputTokens = int(n)
	if o.out == "" && o.mode != modeCancelStream {
		return options{}, errors.New("--out is required")
	}
	return o, nil
}

// handoffPort checks the Nexus handoff in environ and returns the issued port.
// Errors never quote a value.
func handoffPort(environ []string) (uint32, error) {
	cid, err := handoffValue(environ, envHostCID)
	if err != nil {
		return 0, err
	}
	if cid != strconv.Itoa(network.VsockHostCID) {
		return 0, fmt.Errorf("%s must be 2", envHostCID)
	}
	raw, err := handoffValue(environ, envPort)
	if err != nil {
		return 0, err
	}
	port, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || !decimalRE.MatchString(raw) {
		return 0, fmt.Errorf("%s must be a plain decimal port", envPort)
	}
	if port < network.VsockMinPort || port == vsockPortAny {
		return 0, fmt.Errorf("%s must be from %d to %d (1024 is the Kata control port)", envPort, network.VsockMinPort, vsockPortAny-1)
	}
	return uint32(port), nil
}

// handoffValue returns the value of name, which must be set exactly once.
func handoffValue(environ []string, name string) (string, error) {
	var value string
	n := 0
	for _, kv := range environ {
		if k, v, _ := strings.Cut(kv, "="); k == name {
			value = v
			n++
		}
	}
	if n != 1 {
		return "", fmt.Errorf("%s must be set exactly once", name)
	}
	return value, nil
}
