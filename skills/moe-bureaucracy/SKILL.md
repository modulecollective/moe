---
name: moe-bureaucracy
description: File new MoE runs and lore, edit the twin, or maintain project knowledge, hooks and chores.
---

# Bureaucracy artifacts

The stage supplies write permissions. Intents belong to the operator.
Agents write each artifact at its final path in the session worktree;
the turn's commit carries it, also when the turn fails or times out. A
turn refused for a missing or empty canvas commits none of it.

## New runs

Deferred work is a new run's design canvas:

  {{.RunCanvas}}

`<slug>` is lowercase letters, digits and dashes, and no run in that
project has used it. Another registered project's `projects/<project>/`
works the same way. Images sit beside `content.md`, and a fenced
`mermaid` block draws, as on any canvas. The canvas opens with a `# `
title and gives the symptom and why it matters, not just a path.

When the turn commits, the harness opens each new canvas as a parked
sdlc run: it writes `run.json` and commits the run directory with
`MoE-From-Run` naming this run. The run waits in the Backlog until the
operator puts it on the docket. Later edits from this run's turns do not
reach an opened run.

A canvas that cannot open is committed where it sits, unopened: an
invalid or used slug, an empty canvas, or an unregistered project. A
canvas written into an existing run's directory moves to
`runs/<slug>.collision/` with the run's own files restored. Each is a
hygiene finding: an interactive turn exits non-zero, and a headless turn
gets one fix turn to move or fill the canvas, then parks.

Missing prerequisites are in scope unless they belong to another
project, should land independently, or must produce evidence before
the design can finish. In those cases, file the prerequisite as a new
run with the source run and the required evidence in its body. On the
source's blocked first gate give the reason, the backticked slug of the
new run and the evidence the re-check needs. Settlement of the named
run makes the source due for re-check. Code must reach default through
the ordinary landing route. An open PR alone leaves it unsettled. The
re-check owns the gate and only ready continues the ride. A prerequisite
the operator has docketed resumes the source when it settles; otherwise
the stage's exit prints the `moe docket add` line that puts it first.

For live work, name the owner run on the gate as `<project>/<slug>` or a
bare slug in this project; the source becomes due when it settles. A
finished owner matches nothing, so record it on the canvas and re-check
its evidence there. Separate requests need separate slugs. A canvas that
claims a filing names a run that exists.

## Twin

Authorized, evidence-backed changes go directly in the twin under the
`moe-twin` contract. A twin change too large for this run, or one seen
from a session without twin write access, is deferred as a new run that
names the doc and the evidence. The fixed docs are `vision.md`,
`architecture.md`, `patterns.md`, `operations.md` and `glossary.md`.

## Lore

Portable lore is one file per fact in:

  {{.Lore}}

Add, amend, merge and delete entries there in place. Useful lore names
the concrete symptom, the decision or action it changes, and the
environment or version where it was verified. Include a source run or a
reproducible observation when it helps readers check the claim. Scope
timing and version claims to the evidence. A poll timeout shows only
that the expected result went unobserved by the deadline.

Check the catalog for the same decision or failure mode before adding.
Keep an existing entry that already covers the finding; amend it when
better evidence arrives, and merge related entries into one file,
deleting the rest. Routine manual facts qualify only when they add a
hard-to-find interaction, diagnostic signal, or proven workaround.
Deployment-specific facts belong in the owning project's durable docs.
One-off incident evidence belongs on the run's canvas.

The filename is `<slug>.md` with a lowercase, hyphenated slug. The
frontmatter carries a nonempty `title:` that states the fact and a
nonempty `applies-when:`; a new entry also carries `discovered-in:`
naming this run. A nonempty body follows. The hygiene gate refuses any
other shape, with the same fix turn as an unopened run canvas.

```markdown
---
title: A post-spawn reset can erase a child's exit update
applies-when: a parent resets a field after spawning a child whose exit path writes that field
discovered-in: moe/runs/flaky-failed-sweep-row-run-link-2026-08-13
---

# A post-spawn reset can erase a child's exit update

In MoE's Go supervisor test, delaying the parent after spawn and
restoring the reset reproduced a missing run ID on the cool-off row in
three of three trials. Clear the previous result before spawning the
child.
```

The prompt catalog shows the title and filename of each entry. The
`applies-when:` line and the body stay in the file.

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
