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

- `moe run list [--project <id>] [--workflow <name>] [--all]` prints the
  board's runs as text, for agents and scripts: one line per run,
  `<project>/<slug>`, workflow and note separated by tabs, with no header,
  colour or ages. It lists active runs newest first; `--all` adds every
  completed run after them. The notes and filters are the board's own. An
  unregistered `--project` is an error; an unknown workflow lists nothing.
  Open ideas and intents have their own `list` verbs.
- `moe run state --project <id>` reads paged board JSON. Use `--offset`
  and `--limit` to page through the rows.
- `moe run context --project <id> --area source --path README.md` reads a file
  or directory by its path relative to the project's source root.
- `moe run journal --project <id> --run <slug>` reads original journal commit
  messages. Pass the returned cursor as `--before` to read older entries.
- `moe run diagnose <project>/<run>` reports the evidence for a run's current
  state. See [Cleanup And Recovery](#cleanup-and-recovery).
- `moe run advance <project>/<run> <stage>` marks the current, authored SDLC
  stage advanced once its gate is ready. A separate pickup starts the
  successor.
- `moe agent [codex|claude|reset]` reports or sets the global default backend,
  which holds until it is changed. Flags, persisted run bindings and
  `MOE_FORCE_AGENT` still win. Reset returns to the current stylesheet. The web
  `/serve` page, even when serve is unarmed, and `moe ui`'s `:agent` command
  offer the same control. The status describes defaults; stage banners identify
  executing backends. See [Precedence](#model-stylesheet).
- `moe ui [--project <id>] [--workflow <name>]` is the dashboard as a console:
  the whole board, every completed run included, above the selected item's
  details and a console of recent outcomes. See [The
  console](#the-console-moe-ui).
- `moe serve [--addr <host[:port]>] [--port <n>] [--dynamic]` runs the moe
  server: the web UI, journal pushing, and an optional heartbeat. See [The
  server](#the-server-moe-serve).
- `moe serve pause|unpause|status` controls a global pause of new automatic
  sweeps, which holds until it is unpaused. These commands work with serve
  stopped. See [The heartbeat](workflows.md#the-heartbeat) for what a pause
  holds.
- `moe chore list|check|open|skip` lists due project chores, dry-runs a chore
  definition, opens the run a due chore configures, or clears a due chore until
  it is next triggered. `moe chore new|edit|rm` registers, changes or removes
  a definition; see [Chore definitions](#chore-definitions).
- `moe control show <project>/<run>` prints a stageful run's live owner,
  phase, hold and request log. It submits nothing.
- `moe control pause|handoff|park|finish|resume [--id <id>] <project>/<run>`
  steers a stageful run at its next boundary: pause and handoff hold it until an
  explicit resume; park has the current owner yield once; finish ships it with
  `!!`; resume releases a hold and starts nothing. A retry with the same `--id`
  reads back the first outcome. See [Seeing and steering a running
  run](workflows.md#seeing-and-steering-a-running-run).
- `moe control hold-merge [--reason <reason>] [--id <id>] <project>/<run>`
  holds automatic merge for a pushed SDLC run with a recorded PR.
  `moe control release-merge [--hold-id <hold-id>] [--id <id>] <project>/<run>`
  releases the hold. Use the same `--id` to read back a recorded request.
  See [Project mode and ship route](workflows.md#project-mode-and-ship-route).
- `moe input add <project>/<run> [text ...]` sends
  [prose](workflows.md#prose-both-directions) to a run. Omit the text to read
  from stdin. The next successful agent turn receives the note verbatim, once.
  The note stays on the run page as history, and the turn's canvas carries
  durable direction forward. `moe input answer [--question-id N] <project>/<run>
  [text ...]` answers the run's open question. Use the ID from the open
  question in `moe run diagnose <project>/<run>` to require that exact question.
  `moe input list [project]` shows open questions followed by inputs awaiting
  pickup, oldest first within each group.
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

Both `cat` and `log` require a stage for `sdlc` and `pulse`. For example,
`moe pulse cat _cabinet/@latest pulse` needs the final `pulse`. For `idea`,
`intent` and historical `chat`, the stage defaults to the workflow's document.
Use `<project>/@latest` with either verb to select the run with the most
recent journal activity in that project and workflow.

### Project And Run Management

- `moe init [--remote <url>] [dir]` creates a bureaucracy in the explicit
  directory, otherwise `$MOE_HOME` if set, otherwise the current directory.
- `moe project add <repo-url>` registers a target project with `merge` as its
  ship route. Supply a Git remote URL (including SCP-style SSH) or an absolute
  local repository path.
- `moe project list` lists registered projects with their mode and ship route.
- `moe project mode <id> [paused|auto]` reads or sets a project's mode, the
  standing cap on what the heartbeat may start there. See [Project Mode And Ship
  Route](#project-mode-and-ship-route).
- `moe project ship <id> [pr|merge]` reads or sets how a finished run lands in
  the project. See [Project Mode And Ship Route](#project-mode-and-ship-route).
- `moe project remove <id>` unregisters a project when no named workspaces
  remain.
- `moe lore` and `moe knowledge` each offer `list`, `search`, `read`, `add` and
  `edit`. See [Knowledge topics](#knowledge-topics) for both command groups.
- `moe sync` explicitly reconciles bureaucracy history, pushed runs, and
  project submodule pointers. Stage opens also pull bureaucracy history. If
  that pull leaves a rebase paused on a conflict, a headless open aborts it
  and reports the conflict. Each later open tries the pull again. Interactive
  opens and `moe sync` leave the conflict available for manual resolution.
- `moe <workflow> close <project>/<run>` closes a run; for `sdlc` it abandons
  the run instead of shipping it through `sdlc push`. Harvest reads the
  followups and feedback files as they are; no editor opens. Capture workflows
  (`idea` and `intent`) skip harvesting.

### Workflows

- `moe sdlc new|design|build|review|push|close|harvest|shell|reopen|cat|log`
  drives designed code work.
- `moe chat cat|log` reads historical project chats. See [After An
  Upgrade](#after-an-upgrade) for the retired verbs.
- `moe idea new|edit|close|list|move|tag|untag|reopen|cat|log|harvest` manages
  backlog notes. `tag` stamps the workflow tag that licenses a pulse to start
  the idea (`untag` clears it), and `tag --design-only` narrows that licence to
  one design turn before the run holds; untagged ideas are operator-only.
  `moe idea list [--project <id>]` prints every open idea as `<project>/<slug>`,
  sorted; `--project` narrows it to one project.
- `moe intent new|edit|close|reopen|runs|list|cat|log|harvest` manages
  intents: standing direction and goals. `runs` lists the work linked to one,
  and `reopen` undoes a close, the pulse's included, with links intact.
  `moe intent list [--project <id>]` prints open intents the same way.
- `moe pulse new|close|cat|log` runs and inspects the bureaucracy's one survey.
  It lives in the `_cabinet` root project and takes no project argument. The
  survey is read-only; opening due chore runs does not execute their stages.
  `moe pulse new --dynamic` rides the one run the survey names as `next`, which
  may be a CI repair on an existing pushed PR. Without `--dynamic`, nothing
  starts. [The server](#the-server-moe-serve) describes how the heartbeat calls
  it and reads its exit status.

`moe <workflow> harvest <project>/<run>` is available for `sdlc`, `idea`,
`intent` and historical `chat`. It re-runs extraction from `followups.md`,
`feedback/lore.md` and `feedback/twin.md` into ideas, `lore/` and twin-edit
ideas respectively, without closing the run. Use it to retry an incomplete
harvest or pick up captures regenerated after closure. To collect filings
from an interrupted survey, follow the [pulse close
instructions](workflows.md#pulse).

Every successful stage turn harvests all three files when it ends: SDLC design,
build and review turns (even when the gate stays blocked), CI repair and
hook-failure turns, and conversational sessions (`moe idea edit --chat`,
`moe intent edit --chat`). A project-document fix turn does not
harvest; its outer turn does. Failed and refused turns extract nothing. No
harvest opens an editor, and a terminal transition harvests again as a
backstop. A tagged followup becomes an idea the pulse may start; an untagged
one becomes an idea only the operator promotes.

Every followup extraction uses a journal receipt (`MoE-Followup-Key`) keyed by
source project/run and target project/original slug. Retry reuses the original
idea after promotion or closure, including a collision-allocated name. Without
a receipt, one exact or dated live owner is linked without changing its tag or
contents; multiple owners fail for explicit triage. A checked line means
extracted, never completed. Title/body edits do not request another
extraction; use another slug for a separate request. Twin notes and lore have
no receipt.

A design can file a prerequisite and resume when it settles; [Proposed work and
the next run](workflows.md#proposed-work-and-the-next-run) has the rules.

### Project Mode And Ship Route

`moe project mode <id>` displays the project's current mode. Add a final value
to change the standing cap on what the heartbeat may start in that project.

- `paused` — the survey leaves the project alone and a pick there starts
  nothing. Pushed runs whose PRs merge or close still [flip on the
  heartbeat](workflows.md#the-heartbeat).
- `auto` — the default: a pick starts whenever it clears the floor, and on the
  `pr` route the heartbeat [merges a green owned
  PR](workflows.md#project-mode-and-ship-route).

The mode is stored in `projects/<id>/project.json` (absent means `auto`; any
other stored value reads as `paused`). Change it on the project hub; the
Projects index only shows it as a badge. [Project mode and ship
route](workflows.md#project-mode-and-ship-route) explains the mode's effect on
the heartbeat.

`moe project ship <id>` displays the project's current ship route. Add a final
value to change how a finished run lands in the project.

- `pr` — push `moe/<run>`, open (or re-use) a PR, mark the run `pushed`, and
  keep the sandbox until the PR merges. In an `auto` project the heartbeat
  merges it once its checks pass. `moe sync`'s reconcile, or the next pulse's,
  flips it to merged or closed on its own.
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

## The Console (moe ui)

`moe ui [--project <id>] [--workflow <name>]` is the dashboard as a console: the
whole board, every completed run included, above the selected item's details and
a console of recent outcomes. It needs a terminal on stdout (Linux or macOS) and
restores it on every exit; quitting mid-save waits for and prints that save's
outcome. The console retains 100 events in memory, with bounded, labelled
message truncation; it never logs note or capture bodies.

Type `:moe` for the full shared conversation, independent of board filters.
In the composer, Enter adds a line and Ctrl-S sends. Tab switches between
history and the composer. Ctrl-T stops the reply, and Escape returns to the
board without cancelling work. In history, `e` loads earlier turns, `d` opens
the event index, `o` reads the original, `n` reads the next original chunk,
Enter expands details, and End follows new output.

For an unconfirmed send, Ctrl-S retries the original. Ctrl-X opens a
confirmation to discard the local retry. Press `y` to discard or Escape to
keep it. Drafts and pending retries survive terminal restarts on the same
device in `.moe/ui-drafts/`. See [MoE
conversation](workflows.md#moe-conversation) for how retries and drafts behave.

Arrows or `j`/`k` select; `Tab` / `Shift-Tab` cycle board, details and console.
A heavy, bright amber pane heading identifies where keys go; without color the
heavy rule remains. The selected target retains its `>` marker. In the console,
arrows, page keys and Home scroll history; End follows new messages. `?` lists
keys. Moving to the first board item reveals the section headings above it. A
board heading's `lines … of …` counts scrollable display lines (including
headings and blanks), not runs.

The shared dash banner stays visible, its clock at the right edge. The
activity chart is pinned above the scrolling board when it fits and collapses
on short or narrow terminals. Resizing restores it. Each column counts
distinct runs active on one UTC day, with today on the right. The chart shows
the newest days that fit the board column, up to 365. The caption gives the
visible window and its peak. Bars are scaled to that peak, so widening the
board can bring a busier day into view and make today's bar look smaller. An
all-zero window reads `(quiet)`. While a run has an open session, today's bar
wears a star that twinkles every 500 ms from cached frames, without scans,
socket reads or status reports. Nothing else on the board moves, and an idle
board does not repaint. Pane separators have a blank row on either side, and
the console shows six message rows even on short terminals. The minimum
terminal size is 40 columns by 20 rows.

Runs update as their owners publish. The 3s refresh also checks for changes.
A lost owner's facts stay visible, labelled stale. The board opens with a
PULSE section showing serve's armed state, uptime, next sweep, global pause and
last pulse run. [The heartbeat](workflows.md#the-heartbeat) describes the
status line.

`n` writes a note to the selected run or idea, `a` answers its open question,
`e` edits an open idea or intent, and `t` reveals the run's existing Rex
terminal. On an open idea, `g` sets the SDLC licence, `d` sets design only, and
`u` clears either licence. Repeating a setting leaves it unchanged and creates
no extra commit. Setting a licence launches nothing; a later sweep may pick up a
tagged idea. These keys keep the selection and work from any pane in normal
navigation; in editors and the command line they remain text.

`:` opens a closed command line — `pause|handoff|park|finish|resume` and
`hold-merge [reason]` / `release-merge` for the selected run, `moe`, `new-idea
<project>/<slug>`, `new-intent <project>/<slug>`, `edit`, `close`, `tag-sdlc`,
`tag-design`, `untag`, the chore commands below, `agent`, `serve`, `terminal`,
`help` and `quit` — never a shell. These go through the same writers as `moe
input`, `moe control` and `moe idea|intent`, so they mean the same thing: a note
reaches the run's next prompt, resume and tagging start nothing, and only
submitting `finish` ships. The merge holds are the [PR
hold](workflows.md#project-mode-and-ship-route) `moe control` sets. `:serve
pause`, `:serve unpause` and `:serve status` control the global pause without a
selected run.

In the command prompt, Tab completes command names and cycles matches in lexical
order; Shift-Tab cycles backward. Type a space before arguments; Enter submits.
`new-i` matches `new-idea|new-intent` and `tag-` matches `tag-design|tag-sdlc`.
`agent` completes `codex`, `claude` and `reset`, and `serve` completes `pause`,
`unpause` and `status`; other values are typed in full. Completion replaces the
word at the cursor, preserves surrounding text and starts no work. For example,
`:new-i<Tab> p/example` becomes `:new-idea p/example`.

Use `:new-idea <project>/<slug>` or `:new-intent <project>/<slug>` to open a
capture draft. Creation requires a lowercase slug using letters, digits and
hyphens, e.g. `:new-idea p/my-idea`; uppercase is refused before a draft opens.
The draft names its target even on an empty or filtered board. Text is edited
inline (`Ctrl-S` saves, `Esc` keeps the draft, `Ctrl-X` discards); nothing is
created until Ctrl-S. In multiline editors, Enter or Shift+Enter inserts a
newline. Alt-Backspace or Ctrl-W deletes the previous word; Alt-Left/Right or
Alt-b/f moves by whitespace-delimited words, including newlines, so project/run
tokens stay together. Saving an idea offers save only, save and tag sdlc, or
save and tag design-only. An edit refuses to overwrite a canvas someone else
changed meanwhile.

The Console heading quietly labels a set global default when space allows.
`:agent codex` or `:agent claude` makes that backend the default until changed;
`:agent reset` returns to the current stylesheet, and `:agent` shows full status
at every width. These work without a selected row, serve or Rex. Status
refreshes with the normal three-second discovery pass.

`/` opens temporary board search from any pane. Type a case-insensitive literal
substring of `project/run`; surrounding spaces are ignored. Search covers all
selectable rows within the current filters, including off-screen rows, captures,
completed items, chores and kept drafts. It preserves board order and groups:
`*` marks matches, and `>` marks the selected match. Up/Down step through
matching occurrences without wrapping. Enter accepts the selection and returns
to board navigation without taking an action; Esc or Ctrl-C cancels and restores
the previous selection, pane and scroll positions against the latest board. An
empty query includes all items without match marks. `No matches` clears the
preview; edit or cancel to recover. Query editing uses the single-line editor,
including word keys and literal paste (newlines become spaces). Printable
shortcuts remain text; Tab, page and save/discard keys have no search action.
Search covers labels, not titles or bodies. The footer shows the query, cursor,
position/count and hints. Ctrl-L redraws and Ctrl-Z suspends. In editors and the
command line, `/` remains text.

On a CHORES row, `e` (or `:edit`) opens the chore's definition in the text form
described under [Chore definitions](#chore-definitions) and `Ctrl-S` saves it,
refusing if the definition changed meanwhile. `:new-chore <project>/<name>`
opens a blank form and adds the chore on save. `:delete` asks, then removes the
definition. `o` (or `:open`) opens the chore's run now, ahead of its schedule,
and selects it without starting an agent.

Closed ideas and intents remain selectable with their full capture text
scrollable in the details. Closed intents appear under `COMPLETED` like any
other finished work; inspection remains available after discarding a draft or
restarting the console. Closed captures accept no new edits.

Saved input appears in the selected run or idea's details: notes, open questions
and answered pairs. Notes and answered pairs are labelled `pending` or
`delivered to <stage>`. Focus details with Tab and scroll with arrows or page
keys. Saved history remains readable after delivery, console restart and
completion; completed items remain available for inspection only.

Close and discard confirmations show their question on a separate screen,
independent of console history. Press `y` to accept or `Esc` to cancel; arrows,
page keys, Home and End scroll long questions.

In a Rex terminal, UI reports live sweeps, outstanding operator questions,
control state and observation health through OSC 7501. Activity and questions
follow the board filters; health explicitly includes serve-wide failures. An
open session does not prove an agent is thinking, and a question does not stop
its run. Reports update only when their content changes and clear on orderly
exit. They require UI to keep running; restarting it clears its report subtree
and reseeds current state. Nested tmux/screen terminals and serve children do
not emit reports. These are current observations, not an event feed or a
complete account of stage failures.

The UI board carries no service rows. Cooling, failed or quota-deferred projects
and host/origin errors are logged once to the Console, with clock times, when
they appear or change; the banner's `N failing` count and push item are the
standing signal. For routine `sweeping` status and standing detail, use the web
`/serve` page.

## The Server (moe serve)

`moe serve [--addr <host[:port]>] [--port <n>] [--dynamic]` runs the moe server:
the web UI, journal pushing, and an optional heartbeat. It binds to
`127.0.0.1:4242` by default; `--port` is ignored when `--addr` includes a port.
Beyond runs and canvases, its read-only surface browses lore, a projects index
with per-project hubs, project knowledge topics, twin documents, the token-spend
report at `/usage`, and a dashboard.

Every web page shares one side nav: Chat, the Board, Input with its open
count, projects, the library, usage, and serve's status and clock at the
foot, with a search field (`/` focuses it) over runs, ideas, intents, chores,
projects, lore, knowledge and twin docs. Settings sit on the page they govern:
the agent default and the automatic-sweeps switch on `/serve`, mode and ship
on each project hub. Pages update while visible over one change-signal stream
at `/events`, re-reading their own content when the board or chat moves.
A visible page also refreshes when its stream recovers from a connection
error. A region you are typing or selecting in waits until you leave it. Every
control is a plain form, so the pages work without JavaScript.

Ordinary capture and control forms commit to the journal. See [MoE
Conversation](workflows.md#moe-conversation) for what you can ask MoE to do.
Whoever can reach the listener can steer the machine, so the listener's reach
is the authorization boundary.

Separately from all that, and armed or not, serve drains the bureaucracy's local
main to origin every couple of seconds; this does not ship a project's code
branch. Journal verbs commit and return; the push is serve's. With no serve
running, commits sit on local main until `moe sync` or the next serve start
takes them — `git status` in the bureaucracy says how many are waiting, and
serve's log carries any push failure.

`--dynamic` (or a non-empty `MOE_SERVE_DYNAMIC`) starts the resident
heartbeat. See [The heartbeat](workflows.md#the-heartbeat) for how it admits
and schedules sweeps.

When automatic sweeps or the conversation are enabled, serve looks for a local
Rex server. With a usable server, serve hosts sweeps and explicit handoffs in
a Rex session named `moe`. The first sweep or handoff that needs the session
creates it. The Rex client can open that session. Run `moe ui` wherever you
like. Session creation runs a bootstrap, and serve records the session
identity before launching a job. The sweep runs in that session as a block
labelled `heartbeat:_cabinet`, after the root project the pulse lives in. Such
a sweep finishes even if serve stops or crashes; an armed restart with a
usable Rex host picks it up rather than starting another, and Ctrl-C in its
block is how to stop it. After reporting an exit, serve renames the block to
`done:heartbeat:_cabinet`; `done` acknowledges reporting, including a failed
notification attempt. Successful blocks and quota deferrals close; failed
screens stay readable until the next sweep. Restart skips done blocks; the
next sweep cleans them up before launching. A crash between reporting and
renaming can still duplicate a report, and failure cooldown remains
process-local. With no recorded Rex identity and no reachable Rex server,
sweeps run on serve's own terminals and stop with it. A recorded or unreadable
identity holds new sweeps through discovery failures, even if the CLI is
missing. Serve retries discovery and adoption on each heartbeat tick,
including idle ticks, preserving known identity until replacement is recorded.
Only a valid session listing proving absence permits replacement. Session
establishment and reconciliation must succeed before sweeps. An incompatible
Rex discovery reply instead requires fixing the host and restarting serve. The
startup log, `moe ui` and `/serve` name which host is in use.

The serve status at the foot of every page's side nav opens `/serve`, which
shows the ticker's status, recent decisions and failed sweep output tails, and
holds the **Automatic sweeps** switch.

`MOE_SERVE_NOTIFY_URL` is the other env var: set it and serve POSTs a small JSON
body to that URL when a heartbeat sweep succeeds or fails, naming the sweep
(`heartbeat:_cabinet`) and whether it succeeded. Pure quota deferrals send
nothing. A sweep serve interrupted on its way down also sends nothing: an
`ok:false` there would report a failure the operator caused. A failed POST is
logged and blocks nothing.

The heartbeat runs each sweep as `moe pulse new --dynamic` with its own marker,
and reads the exit status — which describes the whole invocation, including the
ride. `moe pulse new` exits non-zero when the sweep died, concluded nothing, or
the ride failed, which drives the failure backoff. A ride that parks at a
stage's gate (the stage's turn ran and committed, but its gate still holds) is
not a failure and does not drive it, nor is a CI repair whose turns ran cleanly
and found nothing to ship (the branch still at the PR's head, or a nominated
close). A clock pulse with only quota deferrals exits 76: it neither increases
the failure streak nor clears previous failure history. Real failures take
precedence in mixed outcomes; interruption exits 130. See [Subscription quota
cooldown](#subscription-quota-cooldown) for the quota policy. The heartbeat also
passes `--emit-run <path>`: the sweep writes the run it opens there, so /serve
can link a sweep to the pulse run it minted rather than leaving the operator to
hunt the dash for a matching `pulse-*` slug. It also passes its exact owned-PR
observation through the internal `--pr-checks` argument, so a successful sweep
acknowledges what its survey saw. New actionable failures on recorded pushed PRs
can wake a sweep without a journal change, unless that head's repair attempt is
spent and no fresh note is waiting.

## Subscription Quota Cooldown

Before each top-level agent stage, including the first stage of a ride,
MoE checks the selected backend's subscription usage without running a
model turn. At 95% used, operator-invoked stages and rides wait for all
applicable blocking windows to reset, then read usage again. The wait has a
six-hour total budget per stage; a reset beyond that budget stops immediately.
Unsupported quota interfaces and malformed readings stop clearly. Transport
errors retry twice, one minute apart. While waiting, configuration is checked
once a minute. An effective backend or model change reconciles the session and
checks the new selection's quota under the original budget. This does not
increase provider polling. Explicit choices that mask a default change keep
their selection; executing agents stay put.

Heartbeat-invoked stages instead read once and yield immediately when blocked.
A survey admits before minting its run, then carries that exact selection into
its stage without a second quota read. Its deferral journals only survey
admission evidence, preserving outstanding ride obligations until a real survey
rejudges them. For rides, the pulse journals the earliest retry among deferred
roots. Both use each stage's latest blocking reset plus five seconds. If any
blocking reset is missing or past, the next ordinary tick can retry. Weekly
resets may defer for days without retaining a process. Unavailable quota,
including unresolved high model scope, refuses without transport sleeps and
uses failure backoff. Every later stage admission reads fresh quota; a retry
date never admits work on its own. A different effective backend/model on a
deferred target offers a fresh survey on the next otherwise eligible tick,
including after restart; project mode, the global pause, same-run ownership and
failure backoff still apply. Configuration errors preserve the obligation
rather than claiming a changed choice. Typed dynamic pulses keep the ordinary
wait policy.

At an interactive stage's attached terminal, `c` + Enter continues that stage
now, `a` + Enter skips checks for the rest of this invocation, and `q` + Enter
or Ctrl-C cancels. Headless and serve-hosted stages read no terminal input. Add
`--no-cooldown` anywhere before `--` in the launch command to skip checks for
the entire invocation, including its cascade and rides. For example:

```sh
moe sdlc build --no-cooldown --ship myproject/my-run
```

A quota refusal returns 75 and leaves the stage unstarted; a clock pulse with
only quota deferrals returns 76; Ctrl-C returns 130. Re-run the printed stage
command to resume an operator-invoked stage. Existing resumed work is
preserved. Five percent headroom cannot reserve quota or guarantee that a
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
per-run totals, is omitted from `BY DAY`, and is called out in the report. `moe
serve` renders the same report at `/usage`: the totals and the
workflow/stage/model table on top, a table of runs below linking to each run
page, both sortable by any column and scoped by the same `project` and `since`
filters.

`moe context-use [--project <id>] [--since <dur>] [--by-backend | --sessions]`
reads the same mirrored transcripts for which steering agents actually read:
twin docs, lore entries, the knowledge index and topics, intents, and other
runs. The default view leads with hygiene — lore entries and knowledge topics no
session in the window opened, and each twin doc's size against the codex result
cap — after a table of the share of sessions reaching each kind of context, per
backend, with the pulse apart. `--by-backend` splits that table by month and
lists named path misses; `--sessions` emits one JSON line per session for hand
review. A mention counts only when a read or search verb carries the path. A
truncated result still counts as a read and is tallied in the TRUNC column; a
not-found error naming the path is a miss, not a read. Lore is bureaucracy-wide,
so its counts cover every reader only without `--project`. `--since` defaults to
`90d`, the cadence of the `context-use-audit` chore that reads it.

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

By default every stage turn runs whatever model the backend CLI defaults to.
A **model stylesheet** — one checked-in file at the bureaucracy root,
`model-stylesheet.css` — lets you bind a model (and, optionally, a backend) to
each `(workflow, stage)` declaratively, so "design and review get the strongest
model, everything else stays cheap" takes a few rules instead of a per-command
flag.

```css
/* Retain each backend's model when switching with --agent or MOE_FORCE_AGENT. */
* { agent: codex; model-codex: gpt-6.1-sol; }

sdlc.design { model-codex: gpt-6-astra; model-claude: fable; }
sdlc.review { model-codex: gpt-6-astra; model-claude: fable; }
```

The file is checked into the bureaucracy and rides the same auto-sync as the
rest of it, so every entry point sees the same rules. A missing file means no
rules — today's behaviour. A file that fails to parse **refuses the stage turn
loudly** with the parse error rather than silently ignoring your rules. So does
one that parses but names something MoE doesn't know: a selector for an
unregistered workflow or stage, a property MoE never reads, or an `agent:` value
with no registered backend all refuse at load — with the offending line and the
set of known names — so a typo that would otherwise match nothing forever
surfaces on the next turn. Model values are the one exception (see below).

This file is global across projects, so SDLC stages don't edit it directly. A
stage proposes a change by writing a full replacement at
`projects/<p>/runs/<id>/model-stylesheet.css`, which lands with that turn's
canvas. `moe sdlc push` validates the proposal before any origin work — a sheet
that wouldn't load refuses the push — and copies it over the root file in the
commit where the run ships: the ff-merge record, the PR record when the PR
opens, or the `ship: none` close. Until then every turn, the proposing run's
included, keeps using the root file. A run closed by hand never applies its
proposal; the run copy stays as the record of what was proposed.

When a proposal uses newly supported properties, deploy a MoE binary that
understands them before running push. Older binaries reject those properties
during proposal validation and when loading the root stylesheet.

**Grammar.** CSS-ish `selector { property: value; ... }` rules plus `/* ... */`
comments. Properties:

- `agent` — the backend name (`claude` | `codex`), resolved through the same
  registry `--agent` uses.
- `model-claude`, `model-codex` — a model for the named backend. Valid suffixes
  come from the registered backend names. These properties never select an
  agent; only the resolved backend's choice is used. The old backend-agnostic
  `model` property is gone; a sheet that still uses it refuses at load with its
  line number.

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

`conversation.turn` selects the non-workflow MoE reply surface. It reads current
policy at every turn and quota recheck, below explicit emergency override and
the global agent default. Retired chat has no stage selectors; `chat.chat` and
`.chat` are invalid and never select this surface.

Highest specificity wins per property; equal specificity breaks to the last
rule in the file. Every property cascades independently: a `model-codex` rule
does not clear an inherited `model-claude` or `agent`.

A selector naming a retired stage — sdlc's `code` or `test`, both replaced by
`build` — refuses at load and names the replacement. Rewrite the rule; it never
silently selects build, because the two retired stages' settings may have
differed.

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

The global default and the [sweep pause](workflows.md#the-heartbeat) are
operator overrides, kept in one tracked root file, `overrides.json`. It holds a
`revision`, plus `"sweeps_paused": true` and `"agent": "<backend>"` only while
each is set; neither carries a time. A missing file means sweeps on and
stylesheet agents. A malformed or unreadable record refuses agent selection,
holds automatic sweeps and shows observation errors. Each change is one commit,
`Set override: agent <name|stylesheet>` or `Set override: sweeps paused|on`,
and bumps the one revision. Web and terminal controls refuse a stale revision,
so a control rendered before a change to either setting shows current state
instead. A request matching the current value makes no commit.

Reset exposes the current stylesheet. Commit hand edits to the root stylesheet
so session worktrees receive them. Subsequent turns, including cascades and
heartbeat children, read fresh policy without a serve restart; executing agents
keep their admitted backend and model. A locally known `MOE_FORCE_AGENT` is
labelled for that process only.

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
(`moe sdlc build ⇥`), plus idea slugs (including `--from-idea`) and named
workspaces. The script itself never changes as commands are added — all the
logic lives in `moe` and is best-effort, so completion stays silent outside a
bureaucracy rather than erroring.

## Hooks And Environments

Project hooks live under `projects/<project>/hooks/<event>.d/*` in the
bureaucracy:

- `dev-env.d/*` emits `KEY=VALUE` lines that MoE caches and supplies to agent
  sessions, workspace shells, and pre-push scripts. A run that commits a change
  in this directory refreshes its cache before its next stage or real push;
  unrelated hook edits leave the run's cache warm.
- `dev-env-teardown.d/*` defines disposal of its own resources and rolls back
  failed setup using collected exports. Hooks must tolerate absent or partially
  cleaned resources and exit zero only when cleanup is complete. Per-run cleanup
  uses the paths recorded when the cache was created. It runs those hooks in
  lexical order from the original worktree, with saved addresses, a five-minute
  total deadline and bounded output and descendant draining. A new hook first
  participates in cleanup for a cache created with that hook. Terminal
  preservation holds prevent teardown. Named workspace caches stay warm until
  explicit refresh or removal.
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
event in a transient sandbox without creating a run. Each clone lives at
`.moe/hook-fire/<project>/hook-fire-<unique>/sandbox`. Subsequent fires clean
only wrappers marked complete after successful dispatch. Failed/interrupted
fires and legacy scratch under `.moe/clones/` are retained for manual
inspection; this cleanup never touches run clones.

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

### Chore definitions

A chore lives at `projects/<project>/chores/<name>/`, holding a parseable
`chore.json` of scheduler scalars and a `prompt.md` seed. A valid definition
needs a nonempty `trigger`, a positive `cadence`, or a nonempty `when`.
Durations must be non-negative and fit `time.Duration`, written as strings like
`"720h"` / `"30d"`; omitted or zero `cadence` supplies no schedule, and omitted
or zero `cooldown` imposes no cooldown:

- `trigger` — path glob matched against the net changed paths of the whole PR
  or directly shipped branch. Matching uses literal filenames, including
  whitespace, and counts a changed submodule pointer at the submodule's path.
  `*` matches every merge, including an empty PR.
- `workflow` — workflow to open; defaults to `sdlc`.
- `cooldown` — minimum duration between completed chore runs.
- `cadence` — stale-by-time duration. When both `cadence` and `cooldown` are
  positive, `cadence` must be at least `cooldown`.
- `when` — a one-line prose due-condition the pulse survey judges against what
  landed. Exclusive with `trigger` and `cadence`: a chore is due mechanically or
  by judgment, not both. `cooldown` still applies.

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
moe chore new  <project>/<name> [--trigger G] [--cadence D] [--cooldown D] [--when TEXT] [--workflow W]
moe chore edit <project>/<name> [same flags]
moe chore rm   <project>/<name>
```

`new` opens `$EDITOR` on the text form below, flags prefilled. `edit` with flags
sets exactly those fields (an empty value clears one) and opens nothing; with
none it opens the editor. A refused save keeps the edited text in a temp file
and prints its path. Creation checks both definition paths for local changes,
including an untracked prompt. Move the draft aside before retrying. `rm`
removes the directory and Git history is the undo. The web chore page offers
edit (delete is on the edit page) and the project page has a `new chore` link.
`moe ui` offers the same actions on a CHORES row. An unchanged edit commits
nothing. Saving a valid new form creates the chore even if its prefilled text
is unchanged. A real edit makes a mechanical chore due ("definition changed")
unless it is cooling down. Rename with `rm` then `new`. A recreated name inherits
its history.

The text form, used by `$EDITOR` and `moe ui` (never on disk), is five
`key: value` lines, each shown even when blank, then a line that is exactly
`---`, then the prompt verbatim:

```
trigger:
cadence: 90d
cooldown: 90d
when:
workflow:
---
# context-use-audit

Prompt text, verbatim to the end of the buffer.
```

The web chore page and `moe ui` can also open a chore's run now: due-ness and
cooldown are waived, an already-open run is not. It writes the open commit and
starts no agent; a later eligible armed sweep or an explicit terminal stage
command starts work. See [The heartbeat](workflows.md#the-heartbeat) for the
scheduling guards.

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
```

For a lore add, send the prose on stdin. MoE generates the heading and
metadata from `--title` and the one-line `--applies-when`. For an edit, take
the `revision` from `moe lore read` and send the full Markdown body including
its heading. MoE carries forward the entry's existing frontmatter.

If a revision is stale, reread the affected topic, index, or lore entry and
reconcile your draft with the saved text before retrying. For refusals involving
local changes or Git conversions, see [Cleanup And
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
gitignores that file, since `pre-push` refuses to ship with any untracked file
present.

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
prompt and the continuation chosen there return. Kicks skip an owned run; other
invocations' stage verbs, close, advance and push refuse it, and sync defers it.
Ordinary process exit releases the lock, which never overrides a surviving
session branch. A run shell, including entry through a claimed named workspace,
owns it exclusively. Its Linux supervisor retains the guard through background,
detached and adopted descendants and preserves the shell's exit status. An
unfinished durable start blocks stages, mutation and collection even when the
lock is free. Shells publish `shell running` and `waiting for shell jobs`;
exiting a shell starts no workflow continuation.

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
stopped. Inspect again after any change.

Session GC skips branches with a claim that cannot prove the recorded owner
dead. A released claim still needs death proof for automatic GC. Use `moe
session gc <project>/<run>` to collect only attributable orphans for that run.
A branch without a registered worktree appears as `(no registered worktree)`.
An unlanded branch needs a restored worktree before resolve can land it.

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

### After An Upgrade

These notes apply only to state or processes left by an older MoE binary.

The expiring `serve-pause.json` and `agent-default.json` records are ignored:
sweeps run and agents follow the stylesheet until you set them again with
`moe serve pause` or `moe agent`. The next change to either setting removes both
old files in its commit.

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
`moe chat log <project>/<run>` to read its transcript. Close and harvest are
still available for those runs. Legacy pulse notes in
`projects/_cabinet/pulse-notes.json` stay inert. To leave a note for a run,
use `moe input add <project>/<run>`.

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

Older runs' scalar session IDs are adopted lazily using the selected backend's
native cache or mirror identity. The legacy value stays intact while new turns
write backend-keyed IDs in run.json. Running an older MoE binary after this
metadata migration is unsupported: it cannot preserve the new session map.

Older MoE binaries do not take the run-owner lock. Stop active invocations of
older MoE binaries when adopting this admission policy.

Safe mode is gone; a project is `paused` or `auto`. A `project.json` still
carrying `"mode": "safe"`, or any other unrecognised mode, reads as `paused`
everywhere, so nothing starts there on its own. Run `moe project mode <id>
auto` to clear it.

If an older binary crashed mid-write, the next command refuses and names
`.moe/conversation/effect.json`; check the run it names with `git log` and
`git status`, then remove the file.
