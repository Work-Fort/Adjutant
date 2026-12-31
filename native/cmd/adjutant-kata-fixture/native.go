// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/network"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

// maxReplyBytes bounds what is kept of adjutant-native's stdout.
const maxReplyBytes = 4 << 10

// nativeEnv is the whole environment of adjutant-native. It is built from
// scratch: nothing of the launcher's own environment reaches it.
func (f fixture) nativeEnv(o options, port uint32) []string {
	return []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + f.home,
		"TMPDIR=" + f.tmpDir,
		"ADJUTANT_WORKSPACE=" + f.workspace,
		"ADJUTANT_NATIVE_BASE_URL=" + network.CanonicalVsockURL(port),
		"ADJUTANT_NATIVE_MODEL=" + o.model,
		"ADJUTANT_MAX_OUTPUT_TOKENS=" + strconv.Itoa(o.maxOutputTokens),
		// No reasoning budget: the grant caps every token field of the request.
		"ADJUTANT_REASONING_BUDGET_TOKENS=0",
		"ADJUTANT_HARNESS=" + o.harness,
		// One turn and no retries: the run is one inference request.
		"ADJUTANT_MAX_TURNS=1",
		"ADJUTANT_LLM_MAX_RETRIES=0",
	}
}

// runNative runs adjutant-native on the baked-in prompt and checks that it
// exits 0 with exactly the expected reply. Its output is never shown: it can
// hold response text.
func (f fixture) runNative(ctx context.Context, o options, port uint32) error {
	prompt, err := os.ReadFile(f.promptFile)
	if err != nil {
		return fail(exitRefused, "read the bundled prompt: %w", err)
	}
	if string(prompt) != bakedPrompt {
		return fail(exitRefused, "the bundled prompt is not the one this launcher was built with")
	}
	env := f.nativeEnv(o, port)
	if err := config.CheckVsockRun(env, true); err != nil {
		return fail(exitRefused, "%w", err)
	}
	var reply cappedBuffer
	// With an explicit environment, spawn.Tool adds nothing to it.
	cmd := spawn.Tool(ctx, f.workspace, env, f.nativeBin, "--prompt-file", f.promptFile)
	cmd.Stdout = &reply
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fail(exitNative, "adjutant-native was stopped: %w", ctx.Err())
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return fail(exitNative, "adjutant-native failed: %s", exit.ProcessState)
		}
		return fail(exitNative, "run adjutant-native: %w", err)
	}
	if reply.overflow || strings.TrimSpace(reply.buf.String()) != expectedReply {
		return fail(exitResponse, "adjutant-native exited 0, but its reply is not the expected one")
	}
	return nil
}

// cappedBuffer keeps the first maxReplyBytes and drops the rest.
type cappedBuffer struct {
	buf      bytes.Buffer
	overflow bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := maxReplyBytes - b.buf.Len(); n > room {
		b.overflow = true
		p = p[:room]
	}
	b.buf.Write(p)
	return n, nil
}
