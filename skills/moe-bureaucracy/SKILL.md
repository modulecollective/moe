---
name: moe-bureaucracy
description: File MoE followups, lore and twin feedback or maintain project knowledge, hooks and chores.
---

# Bureaucracy artifacts

The stage supplies write permissions. Intents belong to the operator.
Successful turns harvest feedback and followups, even with blocked gates.
Terminal settlement harvests again. Later edits leave harvested artifacts
as filed. A checked line means extracted.

All three filing channels use this checklist shape. The slug is lowercase
and hyphenated. The body is indented by at least two spaces. Harvest rejects
malformed entries.

```markdown
- [ ] `slug` — Title

  Body with the evidence and what it means for the recipient.
```

## Twin feedback

File edits outside this run's authority or scope at:

  {{.TwinFeedback}}

Use a bare slug. Name the affected doc and the evidence in the body.
The fixed docs are `vision.md`, `architecture.md`, `patterns.md`,
`operations.md` and `glossary.md`. Authorized, evidence-backed changes
go directly in the twin under the `moe-twin` contract.

Twin feedback becomes an idea, like a followup.

## Portable lore

File stable operational facts that apply across projects and cannot be
derived from their repos at:

  {{.LoreFeedback}}

Useful lore names the concrete symptom, the decision or action it
changes, and the environment or version where it was verified. Include
a source run or a reproducible observation when it helps readers check
the claim. Scope timing and version claims to the evidence. A poll
timeout shows only that the expected result went unobserved by the
deadline.

Check the catalog for the same decision or failure mode before filing.
Keep an existing entry that already covers the finding. Use
`supersedes:` when better evidence warrants a replacement or when
related entries can be merged. Routine manual facts qualify only when
they add a hard-to-find interaction, diagnostic signal, or proven
workaround. Deployment-specific facts belong in the owning project's
durable docs. One-off incident evidence belongs on the run's canvas.

Use a bare slug. The title states the fact. The
prompt catalog shows the title and filename of `lore/<slug>.md`. The
`applies-when:` paragraph stays in that file.

```markdown
- [ ] `stage-sandbox-caches-readonly` — Stage-sandbox tool caches are read-only

  applies-when: an MoE stage tool reports a read-only cache directory

  supersedes: go-build-cache-readonly-sandbox,
  go-module-cache-readonly-sandbox

  Complete replacement lore text goes here.
```

The first body paragraph is `applies-when:`. An optional `supersedes:`
paragraph follows it and lists existing lore slugs separated by commas.
The list may wrap. Harvest writes the replacement first, then deletes
the named entries. Missing superseded files count as already removed.
Including the new slug in the list amends that file in place. Supply the
whole replacement body. An in-place amendment preserves `discovered-in`
and appends the amending run to `updated-in`.

**Before** — “A five-second poll timeout means the worker is stuck.”

**After** — The source bureaucracy's catalog already covers this
decision under the slug below, so it needs no new filing.

```markdown
- [ ] `record-child-state-before-the-spawn` — A post-spawn reset can erase a child's exit update

  applies-when: a parent resets a field after spawning a child
  whose exit path writes that field

  In MoE's Go supervisor test, delaying the parent after spawn and
  restoring the reset reproduced a missing run ID on the cool-off
  row in three of three trials. Clear the previous result before
  spawning the child. The test canvas at bureaucracy revision
  `d92cc9b3` records the experiment for
  `moe/flaky-failed-sweep-row-run-link-2026-08-13`.
```

Compatibility depends on the session's opening binary. A materialized
skill with no supersession guidance signals an opening binary that does
not support superseding lore. Supersession guidance without `updated-in`
signals a binary that replaces `discovered-in` on amendment.

## Followups

File deferred work at:

  {{.Followups}}

Route proposed twin edits to `feedback/twin.md` and portable facts to
`feedback/lore.md`. Followup titles and bodies seed idea canvases
verbatim. Include the symptom and why it matters:

```markdown
- [ ] `metrics/count-expired-records` — Count expired records in the daily report

  The report omits expired records, so its totals disagree with the ledger.
```

A bare slug targets the current project. A `<project>/` prefix targets
another registered project and retains the source run in provenance.
Every followup becomes an open idea that waits until the operator puts it
on the docket.

Missing prerequisites are in scope unless they belong to another
project, should land independently, or must produce evidence before
the design can finish. In those cases, file the prerequisite with the
source run and the required evidence in its body. On the source's
blocked first gate give the reason, the backticked slug from the filing
and the evidence the re-check needs. Settlement of the named filing
makes the source due for re-check. Code must reach default through the
ordinary landing route. An open PR alone leaves it unsettled. The
re-check owns the gate and only ready continues the ride. A prerequisite
the operator has docketed resumes the source when it settles; otherwise
the stage's exit prints the `moe docket add` line that puts it first.

For live work, use the owner's slug. One exact-or-dated live owner is
linked without changing its contents. Ambiguous owners fail.
A finished owner matches nothing, so record it on the canvas and
re-check its evidence there. A receipt binds one source slug to its
original idea across edits, promotion and closure. Separate requests
need separate slugs. Claims of filing need an entry on disk. A failed
harvest can retry after a successful source turn or with
`moe sdlc harvest <project>/<run>`.

## Knowledge

Project domain references live at `projects/<project>/knowledge/`.
`index.md` catalogs every topic with links like
`[DNS](topics/dns.md)`. Topics are flat `topics/<topic>.md` files
with inline attribution. Topic cross-links use sibling paths and links
back to the index use `../index.md`. A turn that touched the tree
cannot close with unindexed topics, broken relative links or empty docs.

## Hooks and chores

Authorized changes under `projects/<project>/hooks/` and
`projects/<project>/chores/` land with the stage commit.

### Hooks

Executable scripts with shebangs live under `hooks/<event>.d/` and run
in lexical order. The events are `dev-env`, `dev-env-teardown`,
`pre-push` and `session-cleanup`.

- `dev-env` emits `KEY=VALUE` on stdout and diagnostics on stderr.
  Setup owns its writable paths and leaves tracked sandbox files clean.
- `dev-env-teardown` and `pre-push` stream output. A pre-push hook
  receives the tree's dev-env.
- Run hooks use the assigned sandbox and the `MOE_PROJECT`, `MOE_RUN`,
  `MOE_DOCUMENT`, `MOE_WORKFLOW`, `MOE_BUREAUCRACY`, `MOE_SANDBOX`
  and `MOE_TARGET_BRANCH` context as applicable. Dev-env also receives
  `MOE_WORKSPACE` for a named workspace.
- Session GC invokes `session-cleanup` when permissions block removal
  of an unregistered worktree directory. It runs outside a run with `MOE_PROJECT`,
  `MOE_BUREAUCRACY` and `MOE_SESSION_DIR` as its MoE context. Its
  cwd is `MOE_SESSION_DIR` and it has two minutes. Repairs stay inside
  that directory. MoE retries deletion itself.

`moe hook fire <project> <event>` accepts `dev-env`, `dev-env-teardown`
and `pre-push` in a transient sandbox. A failing pre-push hook blocks
push. Keep the hook executable during repair.

### Chores

`chores/<name>/chore.json` holds the schedule.
The sibling `prompt.md` seeds the first canvas verbatim.
A valid schedule needs a nonempty `trigger`, a positive `cadence`,
a nonempty `when`, or `once_if_missing`. Empty and cooldown-only
definitions are invalid.

- `workflow` defaults to `sdlc`.
- `trigger` is a path glob, with `*` matching any merged project change.
- `cadence` is the stale-by-time duration. Trigger and positive cadence
  may coexist.
- `when` is a one-line due condition a run's review judges. It excludes a
  nonempty `trigger` and a positive `cadence`. Cooldown still applies.
- `once_if_missing` is a literal path inside the project's bureaucracy
  directory. A passing SDLC review queues eligible work once when the path
  is absent or an empty directory. It excludes `when`, `trigger`,
  `cadence` and `cooldown`.
- `cooldown` is the minimum gap between completed chore runs.

Durations are strings such as `"720h"` and `"30d"`. They must be
non-negative and fit `time.Duration`. Omitted or zero `cadence` supplies
no schedule, including with `when`. Omitted or zero `cooldown` imposes
no cooldown. When both are positive, `cadence` must be at least `cooldown`.

`moe chore check [--project <project>] [<project>/<name>]` is a dry run.
