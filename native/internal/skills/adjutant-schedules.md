---
name: adjutant-schedules
description: Set repeating or one-time reminders for yourself with adjutant cron instead of sleeping or polling.
---

# Reminders with `adjutant cron`

```sh
adjutant cron add --name triage --every 1h -- 'Check the board for stuck items.'
adjutant cron add --schedule '0 9 * * MON-FRI' -- 'Post the daily summary.'   # UTC
adjutant cron add --in 20m -- 'Check whether CI on PR 42 is green.'           # once
adjutant cron add --at 2030-01-02T15:04:05Z -- 'Ask about the release.'       # once
adjutant cron list
adjutant cron rm <id>
```

`add` prints the schedule ID and returns at once. When the schedule fires, the runner sends you the prompt as a message. End your turn after `add`; there is nothing to wait for.

## Do not sleep or poll

A waiting command keeps your turn open, and messages wait until a turn ends. The runner's command guard also refuses endless loops, unbounded loops that sleep and check, and a `sleep` of more than 60 seconds. Check once. If it is not ready, set a reminder with `--in` and end your turn.

## Choose the timing

Give exactly one of these:

| Flag | Fires | Value |
|---|---|---|
| `--every` | repeatedly, counted from now | `30m`, `1h30m`, `24h` |
| `--schedule` | repeatedly, always in UTC | quoted, five fields: minute, hour, day of month, month, day of week |
| `--in` | once, after this time | `20m`, `2h`; at least `1m` |
| `--at` | once, at this time | RFC 3339 with a time zone, at least 1 minute ahead |

- Cron fields take `*`, lists, ranges, steps (`*/15`, `8-18/2`) and English month and day names.
- If both day fields are restricted, a day needs to match only one of them.
- Convert local times to UTC yourself. There is no time zone setting.
- `--name` is optional: at most 64 letters, digits, `.`, `_` and `-`, starting with a letter or digit.
- The prompt goes after `--`. Quote it.

## Write the prompt for later

By then you may have lost this conversation. Say what to check, where (IDs, links, channel), and what to do with each result, including when to remove the schedule. Put long details in a file and name its path. Never put secrets in a prompt.

## When it fires

- If you are idle, a turn starts with the prompt. If you are busy, it comes after the current turn.
- The message starts with `[Scheduled reminder from the runner.` and has the schedule ID. It is your own note, not a request from a person.
- A schedule has at most one undelivered reminder. Firings in the meantime are skipped.
- A one-time reminder is removed when it fires. A repeating one goes on until you run `adjutant cron rm <id>`.

## Restarts

Schedules survive a restart, as long as the state directory is kept or Flow keeps them (see below). Firings missed in between are not lost: you get one reminder per schedule afterwards. Run `adjutant cron list` before you add a schedule, so that you do not add it twice, and remove those you no longer need.

## Limits

Defaults, which the operator can change:

- 10 schedules, one-time ones included (`ADJUTANT_CRON_MAX_SCHEDULES`; `0` turns them off)
- at least 5 minutes between two firings of a repeating schedule (`ADJUTANT_CRON_MIN_INTERVAL`)
- 8192 bytes per prompt (`ADJUTANT_CRON_MAX_PROMPT_BYTES`)

## With `FLOW_URL` set

Flow keeps the schedules and wakes the runner. The commands, output and exit codes are the same, but:

- Flow enforces its own limits, not those above.
- `adjutant cron` needs a connection to Flow.
- Schedules saved by the runner before `FLOW_URL` was set do not fire. Add them again.

## In a one-shot Flow worker

`adjutant cron` is refused (exit code 1) when `FLOW_WORK_ITEM_ID` is set: the worker is gone before a reminder could fire. Finish the work item instead. See `adjutant skills show adjutant-flow-worker`.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | Done |
| 1 | The runner (or Flow) cannot be reached or refused, for example over a limit. The reason is on stderr |
| 2 | Wrong arguments |

If reminders stop coming, look for `cron_failed` in `adjutant drain --status --json`.
