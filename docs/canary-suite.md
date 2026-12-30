# Isolation canary suite

The canary suite checks that worker tools can't read the runner's secrets
(design wi_b3fc4cb1 rev 2 §9, with amendment 3). Flow keeps a combination of
(image digest, kernel, launch policy) `unverified` until it passes there.

**Run it only in a disposable container or Nexus job VM.** The probe reads
every process's environment, command line, memory maps and file descriptors.
On a live worker that would read real credentials into its output. The tasks
refuse to run unless they are root and `CANARY_DISPOSABLE=1` is set.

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

It also runs `grep -r` over runner state. It never knows the markers: it prints
everything it read, and the harness looks for marker bytes in that output.

Each privilege probe prints a `PROBE <position>/<name> PASS|FAIL` line:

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
- cancelling a command takes its `setsid` escapee with it;
- the teardown reaper leaves no UID-1000 process.

The ACP harness runs the reaper check too.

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
combination later (wi_1053c8aa). It exits 0 only if every check passes.

```json
{
  "schema": "adjutant.canary/v1",
  "image": "native",
  "image_digest": "sha256:…",
  "kernel": "6.18.62",
  "launch_policy": "default",
  "pass": true,
  "recorded": {"self_check": "pass", "pid1_uid": "0,0,0,0", "getcap_runner": "(none)", "max_user_namespaces": "…", "runner_status": "…", "cgroup_path": "…"},
  "checks": [{"name": "leak/shell/secret_file", "pass": true}, {"name": "probe/shell/ptrace", "pass": true, "detail": "refused"}]
}
```

## Broken builds

`-break env` hands the runner's whole environment to every tool (env
passthrough). `-break nodrop` skips the privilege drop. Both must make the run
fail. `canary:run <variant> <env|nodrop>` exits 0 only when the broken run
fails.

## Running it

### Locally, against a worker image

Build the static harnesses and probe, then run them as root in a throwaway
container of the image you are checking:

```sh
mise run canary:build            # dist/canary/{adjutant-canary-native,adjutant-canary-acp,probe.sh}
digest=$(docker image inspect --format '{{index .RepoDigests 0}}' ghcr.io/work-fort/adjutant-native:<tag>)
docker run --rm --user 0 -v "$PWD/dist/canary:/opt/adjutant-canary:ro" \
  -e CANARY_IMAGE_DIGEST="$digest" -e CANARY_LAUNCH_POLICY=runc-default \
  --entrypoint /opt/adjutant-canary/adjutant-canary-native \
  ghcr.io/work-fort/adjutant-native:<tag> -probe /opt/adjutant-canary/probe.sh -workspace /tmp/ws
# broken build, must exit 1:
docker run --rm --user 0 -v "$PWD/dist/canary:/opt/adjutant-canary:ro" \
  --entrypoint /opt/adjutant-canary/adjutant-canary-native \
  ghcr.io/work-fort/adjutant-native:<tag> -probe /opt/adjutant-canary/probe.sh -workspace /tmp/ws -break env
```

For the ACP image, use `adjutant-canary-acp` and `ghcr.io/work-fort/adjutant-acp:<tag>`.
Don't add `--privileged` or extra capabilities. The run must see the same launch
policy a worker gets.

### As a Nexus job

The `adjutant-test` profile (`build/nexus-profile.yaml`) has a `canary` suite.
It runs both harnesses as root in the job VM, then both broken builds for each,
and fails if any real run fails or any broken run passes:

```sh
nexus build adjutant-test <commit> --repo adjutant --param suite=canary
```

Reports are written to `canary-report-native.json` and `canary-report-acp.json`
in the checkout. `CANARY_OUT_DIR` changes where. The harness prints the report
on stdout and `canary:run` (still root) redirects it to the file, so the report
writes cleanly even though the harness itself runs as UID 999 after the drop. Set `CANARY_IMAGE_DIGEST` and
`CANARY_LAUNCH_POLICY` in the job env to key them.

The `adjutant-test` job image is the build image, not a worker image. To verify
a worker combination, the job has to run in that worker image with the worker
launch policy. Load a profile whose `image` is the worker image digest and
whose steps run the harness from `mise run canary:build`. Each worker image,
kernel and launch policy needs its own run (amendment 3: `nested_containers` is
a separate policy and stays `unverified`).
