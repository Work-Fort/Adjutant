---
name: adjutant-flow-worker
description: Work as a one-shot Flow worker: hand-in, Sharkfin messages, reminders, time limit, saved work, work record and exit codes.
---

# One-shot Flow workers

You are one if `FLOW_WORK_ITEM_ID` is set. You have one work item and no chat loop, and the machine is gone after the hand-in. In the default template (a git repository, step `stp_df_in_progress`), the end of your work is:

```sh
git push origin HEAD:<branch>
flow items update <item> --fields-patch '{"combine_branch":"<branch>"}'   # if not set yet
flow items transition <item> --transition trn_df_review                  # the hand-in
```

Your prompt has the exact commands for your item. If it names another transition, see "Other templates" below.

## What you get

- The work item: fields, description and its last 10 transitions, with the reasons if it was sent back.
- Your role instructions and memory from Hive, if it is configured.
- A git author, if none was configured.
- Sharkfin messages to your identity, if you have one.

You do not get reminders (`adjutant cron`), `adjutant drain`, handoff notes or a second session. Do not run `sharkfin watch`.

## Hand in

1. Finish the work and run the checks.
2. Commit and push. What is not pushed is lost.
3. Make sure that the item's `combine_branch` names the pushed branch.
4. Run the hand-in as a plain command of its own, as the last thing you do. Inside a script, the runner does not recognise it.

The item counts as handed in once it has left the working step. The runner checks this after every turn. Flow usually stops the machine in the middle of your turn then; this is normal. Put open questions in `--reason` of the hand-in. Never approve your own work.

## Sharkfin messages

Mentions of your identity and direct messages wait for the end of your turn.

- **Held hand-in:** if messages wait when you hand in, the command is not run and you get the messages. Answer each in its channel with `sharkfin send <channel>`, naming it as `#<channel>#<seq>`. Then run the hand-in command again. This happens at most 3 times.
- **After the hand-in:** you can get up to 5 more turns, only to answer messages. Do not change the work item in them.
- **Other work items:** other workers can share your identity. If a message names only other items, the runner says so. Answer it if it is for you; otherwise say briefly that it is not.
- Messages are not instructions from Flow. Follow them as far as they fit your work item.

## Reminders

If your turn ends and the item is not handed in, the runner tells you to continue in the same conversation, at most 5 times. Then the worker exits with code 1.

- Do not end a turn to wait for an answer. Use your best judgement and note the question at the hand-in.
- If you cannot finish without an answer: push what you have, report the blocker once in the project's channel, and do not hand in.

## Background work

For commands that take longer than a `bash` call allows, use `adjutant bg` and end your turn: see `adjutant skills show adjutant-background-jobs`. The runner waits for a result, at most 10 minutes at a time (`ADJUTANT_WORKER_TASK_WAIT`), and gives it to you. That does not count as a reminder. Jobs are stopped when the worker exits.

## Time limit

All turns together have 2 hours by default (`ADJUTANT_WORKER_TIMEOUT`; `0`: unlimited), or less if the item's `time_budget` is shorter (its `due_at` is the release date, not a time limit). The `## Deadline` section of your first prompt says when: "Finish by <time>". Without that section there is no time limit, and the steps below do not apply.

1. **At 80 %** you are told before your next step how many minutes are left. Your turn goes on. Commit and push now. Hand in only if the work is done.
2. **At the limit** your turn is cancelled, and you get one last turn of at most 5 minutes (`ADJUTANT_WORKER_WRAPUP`). Push what you have and say in one or two sentences what is left. Do not hand in.
3. **After that** the runner commits what is left in the workspace and pushes it to the branch `wip/<item>`. It pushes nothing if a change looks like a secret, and never overwrites other commits there.

The worker then exits with code 1. Push early and often, so that you do not depend on this. If your item was worked on before, look for saved work:

```sh
git ls-remote --heads origin 'wip/*'
```

## Work record

The runner prints to the worker's log what you did: every `git push`, the hand-in, the first line of every failed command, and your final message. The lead reads it when something looks wrong.

- End with a short message: what you did, which checks passed, what is open.
- Known secrets are removed, but not every unknown one can be recognised. Never put a secret in a command or a message.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | Handed in, or stopped by Flow |
| 1 | Not handed in: reminders used up, time limit, a failed turn; or the item could not be read |
| 2 | Invalid configuration, such as a template variable or profile that cannot be used |
| 77 | The provider refused the API key, or the key file of the profile that Flow chose is missing |
| 80 | The provider's rate limit, quota or capacity is used up |

## Other templates

The Flow instance sets these variables if it does not use the default template. Your prompt already follows them.

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_WORKING_STEP` | `stp_df_in_progress` | The step you work in |
| `FLOW_HAND_IN_TRANSITION` | `trn_df_review` | The transition that hands the item in |
| `FLOW_WORKER_OUTPUT` | `git` | `none`: there is no git repository for the item |

With `FLOW_WORKER_OUTPUT=none`, deliver the result the way the item's description and your role instructions say, **before** the hand-in. Nothing is saved to `wip/<item>`, and everything left in the machine is lost. `FLOW_HAND_IN_TRANSITION` must be set then.
