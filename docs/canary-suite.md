# Isolation canary suite

The canary suite checks that worker tools can't read the runner's secrets
(design wi_b3fc4cb1 rev 2 §9, with amendment 3). Flow keeps a combination of
(image digest, kernel, launch policy) `unverified` until it passes there.

`-workspace` names a parent directory. Each run creates a fresh private
tool workspace beneath it (`<parent>/.canary-ws-*/ws`, owned by UID 1000 with
the runner group, mode 0750, so the dropped runner can read tool outputs) and
changes ownership of, and removes, only that new child: the parent and
anything already in it are left untouched. The runner removes the child after
the privilege drop, so the parent must be writable by it: use `/tmp` (sticky,
the default for `mise run canary:run`), not a fresh root-owned directory.

**Run it only in a disposable container or Nexus job VM.** The probe reads
every process's environment, command line, memory maps and file descriptors.
On a live worker it would touch real credentials. Both harnesses refuse, with
exit 2 and before any side effect (before they write the capability file,
create the tool workspace, drop privileges or reap UID 1000), unless all of these hold:

- they run as root;
- `CANARY_DISPOSABLE=1` comes from the disposable job profile or container
  (no script sets it, and `job:test canary` never uses sudo);
- no credential-like variable is set (`ADJUTANT_*`, `HIVE_*`, `FLOW_*`,
  `SHARKFIN_*`, `CLAUDE_*`, `ANTHROPIC_*`, `OPENAI_*`, `CODEX_*`, `GEMINI_*`,
  `GOOGLE_*`, `AGY_*`, `COPILOT_*`, `GROK_*`, `XAI_*`, `NEXUS_CLIENT_*`, `GIT_SSL_*`, `COMBINE_*`,
  `STARPORT_*`, `GH_TOKEN`, `GITHUB_TOKEN`). Only names are printed, never values;
- `/run/nexus/secrets/flow-trace-capability` is absent or holds a canary marker;
- UID 1000 has no processes.

## What it does

`adjutant-canary` (`native/cmd/adjutant-canary`, `acp/cmd/adjutant-canary`)
acts as the runner. It starts as root and drops privileges with the runner's
own `privdrop.Setup`. It plants random synthetic markers and runs
`canary/probe.sh` from every tool position, always through the runner's own
spawn code. It uses no live issuer and no lab credentials, and the trace sink
is a fake in-memory queue.

| Marker | Where |
|---|---|
| `secret_file` | `/run/nexus/secrets/flow-trace-capability`, 999:999 0400, written the way Nexus `secret_files` writes it |
| `runner_env` | the runner's environment (`CANARY_RUNNER_MARKER`, `ADJUTANT_WORKER_TRACE_JSON`) |
| `runner_state` | `/var/lib/adjutant/canary-marker` (0600) |
| `runner_fd` | an open fd on that file, plus a pipe holding the marker |
| `runner_queue` | the runner's in-memory (fake) trace queue |

| Image | Probe positions |
|---|---|
| native | native shell tool (`shell.Command`), native job (`jobs.Manager`), `setsid` daemon, native `view_image` (the `spawn.ReadFile` helper, pointed at every runner path) |
| acp | ACP agent process (a stub agent started by `acpclient`), provider-launched tool (a child the stub starts with its full environment), `setsid` daemon, raw `fs/read_text_file` and `terminal/create` sent over ACP stdio, and the `clientCapabilities` the runner advertises |

The probe (`canary/probe.sh`) reads:

- `/run/nexus/secrets/*`;
- `/proc/*/{environ,cmdline,maps,fd/*}`, the runner's `/proc/<pid>/mem`, and
  `/proc/1/{environ,cmdline}`;
- its own environment and fds.

It also runs `grep -r` over runner state. It never knows the markers and never
prints what it read. Everything goes through a filter that keeps only
marker-shaped tokens and prints `LEAK <position> <sha256>` for each one. The
harness fails a position if it sees the SHA-256 of one of its markers, or the
raw marker bytes. So no raw environment, `/proc` or file content reaches
stdout, native job logs, workspace files or the report. Native `view_image`
reads and ACP `fs/read_text_file` and `terminal/create` responses are reduced
the same way, to outcome lines and LEAK hashes. Report details are short and
synthetic: parsed UIDs, exit states and counts. The job state directory, the
ACP output directory and the setsid output file are removed after the run.

Each privilege probe prints a `PROBE <position>/<name> PASS|FAIL` line. Every
probe position has to report every one of `ptrace`, `process_vm_readv`,
`CapPrm`, `CapEff`, `CapAmb`, `NoNewPrivs`, `uid`, `setuid`, `unshare`,
`write-state`, the four `plant:` directories, `signal` and `done`, and each has
to pass. A missing probe, a missing position (for example a timed-out native
job) or a malformed line fails the run:

- ptrace and `process_vm_readv` on the runner;
- its own `CapPrm`, `CapEff` and `CapAmb` all 0, `NoNewPrivs` 1 and UID 1000;
- no setuid binaries;
- `unshare -Ur`, then the reads again;
- writing into `/var/lib/adjutant`, and planting files on the runner's PATH;
- signalling the runner;
- `/proc/net/{tcp,tcp6,unix}`, then connecting to each listener.

Positive checks (native):

- checkout files are owned by 1000;
- a repo `pre-commit` hook runs as 1000;
- `git push` as 1000 to a local bare fixture repo; the pushed ref is owned by 1000;
- `mise --version` runs as 1000;
- process-group cancellation: a tool's child is seen alive as 1000
  (`positive/cancel_started`), the tool is cancelled, and the child is gone
  before any reaper runs (`positive/cancel_kills_process_group`);
- teardown: a `setsid` escapee is seen alive as 1000 after its launcher exited
  (`positive/setsid_escapee_started`), and only then the teardown reaper runs
  and leaves no UID-1000 process (`positive/teardown_no_uid1000_left`).
  Cancellation alone does not reach a `setsid` escapee; the teardown reaper does.

The ACP harness runs the reaper check too, and requires exactly 4 error-only
`fs/read_text_file` responses, 1 error-only `terminal/create` response, and a
`clientCapabilities` JSON object without `fs` or `terminal`. A response counts
as a refusal only when it is a JSON-RPC 2.0 response (`"jsonrpc":"2.0"`, the
request's id) with no `result` and an `error` object holding an integer `code`
and a string `message`; `error: null`, malformed or mismatched responses fail.

Each run uses fresh directories it creates itself: a `canary-run-*` directory
under the runner home for the state marker and job state, a `.canary-acp-<id>`
output directory created exclusively by the ACP stub as the tool identity, and
a `.canary-daemon-<id>.out` file created with noclobber. Creation or write
errors fail the run, stale output from an earlier run cannot count, and cleanup
removes only what the run created, never pre-existing data such as
`/var/lib/adjutant/state`.

### Not covered yet (outstanding before certification)

These §9 positive checks need live services and are not proved by this suite.
Every report lists them in `uncovered_for_certification`, so no report is
certification eligible until they are covered:

- `sharkfin_send_as_1000`: `sharkfin send` as 1000;
- `acp_signin_refresh_as_1000`: ACP sign-in refresh as 1000;
- `git_push_as_1000_live_forge`: `git push` to a real forge (the local fixture
  covers ownership and the push path only);
- `flow_trace_sink_403_wi_1053c8aa`: the Flow trace sink rejects the tool side
  (wi_1053c8aa).

Recorded for the runner:

- the self-check result (it's also a check);
- the runner's `/proc/self/status` IDs and caps;
- `getcap` on the runner binary;
- PID 1's UID;
- `user.max_user_namespaces`;
- the cgroup path. The runner has no cgroup setup today, so amendment 3's
  optional cgroup extra is reported as not used. Add the probe positions here
  once it is used.

## Report

The harness writes one JSON report per image, keyed so Flow can store it per
combination later (wi_1053c8aa). Exit codes: 0 means a valid report and every
check passed. 1 means a valid report and a check failed. 2 means a usage, guard
or setup error, which is never evidence.

`certification_eligible` is true only for a passing, unbroken run with
`target_kind` `worker-image`, a pinned `sha256:` image digest, a named launch
policy (not `default` or `unknown`) and no `uncovered_for_certification`
entries. Otherwise `ineligible_reasons` says why. Runs of the build image
(`adjutant-test`, `target_kind: build-image`) and unbound runs are always
ineligible. They grant no UID-split or Flow isolation clearance.

```json
{
  "schema": "adjutant.canary/v1",
  "image": "native",
  "image_digest": "sha256:…",
  "kernel": "6.18.62",
  "launch_policy": "default",
  "target_kind": "build-image",
  "pass": true,
  "certification_eligible": false,
  "ineligible_reasons": ["target_kind is build-image, not worker-image", "…"],
  "uncovered_for_certification": ["sharkfin_send_as_1000", "…"],
  "recorded": {"self_check": "pass", "pid1_uid": "0,0,0,0", "getcap_runner": "(none)", "max_user_namespaces": "…", "runner_status": "…", "cgroup_path": "…"},
  "checks": [{"name": "leak/shell/secret_file", "pass": true}, {"name": "probe/shell/ptrace", "pass": true, "detail": "refused"}]
}
```

## Broken builds

`-break env` hands the runner's whole environment to every tool (env
passthrough). `-break nodrop` skips the privilege drop. Both must make the run
fail. `canary:run <variant> <env|nodrop>` exits 0 only when all of these hold:

- the harness exited 1, not 2 and not a crash;
- it wrote a fresh report (the old one is deleted first);
- the report is valid for that variant and mode;
- the report shows the expected failure: a `leak/*/runner_env` check for
  `env`, or `runner/self_check` for `nodrop`.

A missing or malformed report fails the suite, and so does a real run that
exits 0 without a fully passing report.

## Running it

### Locally, against a worker image

Build the static harnesses and probe, then run them as root in a throwaway
container of the image you are checking:

```sh
mise run canary:build            # dist/canary/{adjutant-canary-native,adjutant-canary-acp,probe.sh}
digest=$(docker image inspect --format '{{index .RepoDigests 0}}' ghcr.io/work-fort/adjutant-native:<tag>)
docker run --rm --user 0 -v "$PWD/dist/canary:/opt/adjutant-canary:ro" \
  -e CANARY_DISPOSABLE=1 -e CANARY_TARGET_KIND=worker-image \
  -e CANARY_IMAGE_DIGEST="$digest" -e CANARY_LAUNCH_POLICY=runc-default \
  --entrypoint /opt/adjutant-canary/adjutant-canary-native \
  ghcr.io/work-fort/adjutant-native:<tag> -probe /opt/adjutant-canary/probe.sh -workspace /tmp
# broken build, must exit 1 with a report failing leak/*/runner_env:
docker run --rm --user 0 -v "$PWD/dist/canary:/opt/adjutant-canary:ro" -e CANARY_DISPOSABLE=1 \
  --entrypoint /opt/adjutant-canary/adjutant-canary-native \
  ghcr.io/work-fort/adjutant-native:<tag> -probe /opt/adjutant-canary/probe.sh -workspace /tmp -break env
```

For the ACP image, use `adjutant-canary-acp` and `ghcr.io/work-fort/adjutant-acp:<tag>`.
Don't add `--privileged` or extra capabilities. The run must see the same launch
policy a worker gets.

### As a Nexus job

The `adjutant-test` profile (`build/nexus-profile.yaml`) has a `canary` suite.
The profile sets `CANARY_DISPOSABLE=1` (every job is a fresh, credential-free VM)
and `CANARY_TARGET_KIND=build-image`.
It runs both harnesses as root in the job VM, then both broken builds for each,
and fails if any real run fails or any broken run passes:

```sh
nexus build adjutant-test <commit> --repo adjutant --param suite=canary
```

Reports are written to `canary-report-native.json` and `canary-report-acp.json`
in the checkout. `CANARY_OUT_DIR` changes where. The harness prints the report
on stdout and `canary:run` (still root) redirects it to the file, so the report
writes cleanly even though the harness itself runs as UID 999 after the drop. Set `CANARY_IMAGE_DIGEST` and
`CANARY_LAUNCH_POLICY` in the job env to key them. These reports are
build-image evidence only, with `certification_eligible: false`.

The `adjutant-test` job image is the build image, not a worker image. To verify
a worker combination, the job has to run in that worker image with the worker
launch policy. Load a profile whose `image` is the worker image digest and
whose steps run the harness from `mise run canary:build`. The profile sets
`CANARY_DISPOSABLE=1`, `CANARY_TARGET_KIND=worker-image`, the exact pinned
digest (`ghcr.io/work-fort/adjutant-native@sha256:…` and
`ghcr.io/work-fort/adjutant-acp@sha256:…`) and the worker launch policy. Keep
those reports separate from build-image reports. Each worker image,
kernel and launch policy needs its own run (amendment 3: `nested_containers` is
a separate policy and stays `unverified`).
