# Runner Hold Race and Canary Suite

Part 5 of the runner interrupt and hold (wi_7e8b88ac): one synthetic suite
across parts 1–4 for both runtimes (`adjutant-acp` and `adjutant-native`), for
workers and persistent agents.

## Run it

```sh
mise run hold:race
```

The task runs `go test -race ./internal/holdrace/` in `acp/` and `native/`,
then runs the suite again in each built with `-tags holdbrokenlatch`, which
makes the production `hold.Gate` skip closing admission on a latch (it still
reports `holding` and `quiesced`, as a lying runner would). The task fails
unless that broken run fails. The suite
also runs as part of `mise run acp:test` and `mise run native:test`.

Everything is in the test process: a fake Flow (an `httptest` server speaking
the Proto v0.25.0 `workfort.flow.v1` and `workfort.adjutant.v1` types through
`Proto/wire`) and a fake Nexus (VM pause and a record of remote operations).
It never talks to a real Flow, Nexus or provider, and never holds a production
runner.

The harness drives the runners' production wiring, `hold.Start` (what
`hold.Follow` in both cmds calls), from a fake environment (`FLOW_URL`,
`FLOW_TOKEN`, `FLOW_HOLD_TARGET`, and `FLOW_SPAWN_ATTEMPT_ID`/`NEXUS_VM_ID` for
workers) pointing at the fake Flow; only the backoffs are shortened. Turns go
through the Gate's turn helper (`Gate.Turn`/`TryTurn`) that the cmds use. In
that wiring a hold latches only when the Reporter accepts it, `holding` is
reported once admission is closed, then `quiesced` or `partial` from the latch
report, and `released` after the release.

## Cases

Each case runs for a worker (`worker:<id>`, spawn and VM attempt) and a
persistent agent (`agent:<id>`, a fresh incarnation per start).

| Test | What it proves |
| --- | --- |
| `TestHoldDuringDrainResumeRestart` | A hold cancels the turn a drain waits for; nothing is admitted after it; a restart latches at boot from the stored hold; Flow's release reopens it, waiters get `ErrReleased` (never resumed) and the next turn is fresh. |
| `TestHoldWhileToolLaunches` | Tools launching around the latch: every tool started before it is killed, none starts after it. |
| `TestDuplicateAndReorderedControls` | Duplicate holds and releases, a release before its generation, stale releases and replays: only the matching generation releases, statuses never move back, stale replays never latch again. |
| `TestSpoofedControls` | A tool forging the state file, malformed controls, message or mention text in a hold's reason, a redirect to another server, a release with the wrong generation, a release from another attempt: none changes the hold. |
| `TestStaleTargetOrAttempt` | A hold for another target or a stale attempt is never applied; a stale attempt is answered `refused`/`attempt_mismatch`. |
| `TestFlowUnreachable` | With Flow down the runner stays held, the hold stays stored, the Nexus hold stays in force; it reopens only after Flow is back and releases. |
| `TestRemoteOperationBeforeHold` | A remote operation sent before the hold is left alone and reported as not undone; no ack claims it was undone or rolled back. |
| `TestPauseBeforeAck` | While cleanup is unconfirmed, or acks cannot reach Flow, Flow shows `paused_unconfirmed` and no `quiesced` is sent; a cancel that misses its deadline ends `partial`/`cleanup_timeout`. |

## Disposable canary as a Nexus job

Once Flow's hold endpoints are live (Flow wi_c9e5d1c4), a canary can check a
real Flow end to end. Rules: a disposable, non-production Flow instance and
target only, a throwaway work item, no lab credentials, never a production
runner, and only as an ephemeral Nexus job (cluster policy: no persistent VM).

1. In a disposable Flow instance, create a throwaway work item and a canary
   identity whose Flow credential may hold only that target.
2. Queue a Nexus build job that checks out the Adjutant commit and runs a
   runner on a dummy prompt with `FLOW_URL` (the disposable instance),
   `FLOW_HOLD_TARGET=worker:<canary item>`, `FLOW_SPAWN_ATTEMPT_ID` and
   `NEXUS_VM_ID` set by the job, and the credential mounted as a `0600` file,
   for example:

   ```sh
   nexus build <canary-profile> <commit> --repo adjutant \
     --param FLOW_HOLD_TARGET=worker:<canary item> --timeout 15 \
     --notes "disposable hold canary"
   ```

   The profile name and its parameters are set up with @nexus; the job file
   format is `nexus format`.
3. From outside the job, open a hold on the target in the disposable Flow and
   check that it shows `holding`, then `quiesced` (or `paused_unconfirmed`
   with `partial`), and that the runner starts no further turn or tool.
4. Release the hold and check `released` and a fresh start; then cancel the
   job (`nexus cancel <job>`), which ends it and frees its hardware.

The canary is a check, never a load or soak test, and never runs against the
production Flow.
