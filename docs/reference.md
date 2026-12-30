# Reference

Look-things-up material: the command catalog, backend setup, shell completion,
hooks and environments, and cleanup. `moe help` and per-command usage are the
source of truth for the exact command surface; this page is a map.

## Command Catalog

Global `--no-cooldown`, accepted anywhere before `--`, skips subscription quota
checks for the entire invocation, including cascades and rides. See
[Subscription quota cooldown](#subscription-quota-cooldown) for the wait policy,
controls, exit codes, and consequences of choosing to bypass it.

### Re-Entry And Supervision

- `moe run list [--project <id>] [--workflow <name>] [--backlog | --all]` prints
  the board's runs as text: one line per run, docket rank, `<project>/<slug>`,
  workflow and note separated by tabs, with no header, colour or age column; a
  live owner's note can still say how long its phase has run. Running or asking
  runs off the docket (rank `-`) and the docket in order come first, then the
  [Backlog](workflows.md#backlog) in its saved [group
  order](workflows.md#groups) (no rank, no headings); `--backlog` lists only the
  Backlog, `--all` adds completed runs. An unregistered `--project` is an error;
  an unknown workflow lists nothing.
- `moe run move <project>/<slug> <to-project>` moves a run nobody has started
  to another registered project under the same slug. See
  [Backlog](workflows.md#backlog) for what it refuses.
- `moe run state [--project <id>]` reads paged board JSON across every project,
  or one. Use `--offset` and `--limit` to page through the rows. A visible run
  in a named [Backlog group](workflows.md#groups) carries that name in
  `items[].row.Group`; every other row omits the field.
- `moe run context --project <id> [--area bureaucracy|source] [--path <p>]`
  reads a file or directory relative to the project's bureaucracy directory,
  the default, or with `--area source` its source root. `--offset` and
  `--limit` count UTF-8 bytes in a file and entries in a directory.
- `moe run journal [--project <id> [--run <slug>]] [--before <commit>] [--limit
  <n>]` reads original journal commit messages: all of them, one project's, or
  one run's, newest first. `--limit` takes 1 to 20 entries and defaults to 20.
  Pass the returned cursor as `--before`, which is exclusive, to read older
  entries.
- `moe run review --project <id> --run <slug>` reads, as JSON, where a run's
  diffs live in Git: its source tree's, what build ended with, each diff a
  code comment was made on and what its merge shipped, each as base and head
  commits with their refs, Diff page and files. See
  [Comments on the run's diff](workflows.md#comments-on-the-runs-diff). These
  read verbs keep separate `--project` and `--run` flags; the [MoE
  conversation](workflows.md#moe-conversation)'s tools take one `run`.
- `moe run diagnose <project>/<run>` reports the evidence for a run's current
  state. See [Cleanup And Recovery](#cleanup-and-recovery).
- `moe run advance <project>/<run> <stage>` marks the current, authored SDLC
  stage advanced once its gate is ready. A separate pickup starts the
  successor.
- `moe agent [codex|claude|reset]` reports or sets the global default backend,
  which holds until it is changed. Flags, persisted run bindings and
  `MOE_FORCE_AGENT` still win. Reset returns to the current stylesheet. The web
  `/serve` page, even when serve is unarmed, offers the same control. The
  status describes defaults; stage banners identify executing backends. See
  [Precedence](#model-stylesheet).
- `moe serve [--addr <host[:port]>] [--port <n>] [--dynamic]` runs the moe
  server: the web UI, journal pushing, and an optional heartbeat. See [The
  server](#the-server-moe-serve).
- `moe serve pause|unpause|status` controls a global pause of new automatic
  rides, which holds until it is unpaused. These commands work with serve
  stopped. See [The heartbeat](workflows.md#the-heartbeat) for what a pause
  holds.
- `moe serve resolve-rex` settles a chat handoff that a replaced Rex server
  left `launch status unknown`. See [Rex Server
  Replacement](#rex-server-replacement).
- `moe chore list|check|open|skip` lists due project chores, dry-runs a chore
  definition, opens the run a due chore configures, or records a chore as done
  without a run; see [Chores](workflows.md#chores) for what a skip means. `moe
  chore new|edit|rm` registers, changes or removes a definition; see [Chore
  definitions](#chore-definitions).
- `moe control show <project>/<run>` prints a stageful run's live owner,
  phase, hold and request log. It submits nothing.
- `moe control pause|handoff|finish|resume [--id <id>] <project>/<run>` steers
  a stageful run at its next boundary: pause and handoff hold it until an
  explicit resume; finish ships it with `!!`; resume releases a hold and starts
  nothing. A retry with the same `--id` reads back the first outcome. See
  [Seeing and steering a running
  run](workflows.md#seeing-and-steering-a-running-run).
- `moe control hold-merge [--reason <reason>] [--id <id>] <project>/<run>`
  holds automatic merge for a pushed SDLC run with a recorded PR.
  `moe control release-merge [--hold-id <hold-id>] [--id <id>] <project>/<run>`
  releases the hold. Use the same `--id` to read back a recorded request.
  See [Ship route and merges](workflows.md#ship-route-and-merges).
- `moe input add <project>/<run> [text ...]` gives a run
  [input](workflows.md#prose-both-directions), which says when an agent
  receives it. Omit the text to read from stdin. When the run is waiting for
  input, this answers its question. `moe input list [project]` shows runs
  waiting for input followed by unread input, oldest first within each group.
- `moe input add <project>/<run> --at <stage>[/<file>]:<start>[-<end>] [text ...]`
  saves a [comment on canvas lines](workflows.md#comments-on-a-canvas) and
  holds it. `--at code:<path>[:<start>[-<end>]]` comments on the run's file in
  its [committed diff](workflows.md#comments-on-the-runs-diff), and `base:` on
  the base file; without lines it is the whole file. `moe input send
  <project>/<run>` sends every held comment on the run in one act; [Comments on
  a canvas](workflows.md#comments-on-a-canvas) says when else they are sent.
- `moe archive` searches and reads [original MoE
  exchanges](#original-moe-exchanges) from the current bureaucracy snapshot.
- `moe usage [--project <id>] [--since <dur>]` sums the token usage recorded in
  every mirrored stage transcript. See [Usage And Context
  Reports](#usage-and-context-reports).
- `moe context-use [--project <id>] [--since <dur>] [--by-backend | --sessions]`
  reports which steering context agents actually read. See [Usage And Context
  Reports](#usage-and-context-reports).
- `moe where` prints the resolved bureaucracy path.
- `moe version` prints the moe version.
- `moe <workflow> cat <project>/<run> [<stage>]` prints a canvas.
- `moe <workflow> log <project>/<run> [<stage>]` renders a past stage
  transcript in workflow context. Use `--agent claude|codex` when both backends
  have transcripts for the stage.

Both `cat` and `log` require a stage for `sdlc`. For `intent` and historical
`chat` runs, the stage defaults to the workflow's document. Use
`<project>/@latest` with either verb to select the run with the most recent
journal activity in that project and workflow.

### Project And Run Management

- `moe init [--remote <url>] [dir]` creates a bureaucracy in the explicit
  directory, otherwise `$MOE_HOME` if set, otherwise the current directory.
  See [Publishing The Journal](#publishing-the-journal) for its first commit
  and `--remote`.
- `moe project add <repo-url>` registers a target project with `merge` as its
  ship route. Supply a Git remote URL (including SCP-style SSH) or an absolute
  local repository path.
- `moe project list` lists registered projects with their ship route.
- `moe project activity <project> [--source all|moe|outside]` reads published
  project history as JSON. See [Project Activity](#project-activity).
- `moe project ship <id> [pr|merge]` reads or sets how a finished run lands in
  the project. See [Ship Route](#ship-route).
- `moe docket [list]`, `moe docket add <project>/<slug> [--before
  <project>/<slug>]`, `moe docket rm <project>/<slug> [--group <name>
  [--before <project>/<slug>]]` and `moe docket edit` read and change the
  [docket](workflows.md#docket), `docket.md`, the one list of what the machine
  may start, worked strictly from the top. `moe docket ride` walks it once and
  rides the pick, the heartbeat's step by hand.
- `moe backlog [list]`, `moe backlog edit` and `moe backlog docket <group>
  [--before <project>/<slug>]` read and arrange the Backlog's
  [groups](workflows.md#groups) in `backlog.md`, and put a group's runs on the
  docket in one write.
- `moe project remove <id>` unregisters a project when no named workspaces
  remain and its `runs/` directory is empty.
- `moe lore` and `moe knowledge` each offer `list`, `search`, `read`, `add` and
  `edit`. Lore also offers `rm`. See [Knowledge topics](#knowledge-topics) for
  both command groups.
- `moe sync` pulls bureaucracy history, updates project pointers, reconciles
  pushed runs, then pushes; see [Publishing The
  Journal](#publishing-the-journal) for a branch with no upstream. Sync and
  stage opens require a readable index without conflicts before and after
  pulling. Git can update the branch successfully and then conflict while
  restoring a draft. Use `git status` and `git stash list`, resolve and mark
  the affected paths, then retry. A headless stage open aborts a rebase paused
  by its own failed pull and reports the conflict. Interactive opens and sync
  leave paused rebases for manual recovery.
- `moe <workflow> close <project>/<run>` closes a run; for `sdlc` it abandons
  the run instead of shipping it through `sdlc push`.

### Workflows

- `moe sdlc new|edit|design|build|review|push|close|shell|reopen|cat|log` drives
  designed code work. `moe sdlc new --park` captures work as a parked run with
  its brief, and `moe sdlc edit` rewrites the brief while design is still next;
  see [Backlog](workflows.md#backlog).
- `moe chat close|cat|log` closes an in-progress historical project chat, or
  reads one's canvas or transcript. See [After An
  Upgrade](#after-an-upgrade) for the retired verbs.
- `moe intent new|edit|close|reopen|runs|list|cat|log` manages
  [intents](workflows.md#intents): standing direction and goals. `moe intent
  list [--project <id>]` prints the open intents' `<project>/<slug>` keys,
  sorted. `runs` lists the work linked to one intent, grouped by state, and
  `reopen` undoes a close, with links intact.

### New runs and lore from a turn

An agent defers out-of-scope work by writing a new run's design canvas in its
session worktree at `projects/<project>/runs/<slug>/documents/design/content.md`,
with any images beside it. `<project>` is any registered project and `<slug>`
is one not already present under that project's `runs/`. When a turn commits,
MoE first opens each such canvas as a parked sdlc run: it writes the run's
`run.json` and makes the run's own open commit, stamped
`MoE-From-Run: <project>/<run>` with the source run. Every stage session does
this: the SDLC stages including push synthesis, CI repair, hook-failure turns,
and the conversational session `moe intent edit --chat`. A turn that exits
non-zero or times out still commits, so it opens its runs too and prints any
findings, since the hygiene gate does not run after it. A turn refused for a
missing or empty canvas commits nothing and opens nothing; its session worktree
keeps the files. The source run's page lists the runs opened from it, with
title, status and link. They wait in the [Backlog](workflows.md#backlog).

MoE never picks a slug. A canvas it cannot open (an invalid slug, an empty file,
a project without `project.json`, or a slug already used in history) is
committed where it sits, unopened. So is a new run directory the turn wrote
without a canvas at `documents/design/content.md`, such as one holding
`idea/content.md` or `content.md`. A canvas written into an existing run's
directory, as a new file or over that run's canvas, is moved to
`runs/<slug>.collision/documents/design/`, with the overwritten canvas restored,
and committed there unopened. Each one is a finding of the project-document gate
that also checks knowledge topics and the twin; a misplaced canvas's finding
names the directory and the files it holds. An interactive turn exits non-zero
with the findings and the re-run resumes the session; a headless turn gets one
fix turn with the findings as its prompt, then parks if they survive or if the
rescan, which also covers every tree the fix turn wrote to, finds new ones. Once
the agent moves or fills the canvas, its next turn opens the run.

A stage folder (`documents/<stage>/`) keeps only its canvases, MoE's own
`prompt-<agent>.md` and `thread-<agent>.jsonl`, and the images a canvas shows: a
file beside the canvas with an image extension that the canvas names in an
image link the board would draw. Everything else in it, tracked or not, is
deleted when the turn is committed and named on stderr as `not kept: <path>`:
logs, scripts, dumps, and an image no canvas names, including one an earlier
turn kept whose link is gone. A filed canvas's `documents/design/` folder is
pruned the same way before it opens. A turn refused for its canvas prunes
nothing.

Anything else a turn leaves written outside what its stage may write is kept,
not lost: an untracked file is moved to the run's `strays/` at the path it was
written at, and an edited tracked file's text is copied there before the edit is
reverted. `strays/` rides the turn commit, and the same gate reports each file
under it on every turn of the run until the directory is empty. A follow-up
moved from there to a new run's canvas path opens like any filing; anything else
is moved to a writable path or deleted. Empty files, symlinks and paths under
`.claude` or `.codex` are left alone: the agent tools' own files are among them,
including the empty files the Claude sandbox leaves where it masks `.mcp.json`
and similar names, and an empty file has no text to keep.

Agents add, amend, merge and delete `lore/<slug>.md` entries in place, and the
files ride the turn commit. An entry has a slug-shaped filename, frontmatter
with a nonempty `title:` and `applies-when:`, and a nonempty body. A new entry
also records `discovered-in: <project>/runs/<run>`. When a turn touches `lore/`,
the same gate checks that shape. [Knowledge topics](#knowledge-topics) covers
the `moe lore` commands.

A design can file a prerequisite and resume when it settles; [Chores, reviews
and a red branch](workflows.md#chores-reviews-and-a-red-branch) has the rules.

### Ship Route

`moe project ship <id>` displays the project's current ship route. Add a final
value to change how a finished run lands in the project. MoE reaches GitHub
through the `gh` CLI, which must be installed and authenticated for the `pr`
route and for PR polling, automatic merges, CI repair and default-branch CI
checks.

- `pr` — push `moe/<run>`, open or update a PR, mark the run `pushed`, and
  keep the sandbox until the PR settles. `moe sync` or the heartbeat records
  when the PR merges or closes. See [Ship route and
  merges](workflows.md#ship-route-and-merges) for automatic merge conditions.
- `merge` — the default for new registrations: fast-forward the target repo's
  default branch, delete the remote branch, drop the sandbox, and mark the run
  `merged`. After the record commits, the headless pointer update shares one
  minute across submodule initialization and fetch and honors ship
  cancellation. Run `moe sync` to retry a warned pointer update. If the warning
  names a retained `packed-refs.new`, confirm Git is idle and set the file
  aside if you confirm it is stale before retrying.

`--pr` and `--merge` on push, and `m` / `p` at the chain prompt, override the
setting for one invocation; giving both flags is a usage error. It is stored in
`projects/<id>/project.json` (absent means `pr`). Change it on the project hub;
the Projects index only shows it as a badge. New registrations store `merge`;
existing projects keep their settings. To select PRs for a new project, run `moe
project ship <id> pr`; this removes the field.

## Original MoE Exchanges

`moe archive` is read-only JSON discovery over this bureaucracy snapshot. With
serve stopped or raw chunks sparse-omitted, search with `--text TEXT`, UTC
`--date YYYY-MM-DD`, `--turn ID`, or `--message ID`. `--limit 20` bounds hits;
follow returned `before` with `--before N` until zero, including empty pages.
A hit's excerpt is labelled and points at an original event sequence.

`moe archive --turn ID --after 0 --limit 24` pages original events. For a large
event use `--turn ID --event N --offset 0 --limit 65536`, then follow `next` as
`--offset` until `done`. Data is original JSON, including tools and partials.
Pin `MOE_HOME` to a stage session to read that session's committed snapshot;
archive never redirects to live serve or starts a model. For live chat, see
[MoE Conversation](workflows.md#moe-conversation).

## Rex Status

A stage names its terminal `<project>/<run> <workflow>:<stage>` (for example
`moe/better-rex sdlc:design`): the OSC 2 title at entry, and the name the
interactive agent is launched under, so the pane keeps naming the run for the
whole turn. Claude Code gets it as `--name`, which also lists the session under
that name in `/resume`; Codex cannot be handed a title, so it is launched with
`tui.terminal_title=[]` and leaves MoE's in place. On success the stage sets
the title to `✓ <project>/<run>`. If the turn or its settlement returns a
nonzero exit code, the stage restores its entry title. Headless turns draw
no interface and only MoE writes.

A run owner in a Rex terminal reports that run to its own pane through OSC
7501: every `moe sdlc` stage, cascade, other stage workflow and clone recovery
that owns a run, whether started by hand or hosted by serve in the Rex session.
The record's ID is `moe/run/<project>/<run>`, so a docket ride and the run it
rides can share a pane. Its title is the stage's terminal name above once a
stage is known, `<project>/<run>` before. `awaiting operator` reads `blocked`
with what it waits for, `quota wait` reads `idle`, and every other phase reads
`working` with the phase and the agent when known. A record is written only
when that content changes, and the owner clears it when it lets go of the run;
outcomes stay in the journal and the web board. Reports need a terminal on
stdout with `REX_SESSION` and `REX_BLOCK` set, outside tmux and screen.
Children serve hosts on a local PTY and conversation agents never report.

## Publishing The Journal

The bureaucracy is an ordinary Git repository, and its journal leaves the
machine only through a remote. On a terminal `moe init` offers to commit the
scaffold; elsewhere, or if you decline, it leaves the scaffold staged for you
to commit. `--remote <url>` sets `origin`; for an existing bureaucracy, `git
remote add origin <url>` does the same.

With an origin and no upstream, the first successful `moe sync` pushes with
`-u` and sets tracking. Until the branch has an upstream, sync skips its pull
and serve skips automatic journal pushes, armed or unarmed, so commits stay on
local main. Publishing the journal never ships a project's code; a finished
run lands by its [ship route](#ship-route).

## The Server (moe serve)

`moe serve [--addr <host[:port]>] [--port <n>] [--dynamic]` runs the moe server:
the web UI, journal pushing, and an optional heartbeat. It binds to
`127.0.0.1:4242` by default; `--port` is ignored when `--addr` includes a port.
Beyond runs and canvases, its read-only surface browses lore, a projects index
with per-project hubs, project knowledge topics, twin documents, the token-spend
report at `/usage`, and a dashboard.

Every web page shares one side nav: Chat, the Board with a dot while a run is
[waiting for input](workflows.md#prose-both-directions), projects, lore, usage,
Recents, and serve's status and clock at the foot, with a search field (`/`
focuses it) over runs, intents, chores, projects, lore, knowledge and twin
docs. **Recents** lists runs and intents, newest first, and ends in a **Show
more** link when there are more. Settings sit on the page they govern: the
agent default and the docket-rides switch on `/serve`, the ship route on each
project hub. Pages update while visible over one change-signal stream at
`/events`, re-reading their own content when the board or chat moves. A visible
page also refreshes when its stream recovers from a connection error. A region
you are typing or selecting in waits until you leave it. A copy button sits
beside a run page's `project/slug` heading, after each run slug in the Board's
Docket, Backlog and Closed lists, and on every rendered code block except
diagrams. With JavaScript disabled, reload to refresh and submit ordinary forms
as page requests. Sending chat messages, the copy buttons and dragging Board
docket entries to reorder them require JavaScript.

Ordinary capture and control forms commit to the journal. See [MoE
Conversation](workflows.md#moe-conversation) for what you can ask MoE to do.
Whoever can reach the listener can steer the machine, so the listener's reach
is the authorization boundary.

Separately from all that, and armed or not, serve drains the bureaucracy's local
main to its upstream every couple of seconds; with no upstream it skips, as
[Publishing The Journal](#publishing-the-journal) says. Journal verbs commit and
return; the push is serve's. With no serve running, commits sit on local main
until `moe sync` or the next serve start takes them — `git status` in the
bureaucracy says how many are waiting, and serve's log carries any push
failure.

`--dynamic` (or a non-empty `MOE_SERVE_DYNAMIC`) starts the resident
heartbeat. See [The heartbeat](workflows.md#the-heartbeat) for what each tick
does and when it rides.

When automatic rides or the conversation are enabled, serve looks for a local
Rex server. With a usable server, serve hosts rides and explicit handoffs in a
Rex session named `moe`. The first ride or handoff that needs the session
creates it, empty, and serve records the session identity before launching a
job. The Rex client can open that session.

Each job belongs to the Rex server process that started it, named by that
server's instance ID. A ride runs as a block labelled
`heartbeat:docket@<instance>`. A handoff's block is labelled
`conversation:<launch-id>`, and its dispatch records the instance and session.
Every read and change of a job's block goes through one fixed `rex do` script
that first checks, on the same connection, that the answering server is still
that instance. A Rex server restart keeps block IDs and labels but gives each
block a fresh shell, so serve never takes a restored block's exit, screen or
label as the job's, and never closes or relabels it. A ride whose server was
replaced holds its slot, and `/serve` and the heartbeat log name the block. A
handoff becomes `launch status unknown` and is never repeated. [Rex Server
Replacement](#rex-server-replacement) says how to settle each. Only new work
binds to the new instance.

A ride finishes even if serve stops or crashes. Restarting serve alone, with the
same Rex server running, picks it up rather than starting another, and Ctrl-C in
its block is how to stop it. After reporting an exit, serve adds a `done:`
prefix to the block's label; `done` acknowledges reporting, including a failed
notification attempt. Successful blocks and quota deferrals close; failed
screens stay readable until the next ride. A job Rex confirms ended without an
exit code, as one a signal killed does, fails its ride or handoff, and serve
names Rex's reason when Rex gives one. A handoff left `launch status unknown` by
a replaced server is not such a failure; settle it as [Rex Server
Replacement](#rex-server-replacement) says. Restart skips done blocks; the next
ride cleans up those its own server instance made before launching. A crash
between reporting and renaming can still duplicate a report, and failure
cooldown remains process-local. With no recorded Rex identity and no reachable
Rex server, rides run on serve's own terminals and stop with it. A recorded or
unreadable identity holds new rides through discovery failures, even if the CLI
is missing. Serve retries discovery and adoption on each heartbeat tick,
including idle ticks, preserving known identity until replacement is recorded.
Only the server's own guarded listing proving the session absent permits
replacement. Session establishment and reconciliation must succeed before rides.
An incompatible Rex discovery reply, including a server without the instance ID
the guarded script checks, instead requires fixing the host and restarting
serve. The startup log and `/serve` name which host is in use.

The serve status at the foot of every page's side nav opens `/serve`, which
holds the **Docket rides** switch; see [The
heartbeat](workflows.md#the-heartbeat) for what else it shows.

`MOE_SERVE_NOTIFY_URL` is the other env var: set it and serve POSTs a small JSON
body to that URL when a heartbeat ride succeeds or fails, naming it
(`heartbeat:docket`) and whether it succeeded. Pure quota deferrals send
nothing. A ride serve interrupted on its way down also sends nothing: an
`ok:false` there would report a failure the operator caused. A failed POST is
logged and blocks nothing.

The heartbeat runs each ride as `moe docket ride` and reads its exit status.
`moe docket ride` exits 0 for a clean ride, a park, or nothing to start; a ride
that parks at a stage's gate (the stage's turn ran and committed, but its gate
still holds) is not a failure, nor is a CI repair whose turns ran cleanly and
found nothing to ship (the branch still at the PR's head, or a nominated close),
nor a yield to operator control. A ride whose only outcome is a quota deferral
exits 76: it neither increases the failure streak nor clears previous failure
history. Any other non-zero exit is a failure and drives the backoff;
interruption exits 130. See [Subscription quota
cooldown](#subscription-quota-cooldown) for the quota policy. The heartbeat also
passes `--emit-run <path>`: the ride writes the run it is on there, so `/serve`
can link the ride to its run.

## Subscription Quota Cooldown

Before each top-level agent stage, including the first stage of a ride, MoE
checks the selected backend's subscription usage without running a model turn.
At 95% used, a stage you invoke directly, and each stage its cascade goes on to,
waits for all applicable blocking windows to reset, then reads usage again. The
wait has a six-hour total budget per stage; a reset beyond that budget stops
immediately. Unsupported quota interfaces and malformed readings stop clearly.
Transport errors retry twice, one minute apart. While waiting, configuration is
checked once a minute. An effective backend or model change reconciles the
session and checks the new selection's quota under the original budget. This
does not increase provider polling. Explicit choices that mask a default change
keep their selection; executing agents stay put.

`moe docket ride`, whether the heartbeat starts it or you type it at a terminal,
instead reads quota once at each stage admission and yields immediately when
blocked. The ride journals a retry for that run, stage, backend and model at the
latest blocking reset plus five seconds. While the docket head's pending
selection matches, the docket waits until the retry time and all later entries
stay queued. A different pending stage, backend or model lets the head go
through ordinary admission on the next eligible walk. If any blocking reset is
missing or past, the next ordinary tick can retry. Weekly resets may defer for
days without retaining a process. Unavailable quota, including unresolved high
model scope, refuses without transport sleeps and uses failure backoff. Every
later stage admission reads fresh quota. The global pause, same-run ownership
and failure backoff still apply.

At an interactive stage's attached terminal, `c` + Enter continues that stage
now, `a` + Enter skips checks for the rest of this invocation, and `q` + Enter
or Ctrl-C cancels. Headless and serve-hosted stages read no terminal input. Add
`--no-cooldown` anywhere before `--` in the launch command to skip checks for
the entire invocation, including its cascade and rides. For example:

```sh
moe sdlc build --no-cooldown --ship myproject/my-run
```

A quota refusal returns 75 and leaves the stage unstarted; Ctrl-C returns 130;
[The Server](#the-server-moe-serve) gives a docket ride's quota exit. Re-run the
printed stage command to resume an operator-invoked stage. Existing resumed work
is preserved. Five percent headroom cannot reserve quota or guarantee that a
stage finishes. Bypassing may consume paid credits if the agent's existing
account settings allow it; MoE does not enable overage.

The adapters target Claude Code 2.1.316's experimental `get_usage`
control interface and Codex CLI 0.167.0's app-server
`account/rateLimits/read`. They use the executor's authentication filter
and dev-env overrides. An incompatible CLI or unsupported login stops
with the bypass route rather than assuming zero usage.

Claude's experimental response must establish freshness. Model-specific
windows with no usable model identity remain unresolved: low readings
can admit, while a reading at or above 95% stops with the bypass route.
MoE never identifies a model from its display label. Codex snapshots
from an unknown quota pool likewise stop rather than being treated as
the selected model's allowance.

## Usage And Context Reports

`moe usage [--project <id>] [--since <dur>]` sums the token usage recorded in
every mirrored stage transcript, grouped by workflow, stage and model, with a
selected rolling-window total plus per-run and by-day breakdowns. It reads state
that already exists — no collection is turned on and nothing is written. The
`NOTIONAL` column prices those tokens at API sticker rates so workflows can be
compared in a common currency; under a subscription it is not a bill. Totals
containing unpriced models are starred, while a wholly unpriced total shows `—`.
`--since` takes `7d`/`24h`-style windows and defaults to `30d`; a whole stage is
attributed to its last work turn's commit time, falling back to run activity. A
transcript with no journal time remains in aggregate, rolling-window, and
per-run totals, is omitted from `BY DAY`, and is called out in the report.

`moe serve` renders the same report at `/usage`, scoped by `project` for the
whole page. A calendar of the last year sits above the report: one square per
server-local day from the Sunday 52 weeks before this week's through today,
shaded in four relative levels by the day's whole token count (cache reads and
writes, output and unpriced models included), with the same attribution and
day boundaries as `BY DAY`. Untimed transcripts sit on no square and the
calendar says how many. The report window (`since`, default `30d`) applies only
to the report below it: the totals, the workflow/stage/model table and a table
of runs linking to each run page, both sortable by any column. A window shorter
than the year loads the calendar separately after the page, or inline with
`calendar=1`.

`moe context-use [--project <id>] [--since <dur>] [--by-backend | --sessions]`
reads the same mirrored transcripts for which steering agents actually read:
twin docs, lore entries, the knowledge index and topics, intents, and other
runs. The default view leads with hygiene — lore entries and knowledge topics no
session in the window opened, and each twin doc's size against the codex result
cap — after a table of the share of sessions reaching each kind of context, per
backend. `--by-backend` splits that table by month and lists named path misses;
`--sessions` emits one JSON line per session for hand review. A mention counts
only when a read or search verb carries the path. A truncated result still
counts as a read and is tallied in the TRUNC column; a not-found error naming
the path is a miss, not a read. Lore is bureaucracy-wide, so its counts cover
every reader only without `--project`. `--since` defaults to `90d`, the cadence
of the `context-use-audit` chore that reads it.

## Codex Setup

The `codex` backend needs no setup in `~/.codex/config.toml`. On interactive
and headless workflow stages, MoE selects its inline `moe-workspace-git`
permissions profile. It makes the root read-only and grants writes to tmp,
the working directory and each `--add-dir` root, including their `.git`
directories. Direct command networking lets tools such as `gh` reach their
services with your existing credentials. Codex replies in the [MoE
conversation](workflows.md#moe-conversation) use named MoE tools with command
networking and the shell tool disabled.

For Codex workflow stages, MoE sets `GIT_EDITOR=true` and
`GIT_SEQUENCE_EDITOR=true`. Git commands such as `git rebase --continue` and
`git commit` without `-m` would otherwise wait for an editor in a turn with no
terminal for it.

## Model Stylesheet

The checked-in `model-stylesheet.css` at the bureaucracy root sets shared
backend and model policy by workflow and stage. When neither an explicit
model nor an applicable rule supplies one, the selected backend uses its
CLI default.

```css
/* Retain each backend's model when switching with --agent or MOE_FORCE_AGENT. */
* { agent: codex; model-codex: gpt-6.1-sol; }

sdlc.design { model-codex: gpt-6-astra; model-claude: fable; }
sdlc.review { model-codex: gpt-6-astra; model-claude: fable; }
```

To opt in to project policy, commit `projects/<p>/model-stylesheet.css`
beside that project's `project.json` in the bureaucracy. For example,
`* { agent: codex; }` requests Codex in that project wherever a more specific
agent rule or a higher-priority choice does not apply. Remove the project
file and commit the deletion to return to shared policy at the next
selection. Both files travel with the bureaucracy's auto-sync.

MoE reads the root sheet first, then the current project's sheet. Missing
and empty files contribute zero rules. An unreadable or invalid file refuses
selection and names the file. Rule errors also give the line within that
file. MoE validates every rule, including declarations shadowed by others.
A bad project file affects that project's turns. A bad root file affects
all turns.

The operator maintains both active sheets. An SDLC stage can propose a full
root replacement at `projects/<p>/runs/<id>/model-stylesheet.css`, which
lands with its canvas. Turns continue using active policy until
`moe sdlc push` validates the proposal before any origin work and publishes
it to the root in the ff-merge record, the PR record when the PR opens, or
the `ship: none` close. A manual close leaves the proposal in the run as
its record.

When a proposal uses newly supported properties, deploy a MoE binary that
understands them before running push. Older binaries reject those properties
during proposal validation and when loading the root stylesheet.

**Grammar.** CSS-ish `selector { property: value; ... }` rules plus `/* ... */`
comments. Properties:

- `agent` — the backend name (`claude` | `codex`), resolved through the same
  registry `--agent` uses.
- `model-claude`, `model-codex` — a model for the named backend. Valid suffixes
  come from the registered backend names. These properties never select an
  agent; only the resolved backend's choice is used.

All model values are handed verbatim to the backend's `--model`. MoE keeps no
model catalog, so a bad id fails as the backend CLI's own error. Family aliases
(`fable`/`opus`/`sonnet` on claude) and un-dated ids (`gpt-5-codex` on codex)
float with releases; full ids (`claude-fable-5`) pin. Empty values are invalid;
there is no reset keyword.

**Selectors** have two axes — workflow and stage. Because a bare stage name
can appear in multiple workflows, stage-only selectors take a leading dot:

| Selector      | Matches                     | Specificity |
| ------------- | --------------------------- | ----------- |
| `*`           | every stage turn            | 0           |
| `sdlc`        | every stage of one workflow | 1           |
| `.review`     | that stage in any workflow  | 1           |
| `sdlc.review` | exactly one workflow stage  | 2           |

`conversation.turn` selects shared MoE replies and is valid only in the root
sheet. Conversation uses root policy at admission and at quota rechecks,
including when the message names a project.

Highest specificity wins for each property. Equal specificity goes to the
last declaration in root-then-project order. A project wildcard can replace
a shared wildcard, and a more specific root `sdlc.review` rule still wins
where both declare the same property. The top matching declaration for
`agent`, `model-codex` and `model-claude` is found independently.

**Precedence.** Explicit choices beat defaults. The global default overrides
stylesheet agent declarations at every selector specificity:

- Agent: `$MOE_FORCE_AGENT` → `--agent` flag → `run.json` agent → **global
  default** → **stylesheet** → `claude`.
- Model, after resolving the agent: internal explicit model →
  **`model-<resolved-agent>`** → backend CLI default. There is no public
  `--model` flag or `$MOE_MODEL`; internal curation callers may supply an
  explicit model.

Steer a run with `--agent`, the whole process with `$MOE_FORCE_AGENT`, or the
stylesheet default with an `agent:` rule. `moe agent codex` changes the default
across this bureaucracy, until it is changed again, without writing a run
binding or changing model IDs.

The global default and the [ride pause](workflows.md#the-heartbeat) are
operator overrides, kept in one tracked root file, `overrides.json`. It holds a
`revision`, plus `"rides_paused": true` and `"agent": "<backend>"` only while
each is set. A missing file means rides on and stylesheet agents. A
malformed or unreadable record refuses agent selection, holds docket rides
and shows observation errors. Each change writes one commit and bumps the
revision. The web's agent and pause forms submit the revision they display.
A stale form is refused and shows the current state. A request matching
the current value makes no commit.

`moe agent reset` and the **Stylesheet** choice on `/serve` clear the global
agent default and expose the current cascade. Subsequent turns, including
cascades and heartbeat children, read fresh policy without a serve restart.
Executing agents keep their admitted backend and model. A locally known
`MOE_FORCE_AGENT` is labelled for that process only.

With the example file above, `MOE_FORCE_AGENT=claude moe sdlc design moe/<run>`
uses `fable`, and the same command with `MOE_FORCE_AGENT=codex` uses
`gpt-6-astra`. Missing choices never borrow another backend's model.

## Shell Completion

`moe completion <shell>` prints a completion script for `bash`, `zsh`, or
`fish`. Source it from your shell's startup file:

```sh
# bash — in ~/.bashrc
eval "$(moe completion bash)"

# zsh — in ~/.zshrc, after `autoload -U compinit && compinit`
eval "$(moe completion zsh)"

# fish — in ~/.config/fish/config.fish
moe completion fish | source
```

Completion covers verbs and subcommands (`moe sd⇥` → `sdlc`, `moe sdlc ⇥` →
`design build review …`) and the `<project>/<run>` slug for run-taking verbs
(`moe sdlc build ⇥`), plus intent slugs and named workspaces. The script itself
never changes as commands are added — all the logic lives in `moe` and is
best-effort, so completion stays silent outside a bureaucracy rather than
erroring.

## Hooks And Environments

Project hooks live under `projects/<project>/hooks/<event>.d/*` in the
bureaucracy:

- `dev-env.d/*` emits `KEY=VALUE` lines that MoE caches and supplies to agent
  sessions, workspace shells, and pre-push scripts. A run that commits a change
  in this directory refreshes its cache before its next stage or real push;
  unrelated hook edits leave the run's cache warm. An agent's private scratch
  replaces any `TMPDIR` it emits; see [Sandboxes And
  Workspaces](concepts.md#sandboxes-and-workspaces).
- `dev-env-teardown.d/*` defines disposal of its own resources and rolls back
  failed setup using collected exports. The directory is optional: a project
  whose setup leaves nothing outside the sandbox needs no teardown hooks, and a
  per-run environment set up without them is cleaned up without running
  anything. Hooks must tolerate absent or partially cleaned resources and exit
  zero only when cleanup is complete. Per-run cleanup uses the paths recorded
  when the cache was created. It runs those hooks in lexical order from the
  original worktree, with saved addresses, a five-minute total deadline and
  bounded output and descendant draining. A new hook first participates in
  cleanup for a cache created with that hook. Terminal preservation holds
  prevent teardown. Named workspace caches stay warm until explicit refresh or
  removal.
- `pre-push.d/*` is an invocation-time ship gate; a failing script halts the
  push path and opens a recovery build session.
- `session-cleanup.d/*` makes a leftover session directory removable when
  session GC can't delete it — typically files a container wrote as root
  through a bind mount. When an unregistered `.moe/worktrees/<uuid>/` refuses
  removal with a permission error, `moe session gc` and the serve heartbeat
  run the hooks of each project whose `projects/<project>/` survives inside
  it, with cwd and `MOE_SESSION_DIR` set to that directory, then retry the
  removal once. Scripts should only repair ownership or permissions under
  `MOE_SESSION_DIR`; MoE does the deletion. Each script has a two-minute
  deadline, and a failure leaves the directory in place, reported by path.

Use `moe hook fire <project> dev-env|dev-env-teardown|pre-push` to exercise one
event in a transient sandbox without creating a run. Other commands use
`$MOE_HOME` when it is set; `hook fire` first walks up from the current
directory, so the hooks in the checkout you are editing, such as a stage's
session worktree, are the ones that run. It falls back to `$MOE_HOME` and says
when it ignored a different one. Each clone lives at
`.moe/hook-fire/<project>/hook-fire-<unique>/sandbox`. Subsequent fires clean
only wrappers marked complete after successful dispatch. Failed/interrupted
fires and legacy scratch under `.moe/clones/` are retained for manual
inspection; this cleanup never touches run clones. Firing `dev-env` alone
leaves its resources running: completion permits scratch disposal and is not a
teardown receipt.

MoE publishes the reusable dev-env cache only after every setup script succeeds.
On setup execution, output parsing, or fresh-cache publication failure, MoE
attempts teardown once if any exports were collected. It uses those in-memory
exports in normal lexical order, stopping at the first teardown failure. The
invocation still fails; a rollback failure is reported alongside the original
error. Rollback does not fall back to inherited `MOE_HOME` or `MOE_DEV_TMPDIR`
values when setup has not emitted them. A later invocation can start setup
afresh after successful rollback.

Setup hooks should emit resource addresses promptly. Teardown hooks must
tolerate absent resources and partial initialization, and use this attempt's
exports as ownership evidence rather than unrelated inherited variables or
credentials. Hooks own cleanup of allocations they never emitted. MoE cannot
recover exports after a scanner error, overwritten addresses, or resources left
by missing or failing teardown hooks; it does not retain a durable partial-setup
journal or recover from process death.

Hooks, chore definitions, knowledge topics, and twin documents are
bureaucracy-side artifacts: edit them by hand, or let an sdlc run land them. An
sdlc stage's per-turn commit picks up `projects/<project>/hooks`, `chores`,
`knowledge`, and `digital-twin`, so `moe sdlc design → build → close` is the
journaled route with no push involved.

### Project Activity

`moe project activity <project>` reads one committed journal revision and defaults
to `--source all`. Entries contain the qualified run, publication time and
revision, and repository-relative canvas path. MoE merges include the recorded
landing ID. Outside summaries with a readable range give the covered commit IDs
and source dates in `range`. An incomplete read returns the entries it could
verify with diagnostics and exits nonzero.

### Chore definitions

A chore lives at `projects/<project>/chores/<name>/`, holding a parseable
`chore.json` of scheduler scalars and a `prompt.md` seed. A valid definition
needs a nonempty `trigger`, a positive `cadence`, a nonempty `when`, or
`once_if_missing`. Durations must be non-negative and fit `time.Duration`,
written as strings like `"720h"` / `"30d"`; omitted or zero `cadence` supplies
no schedule, and omitted or zero `cooldown` imposes no cooldown:

- `trigger` — path glob matched against the net changed paths of the whole PR
  or directly shipped branch. Matching uses literal filenames, including
  whitespace, and counts a changed submodule pointer at the submodule's path.
  `*` matches every merge, including an empty PR.
- `workflow` — workflow to open; defaults to `sdlc`.
- `template` — optional creation metadata. An `outside-activity` marker
  associates new runs with the project’s summary history. Edits retain it.
- `cooldown` — minimum duration between completed chore runs.
- `cadence` — stale-by-time duration. When both `cadence` and `cooldown` are
  positive, `cadence` must be at least `cooldown`.
- `when` — a one-line prose due-condition a run's review judges against what
  that run landed. Review nominates the chore through its gate. This field is
  exclusive with `trigger` and `cadence`. `cooldown` still applies.
- `once_if_missing` — a literal path inside the project's bureaucracy directory.
  A passing review evaluates the condition. A missing path or empty directory
  qualifies. A file, symlink, directory with any content (including untracked
  files), or failed inspection holds admission. Absolute paths and parent
  traversal are invalid. Use this field without `when`, `trigger`, `cadence`
  or `cooldown`. A skip, completed owner or previous docket removal spends
  automatic admission. Design and build recheck the target from the committed
  definition the queued run received.

Reach for `when` when the chore is due only if a judgment holds ("a landed
change made this artifact lie"); `"trigger": "*"` plus a cooldown degrades into
a weekly timer. Keep the criterion to one line — one that needs paragraphs is
too vague to judge.

`prompt.md` is the seed for the opened workflow's first canvas: a markdown
sibling read verbatim, not folded into `chore.json`. Use `moe chore check` as
the dry-run loop rather than opening a run to test a definition.

Each definition change makes one commit (`Add|Edit|Remove chore
<project>/<name>`) touching only the chore's directory. Use these CLI commands
to manage definitions.

```
moe chore new  <project>/<name> [--template NAME | --blank] [--trigger G] [--cadence D] [--cooldown D] [--when TEXT] [--once-if-missing PATH] [--workflow W]
moe chore edit <project>/<name> [--trigger G] [--cadence D] [--cooldown D] [--when TEXT] [--once-if-missing PATH] [--workflow W]
moe chore rm   <project>/<name>
```

`new` opens the text form below in your editor. Its only explicit
`--template` choice is `outside-activity`, which works with any local name.
By default it prefills either [shipped template](workflows.md#shipped-templates)
when the name matches. Pass `--blank` to bypass name-based prefilling. Field
flags override prefilled values and the editor supplies the saved text. Saving a
valid new form creates the chore even if its prefilled text is unchanged.

`edit` with flags sets exactly those fields (an empty value clears one). With no
flags it opens the editor. A refused save keeps the edited text in a temp file
and prints its path. Creation checks both definition paths for local changes,
including an untracked prompt. Move the draft aside before retrying. An unchanged
edit commits nothing. A real edit, committed by any means, makes a mechanical
chore due ("definition changed") unless it is cooling down or already has an open
run. A judged chore's edited criterion waits for the next review.

`rm` removes the directory and leaves any open run intact. Git history is the
undo. Rename with `rm` then `new`. A recreated name inherits its history.

On the web, the project hub links to **New chore**. **Blank chore** starts
without a template even if you type a shipped template name. See [Project
Activity](workflows.md#project-activity) for the **Outside activity** setup. On
the chore page, **Delete** sits beside **Edit** and **Open now**. See
[Chores](workflows.md#chores) for opening conditions and how to start the run.

The editor buffer shows each `key: value` line even when blank. A line
containing exactly `---` separates the fields from the verbatim prompt. For
`once_if_missing`, every character after the first separator space is part of
the literal path, including leading and trailing whitespace.

```
trigger:
cadence: 90d
cooldown: 90d
when:
once_if_missing:
workflow:
---
# context-use-audit

Prompt text, verbatim to the end of the buffer.
```

### Knowledge topics

Each project's knowledge tree lives at `projects/<project>/knowledge/`, with
one file per topic under `topics/` and a catalog in `index.md`. Use the project
ID for listing and searching and a qualified slug for reading and writing.

```text
moe knowledge list <project>
moe knowledge search <project> "search text"
moe knowledge read <project>/<slug>
moe knowledge add <project>/<slug> --index FILE --index-revision REV < topic.md
moe knowledge edit <project>/<slug> --index FILE --index-revision REV --revision TOPIC_REV < topic.md
```

Start with `moe knowledge list <project>`. If the JSON includes an `index`,
copy `index.body` to a separate draft file, keep the existing entries, and add
the new topic link. Pass `index.revision` to `--index-revision`. Use `missing`
when the response has no `index`, as in this first-topic example for a
registered project called `widget`.

```sh
moe knowledge list widget

cat > index-draft.md <<'EOF'
# Widget knowledge

- [Release checklist](topics/release-checklist.md)
EOF

cat > release-checklist.md <<'EOF'
# Release checklist

Record the release commit and the smoke-test result.
EOF

moe knowledge add widget/release-checklist --index index-draft.md --index-revision missing < release-checklist.md
moe knowledge read widget/release-checklist
```

MoE validates the proposed knowledge tree and saves the topic and index in
one commit. For an edit, pass the topic's `revision` from `moe knowledge read`
as well as the current index revision from `moe knowledge list`. Supply the
complete index file even if its text stays the same.

Lore holds facts that apply across projects. Its commands use a bare slug.

```text
moe lore list
moe lore search "search text"
moe lore read <slug>
moe lore add <slug> --title "Title" --applies-when "When the fact applies" < prose.md
moe lore edit <slug> --revision REV < entry.md
moe lore rm <slug> --revision REV
```

For a lore add, send the prose on stdin. MoE generates the heading and
metadata from `--title` and the one-line `--applies-when`. For an edit, take
the `revision` from `moe lore read` and send the full Markdown body including
its heading. MoE carries forward the entry's existing frontmatter.

To retire an entry, use `moe lore rm` with the revision from `moe lore read`.
The command needs no stdin and works with serve stopped. The removal commit
deletes one file and its parent preserves the original entry. In shared chat,
explicitly ask to delete the entry by its bare slug.

If a revision is stale, reread the affected topic, index, or lore entry and
review the saved text before retrying the edit or removal. For refusals
involving local changes or Git conversions, see [Cleanup And
Recovery](#cleanup-and-recovery).

### Per-project dev secrets

Dev and test runs often need secrets (API keys, DB URLs, tokens) that must never
be committed and must not leak across projects. The `dev-env.d` hook is the
seam, no new subsystem required. A script decrypts a per-project file and emits
its `KEY=VALUE` lines; MoE caches them at the tree's gitignored
`.moe/dev-env.env` and sources them into the agent session and `moe workspace
shell`. Decryption runs operator-side at stage open, before the agent subprocess
exists, so the agent receives only the decrypted vars for its own project and
never reads the key. Per-project scoping is structural: only that project's
`dev-env.d` runs for its trees. The cache header is a comment, so sourcing the
file still exports only the hook's `KEY=VALUE` body.

Store the ciphertext as a sibling of the hook dir,
`projects/<project>/secrets.env.age`, encrypted with
[age](https://github.com/FiloSottile/age):

```sh
age-keygen -o /<volume>/age/keys.txt                             # one-time: prints age1... pubkey
age -r <pubkey> -o projects/<p>/secrets.env.age secrets.env  # encrypt, then git add the .age
```

```sh
# projects/<p>/hooks/dev-env.d/50-secrets.sh
age -d -i /<volume>/age/keys.txt \
  "$MOE_BUREAUCRACY/projects/$MOE_PROJECT/secrets.env.age"
# stdout: KEY=VALUE lines -> MoE caches and sources them
```

age decrypts with no passphrase, so the same hook survives the headless `!!`
cascade, which has no operator to answer a prompt. Keep the keyfile outside the
bureaucracy (e.g. on a persistent volume, with the secret line backed up in a
password manager); a leaked bureaucracy clone is then ciphertext only. A run
that commits the hook change re-decrypts before its next stage or push. Changes
to ciphertext or other inputs are not cache invalidators; use `moe workspace
refresh` for a named workspace, or reopen with a fresh per-run tree. If a
framework insists on reading a `.env` off disk, redirect the same `age -d`
output to `"$MOE_SANDBOX/.env"` instead — but only when the target repo already
gitignores that file. Push refuses a clone with uncommitted changes, untracked
files included, and lists their paths. It passes over only the empty,
read-only mount targets a Claude sandbox leaves behind, never a secrets file.

## Session Checkout

New bureaucracy sessions use sparse checkout: other runs' mirrored transcripts
and saved prompts under `documents/` and `diagnostics/`, plus raw execution
streams under `diagnostics/`, stay in Git without being copied to disk. The
entire active run and normal project context remain present. Existing full
sessions resume unchanged. This bounds archive checkout cost without changing
auto-pull, session locking, or the complete commit tree.

`moe <workflow> log`, usage reports, and serve transcript pages read omitted
transcripts from the session's index without restoring files; present files
still win. To inspect a committed prompt snapshot, run
`git show HEAD:projects/<p>/runs/<run>/documents/<stage>/prompt-<agent>.md`
from the session worktree (or use the corresponding diagnostic path).

## Cleanup And Recovery

- `moe session list|abandon|resolve|gc` inspects or cleans leftover stage
  session worktrees and branches.
- `moe clone list` lists per-run sandbox clones.
- `moe clone gc [--apply] [--json] [<project>/<run>]` inspects reclamation;
  `--apply` performs eligible cleanup. The optional filter is an exact run,
  never a path or glob. Holds and an empty inventory exit 0; inventory, probe or
  application failures exit 1; argument errors exit 2. JSON schema version 2
  includes the invocation ID, physical generation, terminal transition
  commit, status and time, outcome, reason and retained receipt path. Hook
  output goes to stderr in JSON mode.
- `moe clone recover <project>/<run>` is interactive host recovery for one
  stopped run's legacy enrollment, shell lifetime or resource cleanup debt.
- `moe workspace release` clears a stale named-workspace claim.
- `moe serve resolve-rex` settles a chat handoff that a replaced Rex server
  left unresolved; see [Rex Server Replacement](#rex-server-replacement).
- `MOE_GIT_TRACE=1` (strict `=1`) prints one line per git invocation —
  dir, argv, duration, error — to stderr. First tool to reach for when a
  stage open or sync stalls inside git.

Journal writers require each target to agree across the checkout, the Git
index and HEAD. They commit before updating the checkout. If a write refuses
a local change, inspect the reported path in the bureaucracy repo. Use
`git status --short -- PATH`, `git diff -- PATH` and `git diff --cached -- PATH`
to see the local work. Preserve and reconcile it before retrying. If MoE
reports an index flag, inspect it with `git ls-files -v -- PATH`. A
`skip-worktree` or `assume-unchanged` flag blocks the write even when all
three copies agree.

For a Git conversion refusal, check `git check-attr --all -- PATH` and
`git config --show-origin --get core.autocrlf` for settings that would transform
the bytes. Journal paths require Git to store the exact bytes supplied. Resolve
the conversion for the reported path before retrying.

When a turn returns with a missing or empty canvas, it still fails: MoE saves
its prompt, available transcript, and execution result in an immutable
`diagnostics/<stage>/<attempt-id>/` directory under the run on main. Codex
headless attempts also save raw `stdout-codex.jsonl` and `stderr-codex.log`,
with capture errors recorded in `failure.json`. Raw streams are captured to
private scratch files while live progress and stderr continue; scratch files are
removed after successful turns or archival. These diagnostic commits never
satisfy a stage. The log command shows the latest saved failure until a later
normal turn supersedes it, using journal order rather than timestamps. Older
attempts remain in Git after retries and session cleanup. If archival fails,
stderr names the surviving worktree and raw capture directory holding the
evidence. Other unsuccessful turns retain their raw capture directory and print
its path.

On Linux, GC inventories both `.moe/clones/` and `.moe/clone-reclamation/`.
Entries with invalid project or run names, such as `.claude`, are skipped and
left untouched, including with `--apply`; invalid project entries are never
traversed. Each skipped entry emits a stderr warning with its quoted full path
and whether its project or run ID was invalid. Warnings stay on stderr in text
and JSON modes; skipped entries are not JSON candidates. Skipped names alone do
not fail the command: an inventory containing only skipped names succeeds with
no candidates. Directory access/read failures and inventory-limit failures
still stop the entire scan before any candidates are processed, exiting 1;
JSON reports `inventory_failed`. Warnings already emitted remain visible.
Valid names, including unfamiliar or unregistered entries, still undergo the
existing authority, ownership and deletion checks.

A session branch reserves its entire run across documents and backends. Close
and advance refuse while any such branch remains, including interrupted or
orphaned sessions. Another run is unaffected. Quota waiting holds a reservation;
a refused quota admission removes only a fresh untouched reservation and retains
resumed work with its claim.

Run ownership is separate from the session reservation. The invocation that
opens a stage locks `.moe/run-owners/<project>/<run>.lock` until its post-turn
prompt and the continuation chosen there return. Docket rides skip an owned run;
other invocations' stage verbs, close, advance and push refuse it, and sync
defers it. Ordinary process exit releases the lock, which never overrides a
surviving session branch. A run shell, including entry through a claimed named
workspace, owns it exclusively. Its Linux supervisor retains the guard through
background, detached and adopted descendants and preserves the shell's exit
status. An unfinished durable start blocks stages, mutation and collection even
when the lock is free. Shells publish `shell running` and `waiting for shell
jobs`; exiting a shell starts no workflow continuation.

A proven transition to closed, merged or promoted in the canonical journal makes
the private run clone immediately disposable. This includes tracked edits,
untracked or ignored files, stashes, unfinished Git operations and unique local
Git history. GC reports `closed_disposable`, `merged_disposable` or
`promoted_disposable` for these transitions and `pending_removal` when resuming
an authorized attempt. Nonterminal runs, including pushed and interrupted runs,
remain indefinitely. All disposal requires valid lifetime, generation, session,
resource and path evidence. Missing or unprovable journal history holds the
clone. GC never closes or abandons a run.

Moving an active run from its private clone to a named workspace requires clean
local contents and independent canonical preservation of every available Git
object, including reflog-only and unreachable objects. Actual tracked bytes
must match retained blobs without content filters, so converted line endings or
expanded ident strings can hold a rebind. Inventory bounds, nested repositories
and special files can also hold a rebind before teardown.

Per-run setup retains original cache bytes and ordered hook digests outside the
clone. Terminal status commits before cleanup, so a failed close commit leaves
its environment intact. After a committed merge or no-ship close, a push
cascade reports the completed outcome and the cleanup error on separate lines.
Both standalone push and the cascade exit 1 when cleanup fails. If teardown
recorded a nonzero exit, fix the reported cause and run
`moe clone gc --apply <project>/<run>`. If teardown left an intent without a
completion receipt, use the run ID from the cleanup report in each step below.

1. Stop any processes still using the clone or its resources, including shells
   and their descendants.
2. From an interactive terminal on the host, run
   `moe clone recover <project>/<run>` and type `<project>/<run> stopped` when
   prompted.
3. When recovery reports `clone retained`, run
   `moe clone gc --apply <project>/<run>`. Look for `removed` on the run's
   output line. A `held` result leaves cleanup pending.

MoE records successful teardown before clearing its cache and retries cache
clearance without rerunning hooks. Recovery can repair active refresh debt
without closing the run. Named workspaces keep their existing warm lifecycle.

For disposable clones, the collector checks the Linux mount table for nested
mounts before teardown and visits the contents only to delete them. Nested
repositories and special files go with the clone. Deletion uses descriptor and
mount checks inside the authorized private quarantine, leaving symlink targets
and mounted contents outside its reach. Interrupted removal stays discoverable
even without a live clone path, and pending removal blocks recreation. Existing
version-1 disposal receipts resume in place when their journal and generation
evidence still match. Recovery receipts under `.moe/clone-reclamation/` and
named-shell lifetime records under `.moe/run-shells/` remain permanently.
Unsupported platforms hold unattended deletion; there is no force option,
recursive pathname fallback, Docker cleanup or permission repair.

The first Ctrl-C stops forward work and unwinds through commit and cleanup,
then releases ownership and exits 130 without cascading. A second Ctrl-C may
force exit. Rerunning the same stage can immediately resume a matching released
claim. A crash without release still requires proof that the previous owner is
gone: same host and PID namespace, dead process, and a heartbeat older than ten
minutes. Fresh crashes wait; live unreleased, missing, unreadable, mismatched
or foreign claims refuse takeover. Do not delete claims to bypass these checks.

Use `moe run diagnose <project>/<run>` to read stage, gate, input, control,
owner, launch and recovery evidence together. `moe session list --evidence`
adds inspection revisions, unlanded commits and local changes to the session
list. Filter it with `--run <project>/<run>`. Pass the branch and revision to
`moe session abandon <branch> --revision SHA` or
`moe session resolve <branch> --revision SHA`. Both commands check the run guard
and compare the branch, checkout contents and Git index with the inspection.
Abandon and unlanded resolve require a matching claim that proves the owner
stopped. Inspect and preserve unfinished work before either; listing alone
establishes no permission to discard it. Inspect again after any change.

Session GC, `moe session gc` or the heartbeat's, collects registered sessions on
terminal or missing runs or projects, and branches without worktrees. A present
claim must name that exact branch and prove its owner dead, whether machine or
operator; unreadable, malformed, mismatched or uncertain claims hold the session
for inspection, even on terminal runs, and a released claim still needs death
proof. Use `moe session gc <project>/<run>` to collect only attributable orphans
for that run. `moe session list` shows held branches too; a branch without a
registered worktree appears as `(no registered worktree)`, and reported paths
describe Git's registrations, not directory health. Resolve can clean up a
landed branch without a worktree; an unlanded branch needs a restored worktree
before resolve can land it.

An interrupted close records its validated tip before merging. Retry finishes
cleanup if that exact tip already landed, even if main has advanced. For older
sessions without a close receipt, resolve can clean up a branch whose entire tip
is contained in main. It starts no agent or next stage. Resolve can land a
checkout whose only local files are untracked under `.codex/`. It retains
that directory, including generated skills and any local edits within it.
For other local changes, including ignored files, resolve identifies the
path to preserve before retrying. Retained directories and unreadable
residual trees have a printed path under `.moe/session-recovery/`, outside
automatic collection.

If a stage reports `session: incomplete setup`, inspect the exact branch with
`moe session list --evidence`. When the inspection establishes a stopped owner
and you choose to discard the work, use the reported branch and revision to
abandon it before retrying the stage.

Each workflow stage document keeps its latest session per backend. On Claude,
switching backends and returning resumes that session, and changing its model
keeps it. Codex starts a fresh session for every stage launch because Codex
fixes instructions at session creation. The canvas carries the work across
Codex launches and between backends. Headless stages start fresh on both
backends and replace only their backend's latest session ID. The shared MoE
conversation can resume a compatible session from a completed reply.

Stage logic can recover orphaned Claude sessions from the Claude cache or an
identity-matching mirror. Missing history starts a fresh conversation with a
notice. Malformed or conflicting mirror identity stops the turn before launch
when recovery needs that mirror.

### Rex Server Replacement

When the Rex server that started a job is replaced,
[serve](#the-server-moe-serve) holds the job rather than guess its outcome. A
restarted Rex server restores each block with a fresh shell, so the shell's exit
proves nothing about the original job. Settle each held job by its kind.

- **A held heartbeat ride.** `/serve` and the heartbeat log name its block.
  Confirm independently that the original job stopped, remove that block's
  label in Rex, and restart serve.
- **An unresolved chat handoff.** Stop serve, keep the run idle and
  unreserved, take the launch's last event `sequence` from `moe run
  diagnose`, and confirm the original job can no longer run. Then run:

  ```sh
  moe serve resolve-rex <project>/<run> <launch-id> --through <sequence> --confirm-stopped "<basis>"
  ```

  It records the launch as `stopped, exit unknown`, starts nothing and never
  calls Rex. An exact retry changes nothing. A new request can then target the
  run.

### After An Upgrade

These notes apply only to state or processes left by an older MoE binary.

Summaries from the original outside-activity template remain readable on their
run pages. To appear as an outside summary in Activity, a run needs the
outside-activity association in its chore definition when it opens. Copying the
prompt or using the same slug cannot recover the earlier entries. See
[Project Activity](workflows.md#project-activity) to set up future summaries with
the current template.

Serve binds each Rex job to the server instance that started it. Before
replacing serve, let its Rex rides and chat handoffs finish: a job an older
serve started carries no instance, so the new serve holds a ride's slot and
leaves a handoff `launch status unknown`. [Rex Server
Replacement](#rex-server-replacement) says how to settle each. Keep older MoE
binaries off a journal the new one has written: launch records now carry the
instance and session, a stop the operator confirmed and a Rex exit without a
code (`exited_without_code`), which a strict older reader refuses.

Docket membership changes made before the journal started recording docket
trailers have unknown history. An eligible legacy run may be admitted by a
passing review when its prior removal has no receipt.

Ideas are runs now. Closed and promoted ideas stay as records; closed ones list
under Closed. `moe idea new`, `edit`, `list`, `move`, `close`, `reopen`, `cat`
and `log`, `moe sdlc new --from-idea`, the web `/idea/new` form and the
conversation's `open_idea` and `idea_promote` are gone, with no alias: use `moe
sdlc new --park`, `moe sdlc edit`, `moe run list --backlog`, `moe run move`,
`moe sdlc close`, `moe sdlc reopen`, `moe sdlc cat` and `moe sdlc log`,
`/run/new` and `open_run`. `moe idea convert`, which turned the open ideas left
by that change into parked sdlc runs, is gone too: a bureaucracy that still has
open ideas must run it with a binary from before its removal first.

`moe sdlc new` always opens a run with a brief, so a script that ran it bare
without a terminal is now refused; [SDLC](workflows.md#sdlc) says what to pass.
A run opened bare before the upgrade keeps working; its run page links the empty
Design canvas under **Stages**, where **Edit brief** writes its first brief.
Closed and merged rows no longer end in `· reopen?`; the run page's **Reopen**
is the action, and `moe sdlc reopen` is unchanged.

Backlog groups no longer nest. A `backlog.md` with a `## Subgroup` heading reads
as malformed: the Board and `moe backlog` show its line error and the flat list,
and nothing arranges it until `moe backlog edit` opens the file as written for
you to make each subgroup a `#` group or fold its runs into one. `--subgroup` on
`moe backlog docket` and `moe docket rm` is gone, and the conversation's
matching `subgroup` fields are refused. The rows in `moe run state` JSON no
longer carry `Subgroup`, so a script that reads it should read `Group` alone. A
Board page loaded before the upgrade that posts a subgroup action is refused
with nothing written; reload it.

`moe ui` is gone, with no alias: use the web UI (`moe serve`). A
`.moe/ui-drafts/` directory left by its chat drafts is safe to delete.

`moe input answer` is gone: `moe input add <project>/<run>` answers a run that
is waiting for input.

The conversation's tools take a run as one `run` argument, `<project>/<run>`,
and refuse the separate `project` and `run` or `slug` they took before. A chat
session started on an older binary starts a fresh model session; its history
and receipts stay readable. See
[MoE Conversation](workflows.md#moe-conversation).

`moe control park` and the run page's Park button are gone, with no alias:
pause is the control that stops a run. A run page loaded before the upgrade
that still posts Park is refused; reload it. A `control.json` that still
carries a park request reads as malformed, and a malformed record refuses motion
on its run. Delete that request's entry from
`projects/<project>/runs/<run>/control.json` and commit.

The expiring `serve-pause.json` and `agent-default.json` records are ignored:
rides run and agents follow the stylesheet until you set them again with `moe
serve pause` or `moe agent`. Remove either file with `git rm` and commit if it
is still tracked.

If a registered project's `remote` is a relative local path, operations that
contact that remote refuse. Verify the intended repository, then update
`remote` in `projects/<id>/project.json` to its Git URL or absolute path. If
`.gitmodules` also contains a relative local path for that project, update its
URL to the same endpoint and run
`git submodule sync -- projects/<id>/src` to refresh local Git configuration.
Commit the updated registration before retrying.

Restart serve after upgrading to use the shared [MoE
conversation](workflows.md#moe-conversation). It has its own history and
replaces `moe chat new`, `moe chat chat` and `moe pulse note`.

To repair a saved conversation link, change the path from `/moe` to `/chat`
and keep the query string. For example, `/moe?turn=ID` becomes `/chat?turn=ID`
and opens the same exchange.

Use `moe chat cat <project>/<run>` to read a historical project chat canvas or
`moe chat log <project>/<run>` to read its transcript. Close is still available
for those runs. To give a run input, use `moe input add <project>/<run>`.

The pulse, project modes, idea tags and the `_cabinet` root project are gone;
the [docket](workflows.md#docket) is what the machine may start. After
upgrading, remove the root project in one commit:

```sh
git rm -r projects/_cabinet
git commit -m "Retire the _cabinet root project"
```

Its closed pulse runs and the conversation's old tracked state go with it; the
conversation starts empty, keeping its state in `conversation/` at the
bureaucracy root. Until you commit the removal, a leftover `projects/_cabinet/`
is not a project: project listing skips it and nothing can target it, while the
board and the run list keep showing its old runs. Closed pulse runs in ordinary
projects still load and render. If serve then reports
`conversation: unaccepted spool`, an old chat turn was interrupted mid-write:
stop serve, remove `.moe/conversation/spool/`, and start it again.

A `project.json` carrying `mode` still loads; the field is ignored. A project
the old mode held `paused` now starts nothing because nothing of it is on the
docket. Ideas tagged for the pulse, including design-only ones, are parked sdlc
runs with ignored tags; put the ones you want worked on the docket.

Use `moe sdlc build` for implementation and verification. A run started
before build existed keeps its code and test canvases readable through
`moe sdlc cat`, `moe sdlc log`, and the web run page. Its first build turn
seeds `content/code.md` and `content/test.md` from those canvases and must
restamp both before the run can reach review.

New clones enroll under ownership before setup or agent execution. After an
upgrade, a normal stage command can encounter an existing unenrolled clone and
refuse entry before setup or agent execution. Stop all old MoE binaries, shells,
descendants and unmanaged users of that clone and its resources, then run
`moe clone recover <project>/<run>` from an interactive host terminal. Recovery
inspects and validates enrollment; malformed records, changed identities or
independent debts may still hold. After successful recovery, rerun the original
stage command. To reclaim an eligible terminal clone after recovery, run
`moe clone gc --apply <project>/<run>`.
Recorded teardown scripts that changed need separate approval of their exact
new digests against the original resource snapshot. Restore missing recorded
paths before retrying cleanup.
Mount-namespace changes require explicit host revalidation. For an enrolled
private clone with a terminal transition proved by the journal, recovery checks
confinement directly in the host mount table. Do not enable unattended apply
until old binaries and unmanaged use have been drained.

A PR pushed by an older binary has no recorded head, so the heartbeat will not
merge it. Its next `moe sdlc push` records the head.

Older MoE binaries do not take the run-owner lock. Stop active invocations of
older MoE binaries when adopting this admission policy.

If an older binary crashed mid-write, the next command refuses and names
`.moe/conversation/effect.json`; check the run it names with `git log` and
`git status`, then remove the file.

Followups, lore and twin notes are no longer filed through `followups.md`,
`feedback/lore.md` or `feedback/twin.md`; see [New runs and lore from a
turn](#new-runs-and-lore-from-a-turn). Those files in old runs stay as history
and nothing reads them, so their unchecked entries are not extracted; file any
you still want as runs by hand. `moe sdlc harvest`, `moe idea harvest`, `moe
intent harvest` and `moe chat harvest` are gone, with no alias. A blocked gate
that relied on a linked live owner, with no run filed behind it, no longer
resumes on its own when that owner settles: re-drive the design, or name the
owner on the gate.

A stylesheet rule written for an older binary can refuse at load, naming its
file and line: the backend-agnostic `model` property is gone (use `model-claude`
or `model-codex`), the retired chat selectors `chat.chat` and `.chat` are
invalid, and a selector naming sdlc's retired `code` or `test` stage names its
replacement, `build`. Rewrite the rule; it never silently selects build, because
the two retired stages' settings may have differed.

Every committed `run.json` still loads and lists, but some history on old
records is no longer read. Runs the retired pulse spawned show no lineage note
or machine mark and no spawn hop in provenance, and intents the pulse opened or
closed lose their pulse mark and closed-by note. A promoted idea no longer leads
to the run it became: no promotion hop in provenance, its slug no longer
resolves to that run, and a chore-opened idea no longer lends its chore to it. A
stage document that recorded a single session ID, from before per-backend IDs,
reads as having no session. A run a chore opened before commits carried
`MoE-Kind` shows no chore hop in provenance, and reads as opened by operator
when its open also predates `MoE-Consent`. `moe context-use` no longer reports
the pulse's sessions apart.

The ride pause in `overrides.json` is now `rides_paused`, formerly
`sweeps_paused`, with no compatibility reader. A file still carrying the old key
is a read error, so agent selection refuses and docket rides hold until you
rename the key and commit. Serve rewrites the ride fields in `serve.json` on its
next tick; a leftover `.moe/sweep-<project>` is safe to delete.

A conversation launch recorded with the retired `idea` source, from when the
conversation could start a run from an idea, no longer reads: serve refuses to
start with `conversation: identity conflicts with recorded content`. `grep -l
'"source": "idea"' conversation/launches/*.json` finds one. A launch must match
the turn that asked for it, so it cannot be edited in place; to start the
conversation over, run `git rm -r conversation`, commit, and start serve again.

A `Review stopped` question a run asked itself before questions carried a kind
is now an ordinary question: the next review turn does not take it as its own,
and a ready review does not withdraw it, so the run stays waiting for input.
Answer it with `moe input add <project>/<run>`.

A CI repair park that names its claim commit, from before claims carried an ID,
no longer settles that claim, and its reason no longer holds the PR. A failing
PR it held becomes due for another automatic repair once the backoff passes,
within the attempt limit; an older unbounded claim at the same head still holds
as spent. To keep such a PR held, take its run off the docket with `moe docket
rm <project>/<run>`.
