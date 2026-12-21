// SPDX-License-Identifier: Apache-2.0

package loop

import "github.com/Work-Fort/Adjutant/native/internal/llm"

// SetWorkerLog enables incremental measurements before any hand-in tool can
// tear down the worker. Each line is a delta, never a turn or session total.
func (r *Runner) SetWorkerLog(logf func(string, ...any)) { r.workerLog = logf }

func (r *Runner) workerEvent(name string) {
	if r.workerLog != nil {
		r.workerLog("worker_context %s=1", name)
	}
}

// -1 means unreported. Cached input is already included in input.
func (r *Runner) logUsage(summary bool, u llm.Usage) {
	if r.workerLog == nil {
		return
	}
	in, out, cached, sum := -1, -1, -1, 0
	if u.Reported {
		in, out = u.PromptTokens, u.CompletionTokens
		if u.CachedTokens != nil {
			cached = *u.CachedTokens
		}
	}
	if summary {
		sum = 1
	}
	r.workerLog("worker_context summary=%d input_tokens=%d output_tokens=%d cached_input_tokens=%d", sum, in, out, cached)
}
