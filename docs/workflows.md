# Workflows

This page is how to drive each workflow. For what workflows, runs, canvases,
and sandboxes are, see [concepts.md](concepts.md#runs-stages-and-canvases); for
the command catalog and environment reference, see
[reference.md](reference.md).

## SDLC

Designed, reviewed, tested changes used to cost enough that the discipline got
skipped under deadline. The bet here is that agents changed the price: when
each stage is one conversation and the handoff is a canvas the next stage
reads, the full lifecycle becomes the cheap default path rather than the
ceremony you cut first. The gates earn their place too — build's evidence gate
keeps unverified work from reaching review, and `review` exists to kick work
back to `build` or `design`, not to decorate the ladder.

`moe sdlc` is the main software-development workflow:

```sh
moe sdlc new [--workspace <project>/<name>] [--agent <name>] [--seed] [--park|--ship] <project>/<slug>
moe sdlc edit <project>/<slug>
moe sdlc design [--workspace <project>/<name>] [--agent <name>] [--once | --to=<stage> | --ship] <project>/<run>
moe sdlc build  [--workspace <project>/<name>] [--agent <name>] [--once | --to=<stage> | --ship] <project>/<run>
moe sdlc review [--workspace <project>/<name>] [--agent <name>] [--once | --to=<stage> | --ship] <project>/<run>
moe sdlc push [--force] [--pr|--merge] <project>/<run>
moe sdlc shell  <project>/<run>
```

A full pass spelled out by hand:

```sh
moe sdlc new my-project/add-batch-support
moe sdlc design my-project/add-batch-support
moe sdlc build my-project/add-batch-support
moe sdlc review my-project/add-batch-support
moe sdlc push my-project/add-batch-support
```

The `new` command opens the run and writes the first files into the bureaucracy.
`design` shapes the request into a reviewable plan with a single-file template
and an explicit gate. `build` gives the agent write access inside an isolated
clone of the target project, requires it to commit the implementation there, and
has it exercise and repair the change in the same session. Build keeps two
canvases, `content/code.md` (behavior, decisions, PR draft, test plan) and
`content/test.md` (what was and wasn't verified), each with its own gate; the
run moves on only when both are stamped ready, and every build entry resets both
to blocked. `review` is the last judgment before push: an independent pass over
the diff *and* build's evidence, ending in a ship verdict — trivial zero-risk
findings (a typo, comment drift) it fixes and commits in place; anything bigger
blocks the gate and kicks the run back to build. `push` ships the branch by the
project's [ship route](#ship-route-and-merges).

Closing a run and marking a stage advanced both refuse while any session branch
remains for that run, even after its claimant dies. This applies to terminal
commands, automatic closes and stale web requests; the web returns a conflict
without changing the run. Finish or recover the session before retrying. See
[Cleanup And Recovery](reference.md#cleanup-and-recovery) for interrupted turns
and the conditions for resuming one.

A session branch lasts only as long as its stage turn. The invocation that ran
the turn keeps its own hold on the run from admission through the next-stage
prompt and whichever choice you make there. While it is held, the docket walk
holds the run, and close, advance, push and sync from anywhere
else refuse or wait: the web returns a conflict, and sync leaves the run
`pushed` for its next pass. Declining, Ctrl-D, Ctrl-C or exiting releases the
hold, so ordinary automatic pickup applies again. A crashed invocation releases
it at once, though any session branch it left still blocks as above. A prompt
whose run finished elsewhere in the meantime reports the run's current status
and launches nothing.

A run whose work landed entirely as bureaucracy commits, such as project
hooks, chores or knowledge topics, can declare `ship: none` on build's
`test.md` gate. Push closes the run without publishing it if the run branch
is absent or has zero commits ahead of the default branch tip fetched from
the registered project remote. If push finds commits ahead or cannot verify
the count, it leaves the run open and reports the reason. A malformed gate in
`test.md` stops a fresh push on either route. Fix the build gate before retrying.

The slug you type is the run's slug for life. A slug the project has already
used is refused with the next free one suggested; no date is added to a slug you
chose. `moe sdlc reopen <project>/<slug>` opens a successor to a terminal run,
useful when a closed or merged topic still has more work behind it. The prior
run stays terminal. The successor starts at design from the prior run's design
canvas, minus a valid close gate section; a missing or empty design gets a
starter naming the prior run instead. No build or review canvas carries over,
even one that nominated the close. Reopen inherits the prior run's agent and
workspace, with `--workspace`/`--no-workspace` and `--agent`/`--no-agent` to
override or clear either. The web page of a closed or merged sdlc run ends on
**Reopen**, which opens the same successor parked, inheriting what the verb's
defaults inherit, and takes you to it; nothing starts. A page loaded before
another reopen of the same run landed refuses the button; reload it to see the
successor, and reopen again from the fresh page only if you mean to.

Every run opens with a brief, its design canvas, and `moe sdlc new` needs one
with `--park` or `--ship` too. At a terminal it opens `$VISUAL` or `$EDITOR` on
a stub, the heading `# <slug>`, and opens the run with your edited body as its
brief; the editor pops only after the flags and the slug pass, and with neither
variable set nothing opens. Without a terminal, pass `--seed` with `$VISUAL` or
`$EDITOR` set to an editor that writes the brief; a script that passes neither
is refused before anything is written, and `--seed=false` cannot skip the brief.
A blank brief or the unchanged `# <slug>` heading opens nothing, and the web
**New run** form applies the same check. A few tail flags shape how the run
opens. `--park` opens the run and stops, printing the next-stage hint instead of
prompting to run the first stage. `moe sdlc new --park` is capture: a run with a
brief and nothing started, which is what the [Backlog](#backlog) holds. Opposite
`--park` sits `--ship` (= `!!`), which opens the run and cascades every stage
headless through push, then ships — fire-and-forget. `moe sdlc reopen` and `moe
chore open` also take `--park` or `--ship` with the same meaning; `--seed`
belongs to `moe sdlc new` alone. An intent has its own capture: `moe intent new`
always opens the editor and takes none of these flags (see [Intents](#intents)).

`moe sdlc edit <project>/<slug>` rewrites the brief while design is still next;
[Backlog](#backlog) says when.

### The chain prompt

When a stage ends at a terminal, MoE prints the canvas it is asking about and
then a chain prompt for the next step. Review source changes with ordinary
tools — `git diff`, an editor, a pager. A headless or `--park` stage prints
the next command instead. Case does not matter, and anything the prompt does
not recognise declines.

After design or build, the prompt asks `run now? [Y/n/x/a/b/!]`:

- `Y`, the default, runs the next stage in this terminal.
- `n` declines and leaves the run where it is.
- `a` declines but records the finished stage as advanced, so a later pickup
  starts at the next stage; nothing launches now.
- `b` goes back: after design it reopens design, and later it asks which stage
  already run to reopen.
- `x` scuttles the run: it closes it the way `moe sdlc close` does.
- `!`, `!<stage>` and `!!` cascade headless; see
  [Cascades](#cascades-the-bang-vocabulary).

After review passes, the push prompt asks `[N/x/m/p/b]`. `N`, the default,
declines, so a reflex Enter never ships. `m` ships by fast-forward merge and
`p` by PR, whatever the project's [ship route](#ship-route-and-merges). `!!`
ships through the cascade; the line under the menu labels it with the route it
will take, or for a pushed run the recorded PR it will update. `x` and `b` work
as above.

After review blocks, the prompt asks `kick back to fix? [Y/n/d/x]`. `Y`, the
default, reopens build with the blocking canvas, `d` kicks back to design, `n`
parks, and `x` scuttles the run. After the fix, MoE offers review again.

**Leaving a prompt.** At every chain prompt, Ctrl-C and Ctrl-D both decline,
whatever the default is — a `[Y/n]` gate does not run the next stage, kick
back, or close the run just because you walked away from it. Both keys decline
at `moe init`'s "commit now?" prompt too, leaving the scaffold staged. Text
typed before the Ctrl-D still counts as the answer.

### Cascades: the bang vocabulary

At the end of a stage, MoE prints a chain prompt. More bangs go further.
Every cascade is headless — the axis is *how far*, not *how*:

- `!` runs exactly the next stage headlessly and then parks at the next gate.
- `!<stage>` runs the stages before the named one headlessly and stops at its
  gate, **before** running it, without shipping.
- `!!` runs every remaining stage headlessly and ships **this run** (or
  auto-closes, for workflows without a push gate), then stops.

The cascade mode flags on `design`/`build`/`review` mirror the chain prompt's
bang vocabulary at the CLI: `--once` (= `!`) dispatches one stage headless and
parks at the next gate; `--to=<stage>` (= `!<stage>`) walks headless and stops
before the named stage; `--ship` (= `!!`) cascades headless through push and
ships this run. The three cascade flags are mutually exclusive; `--agent`
combines with them by switching the run's persisted agent before the cascade
walks the stages, so every cascaded stage runs on the switched agent.
[Precedence](reference.md#model-stylesheet) says which agent choice wins.

Each headless stage turn has 12 hours of wall-clock time. A turn that reaches
the cap is stopped, its commit carries an `MoE-Timed-Out` trailer, and the
stage fails. The cap is separate from [quota
waits](reference.md#subscription-quota-cooldown), which happen before a turn
starts, and from the one-minute limits on headless Git operations.

The bangs and the flags also work on a pushed run, to follow up on its open PR:
`moe sdlc review --ship <project>/<run>` reviews what sits in the clone and
ships it, and `moe sdlc build --ship` is the whole walk. That ship goes only to
the run's recorded PR, whatever the project's ship route: it refuses a closed,
merged or moved PR and never opens a replacement.

**Blocked gates.** `!` and `!<stage>` stop at a blocked review gate and fall
through to the [kickback prompt](#the-chain-prompt), or print a `kick back to
fix` nudge when headless.

Headless ship cascades (`!!` and serve's ship) kick back to `build` with the
blocking canvas, re-dispatch review, and repeat until review passes, the
reviewer escalates, or the run's journal holds ten review turns. To escalate,
the reviewer sets `"escalate":true` on a blocked gate and gives a short
plain-text `"reason"` naming the blocker or decision. On escalation or at the
cap, MoE parks and files a question beginning `Review stopped:`. It gives the
reviewer's reason on one line when supplied, a generic escalation reason for
older gates, or the review cap. Read the question on the run page or in `moe
input list`. Any input releases one more review turn. You can also kick the run
back by hand or close it.

Open the review canvas with `moe sdlc cat <project>/<run> review` for
supporting evidence in **Findings** and **Rounds**. **Rounds** records
each completed round's reviewed commit, blocking finding count and defect
classes.

A blocked or malformed review gate stops a fresh `moe sdlc push` on either
route, including updates to an open PR. Fix a malformed gate in review before
retrying. To ship with a valid blocked verdict for this invocation, use
`moe sdlc push --force <project>/<run>` with any explicit `--pr` or `--merge`
route choice. Run holds and pre-push checks still apply. A verified
`ship: none` close and recovery of an already-shipped record can proceed with a
blocked review.

SDLC binds the first `## Gate` section of each canvas and validates its fenced
JSON object before acting. Field names must match exactly. Unknown or repeated
keys, nulls, wrong types and invalid verdicts make the gate malformed.

Design starts with Problem, Decision, Scope, Verification and Open questions
headings, plus a fenced JSON gate initially `blocked`. The headings guide
authorship; readiness requires an explicit `ready` judgment. Every admitted
design entry resets the first gate to `blocked` while preserving existing prose,
including baked and reopened seeds. Seeding/reset alone never counts as a work
turn. A blocked, missing or malformed gate parks automatic progression at
design, including recovery overrides; resume with `moe sdlc design`. Old
gate-less unfinished designs need a design pass too. A ready verdict still needs
the ordinary work-turn and advance/successor evidence; explicit stage verbs
retain their gate bypass and prior-canvas checks.

A build that ends with either canvas unstamped parks at build on every exit —
the chain prompt, a cascade, a review kickback, a push-hook or rebase recovery,
and a CI repair alike — and names each unstamped file and why. It never kicks
back to itself; resume it with `moe sdlc build`.

**Nominated closes.** A blocked gate says "this diff isn't ready"; a stage
that concludes the *run* is moot — the change already landed, the premise
doesn't survive the code — says so instead by writing its canvas normally
and editing the existing first gate to `close` (add it below the title only
when absent). For build, either content file can nominate close; the prompt
asks for code.md. The complete format is:

````markdown
## Gate

```json
{"status":"close"}
```
````

Bare JSON is unready. In SDLC, a valid close works even with unfinished template
sections. Both the cascade and the interactive chain prompt use the same close
operation as `moe sdlc close` without asking again. The committed canvas records
the reasoning. `moe sdlc reopen` starts its successor from the run's design
canvas, not from the canvas that closed it; see [SDLC](#sdlc). A refusal before
the commit, such as lock contention or a dirty tree, warns that the run remains
open. If workspace cleanup fails after the close commits, MoE reports the run as
closed, prints the cleanup error and recovery command, and exits 1. If Git
cannot confirm the commit, MoE reports that the close needs reconciliation.

### Seeing and steering a running run

The invocation that owns a run reports its live phase during a stage, a
next-stage prompt, a ride, a CI repair or a push. The web Board and run page
fold it into one word: **Running** (working, and will carry on by itself, by
**serve** or by **operator**), **Needs you** (it cannot move until you act,
with a short reason such as `paused` or `asking to continue`), **Stopped**
(nothing runs it), or **Broken** (moe cannot tell). A [Backlog](#backlog) run
reads **Parked** and a finished run **Closed**. The stage shown is the one the owner
reports running, and hovering the word shows the whole account. `moe run list`
uses bracketed owner notes such as `[agent running build 4m ago]`, `[waiting
for operator]` and `[owned · no live status]`. `moe control show
<project>/<run>` gives the owner and generation, phase and start time, wait
reason, continuation (`prompt`, `!` or `!!`), host, parent ride, Rex block,
any hold, request log and the command to return to the last stage. An owner
that stops answering shows as unreachable. In Rex the live owner reports to
its own pane and clears its status on exit. See [Rex
Status](reference.md#rex-status).

The Board marks a stage **Blocked** after an authored turn leaves its gate
unready. The badge describes automatic advancement. Fresh templates and
ready stages parked before their successor stay quiet. A confirmed live
retry hides the previous badge until the owner returns to its next-stage
decision or exits. An unreachable owner preserves the last authored result.
Web run details and `moe control show` name the stage, gate problems and the
canvas command for the explanation.

Use these controls to steer a stageful run (SDLC today) from the terminal or
the run's web page. The web page's header keeps **Docket** or **Undocket** one
tap away, puts Advance, Pause or Resume, Hand off, Finish and Hold or Release
merge under **More**, each with a line saying what it does, and ends on one
action: **Close** while the run is open, greyed once it is pushed, and
**Reopen** once it is closed or merged (see [SDLC](#sdlc)). Every
control stays in the same place whatever the run's state; one that does not
apply now is greyed, with the reason shown under it in More and on focus or
tap for the direct controls. More opens in place without JavaScript, and Hold
merge takes an optional reason there.

```
moe control pause   moe/change-auth   # hold it once its current work settles
moe control handoff moe/change-auth   # the same hold, for you to pick up
moe control finish  moe/change-auth   # ship it (!!) from its next boundary
moe control resume  moe/change-auth   # release a hold; starts nothing
```

None of them interrupts an agent. The owner finishes the turn it is on — commit,
transcript, input stamps, any recovery that turn needs — and acts at its next
boundary: before the next stage, a gate kickback, a ship attempt, a nominated
close, or while it waits for quota or at the next-stage prompt (both wake on a
control). A yield exits 77, which a ride reads as the operator's decision: no
failure backoff. A docket ride that parks at a stage's gate is clean the same
way: the stage's turn ran and committed, and the run waits on what its canvas
says. So is a CI repair whose turns ran cleanly and found nothing to ship: the
branch still at the PR's head, or a nominated close.

**Pause and handoff hold the run** from the moment they are accepted until
an explicit resume — across rides, restarts and disconnects, and against
CI repair on a pushed run. Handoff prints the command for the last stage that
ran, e.g. `moe sdlc build moe/change-auth --agent codex`. Two ways out:
`moe control resume` (or the web's resume) releases the hold for a later
ride and starts nothing; typing that stage command at a terminal
opens the stage now, and clears the hold once it is admitted. Claude can
resume its conversation; Codex starts fresh from the canvas and current
guidance. See [Cleanup And Recovery](reference.md#cleanup-and-recovery) for
backend session behavior. Headless, machine and nested entries never clear a
hold, and a resume that loses to another owner or an unresolved session leaves
it in place.

**Finish** is `!!` for this run alone: through the same gates and ship route.
It applies at the next-stage prompt, at the next ride (widening a `!`), from the
stage after the one a running `!` ride is on, or on an open CI repair's existing
PR; it does not start an idle run. A walk through the run that fails — a ride, a
typed cascade, a stage entered on its own, or a CI repair — or a ride that meets
a blocked gate or stops short of shipping is the finish's outcome: it is
recorded as failed, not kept for a later ride. If that receipt cannot be
committed, it is kept under `.moe/control-unrecorded/` and the finish grants
nothing; the next owner records it before starting work, and yields while it
still cannot. Until then the dash, `control show`, the run page and a repeated
request report that known outcome — `[finish failed · receipt not recorded]` —
with the error that refused the commit, never as pending. A hold wins over
finish, and an applied finish whose owner died is reconciled — shipped, or
"recovery required" until a resume, never replayed.

`moe input add` starts no agent and does not clear a pause or handoff.

## MoE Conversation

Select **chat** (`/chat`) on the web dashboard. It holds one conversation across
projects through `moe serve`.

Ask about current work or a project's guidance and source. With an explicit
request in your current message, you can open a run, give a run input, skip a
named chore, record a lore or knowledge entry, or recover a stopped session.
Each request grants permission for the work you named, including putting work on
the docket or taking it off and arranging the Backlog's groups. Project
registration, standing policy changes and machine maintenance stay in the CLI.

A **design** handoff stops after design. A **build** handoff goes through build
and review and stops before push. An explicit **ship** request lets the run go
through push using the project's PR or merge route. Run holds, ownership, quota
and gates still apply. You can make these requests while automatic rides are
unarmed or paused.

To inspect a board read, open the tool call's **Details** and expand **Output**
or **Tool failed**. **Tool failed** marks that call, and MoE can still finish
its reply.

MoE's tools name a run the way the CLI does: one `run` holding
`<project>/<run>`, such as `my-project/batch-fix`, in every call and reply. A run
copied from a board read goes straight into a note or a stage request. A bare
slug, or a separate project and slug, is refused. Project filters, chores,
knowledge and lore keep their own project-scoped arguments.

Ask MoE, “Ship the batch support fix in my-project.” It can create a run or
start an existing one. The conversation can show that work started and later
report `held` if the run parks at review or exhausts its push retry. If push
succeeds on the retry, the outcome is `completed`. On the web, the receipt
carries the run's live status beside its link; follow the link for details.

On the web, Enter sends and Shift-Enter adds a line. While a reply runs and the
draft is empty, the send button becomes **Stop**; Escape does the same. For
handed-off work, use the linked run's
[controls](#seeing-and-steering-a-running-run). Use **Earlier** to load older
turns and the arrow button to return to live output. The conversation lives
only on its own page; run pages and project hubs have no chat box.

If a send is unconfirmed, retry it to send the same text with the same identity.
On the web, choose **Retry** or open **Not sent**, choose **Discard** and
confirm. The next draft survives either choice, and accepted messages stay in
history. Serve must be running to accept new messages.

See [Original MoE Exchanges](reference.md#original-moe-exchanges) to find and
read past messages and tool results, [Model
Stylesheet](reference.md#model-stylesheet) to choose the reply model, and
[After An Upgrade](reference.md#after-an-upgrade) for old project chats and
the retired root project.

## Knowledge

Background research otherwise decays into scattered chats you re-ask every few
weeks. `projects/<project>/knowledge/` exists to make the answer durable:
research once, write it down, and future runs read it as context instead of
re-earning it.

It's a plain doc tree — `index.md` as the catalog, one file per topic flat under
`topics/` — with no workflow of its own. An SDLC stage contributes knowledge
in two ways.

- **A research excursion**: an sdlc run whose design stage researches the
  question and writes the topic files, then closes mid-ladder
  (`moe sdlc close`). Build, review, and push are unnecessary for this
  excursion.
- **A ride-along**: any sdlc run that learned something durable about the
  project's domain writes it up as part of the turn. Agents are told to do this
  on their own initiative, not only when asked.

Either way the stage's per-turn commit lands the edits, and the stage refuses to
close if the turn left the tree structurally broken — a topic missing from
`index.md`, a broken relative link, an empty doc. The agent that broke the index
fixes it in the same turn. Hand edits bypass the gate; the tree is yours.

`moe serve` browses the tree. To read or write topics directly, see
[Knowledge topics](reference.md#knowledge-topics).

## Backlog

Capture has to be cheaper than the thought is fleeting, or you lose the
thought. Every piece of work is an sdlc run from the moment it is captured:
one slug that is never renamed, a brief that is its design canvas, and
nothing started. `moe sdlc new --park` captures one from the terminal without
launching an agent; the web **New run** form and the conversation's `open_run`
write the same thing. Put a parked run on the docket for the machine to take
from design, or run `moe sdlc design` on it when you want it now.

```sh
moe sdlc new --park <project>/<slug>
moe sdlc edit <project>/<slug>
moe sdlc design <project>/<slug>
moe run list --backlog [--project <id>]
moe backlog [list]
moe backlog edit
moe backlog docket <group> [--before <project>/<slug>]
moe run move <project>/<slug> <to-project>
moe sdlc close <project>/<slug>
moe sdlc reopen <project>/<slug>
```

The Backlog is derived, not stored. Every open sdlc run, in progress or pushed,
sits in exactly one place. A run on the docket shows at its docket position,
whatever else is true of it. A run off the docket that an invocation is running,
or that is waiting on your answer, sits at the top with a dash for a position.
Every other open sdlc run is in the Backlog, whatever its stage or who opened
it: a chore's run, a stopped run past design and a pushed run awaiting merge
included. Input you queued that the run has not read yet does not lift it. A
Backlog card's note leads with the first heading of the run's brief, which
search matches, above a status line with **Parked** and the stage. A pushed
run's PR link stays in that note; the [Docket](#docket) section sets it beside
the slug instead, on unranked cards too. In the text note `moe run list
--backlog` prints, the heading follows the stage. Running a stage, asking you a
question or putting the run on the docket takes it out. Open intents are
standing goals, not work, and keep their own section; see [Intents](#intents).
While an `intent edit --chat` session is open, the intent also shows at the top
as running.

### Groups

The Backlog keeps an order you choose in `backlog.md` at the bureaucracy root:
`- <project>/<slug>` bullets, `# Group` headings and one optional `> note`
line directly under a heading. Groups do not nest:

```markdown
- moe/shortcuts

# Release prep
> Small fixes from the phone walkthrough.

- moe/release-notes

# Search
- moe/search-by-title
- web/mobile-search

# Later
```

Root bullets come before the first heading. The file only orders and labels:
which runs are in the Backlog is still the rule above, so arranging it never
puts work on the docket, and a heading never starts anything. Runs with no
saved position, new captures among them, come first under **Ungrouped**,
newest first, then the saved root bullets, then each group in file order.
**Ungrouped** is that implicit root list, not a heading, so `# Ungrouped` is
refused, and so is a `##` or deeper heading, with its line. A run that is
docketed, running or asking keeps its slot while hidden, and comes back to it
when it is in the Backlog again. A run that closes or merges leaves the Backlog
at once, and its close or merge commit usually drops its bullet too. A
malformed layout survives the close as written; once the layout is well formed,
the next successful layout write drops the finished run's bullet. A heading
stays, note and all, until you remove it. A missing `backlog.md` is today's
flat list. A malformed one shows its line error and falls back to that list;
arranging waits until `moe backlog edit` repairs it. The Board, the project
hub, `moe run list`, `moe backlog` and the [MoE
conversation](#moe-conversation) read the same order.

On the Board every run is a card: its slug, **Copy** and, when it has an action,
a **⋯** menu on the first line with its age at the far edge, then its note, then
a status line. In a narrow window a slug too long for that line ends in an
ellipsis; Copy still copies all of it. [Backlog](#backlog) says where a PR link
goes. A group's header is a grip, one wide button with its name and the count of
runs placed in it, and a **⋯** menu: **Add N to Docket**, **Edit group** and
**Remove group** (**Remove group and note** when it has one). **New group** sits
beside the Backlog title. **Ungrouped** shows only while it holds a run once
there are groups. Edit group replaces the menu with the name and note fields;
Save or Enter writes both, Cancel or Escape puts them back, and the text you
typed survives a live refresh or a stale save. A note is plain text, shown as
written. Removing a group lifts its runs to the end of Ungrouped; it never
closes, starts or drops a run.

Drag a run card between cards, onto a group's header to append it there, into an
empty list, or, while Ungrouped is hidden, onto the **Ungrouped** target that
stands in for New group during the drag. A press on the card's link, Copy, **⋯**
or a form never starts a drag. Drag a group by its grip among the groups; `moe
backlog edit` reorders them too.

With JavaScript, a Backlog run's **⋯** offers **Move to…**, for keyboard and
touch, which moves the run to the end of a list, and **Add to Docket**, which
appends it to the docket; dropping its card on the docket chooses the position.
An unranked card, for a run that is running or waiting on your answer, offers
only **Add to Docket**.

Moving a run among the Ungrouped cards saves them all as root bullets first, so
the order you see is the order that stays; moving one to the end of Ungrouped
saves it as the last root bullet and leaves the unlisted runs newest first. Each
layout edit is one journal commit of `backlog.md` alone, checked against the
revision the page showed; a stale page is refused and reloads. After a change
the page returns to the run or group it changed and tints a moved run where it
landed for a moment; a change made from a menu puts focus back on its **⋯**, and
a drag leaves focus alone so the Backlog keeps refreshing. One menu or form is
open at a time, and Escape, Cancel, a second press or a click elsewhere closes
it without saving.

A group's header button folds it: its note and runs hide, and the header
stays, still a drag source and still taking a dropped run at the end of its
list. **Ungrouped** folds too. Folding is this browser's alone: it is kept in
local storage by group name, so a renamed group starts open, and it writes
nothing to the journal. A group stays folded after you file a run into it; the
page tints its header instead. Without script every list stays open.

A group is also how a set of runs goes on the docket together. Drag it by its
grip onto the Docket's entries, or choose **Add N to Docket**, and its runs
are added in reading order in one commit, with one `MoE-Docket-Added` receipt
each. N is that set, whether or not the group is folded. The set is what you
saw: if a run joined or left it since, the write is refused. Later additions
to the group are not admitted. `moe backlog docket` does the same from the
terminal, appending the set or placing it before the docket entry `--before`
names. **Ungrouped** is not a group and cannot go on the docket as a set; add
its runs one at a time with `moe docket add` or **Add to Docket**.

`moe backlog edit` opens the layout in `$VISUAL` or `$EDITOR`, the unlisted runs
first as bullets; lines starting with `//` are dropped. It checks the revision
read at open, refuses unknown and closed runs it does not already list, and
opens a malformed file as written so you can fix it. A malformed file lists
nothing, so delete a closed run's bullet as you repair it. `moe backlog` prints
what the Board shows.

`moe sdlc edit` rewrites the brief in `$VISUAL` or `$EDITOR`, and **Edit
brief**, beside the heading of the run's Design canvas page, opens the same
writer. Either works on an in-progress sdlc run while design is still its next
stage and no session holds it, on the docket or off it, including after a design
turn that ended blocked. The edit is an operator commit, not a design turn: the
run stays where it was and any docket entry stays where it is. After a blocked
design turn, the edit releases the run for one more turn; see [The
walk](#the-walk). Past design, steer the run with
[input](#prose-both-directions) instead. To sharpen a brief with an agent, run
`moe sdlc design`: that is the design stage itself.

`moe run move` is stricter. It moves an unstarted sdlc run between projects
under the same slug only when the run is off the docket, so take it off with
`moe docket rm` first. It refuses once the run has a design turn, a session or
a working tree. Preserve or commit local files under the run directory before
moving it.

Followups an agent files become parked runs in the Backlog, and a red default
branch files its own fix run. See [Feedback
Channels](concepts.md#feedback-channels).

## Intents

An **intent** is a goal: a short statement of where a project is going — a
theme, a bet, a "we're heading here" — or of an outcome larger than one run,
parked while it's relevant and closed when it's done. It is not a task: an
intent is never promoted, never executed, never handed to an agent to advance.
The operator writes the direction; review turns keep where each one stands.

```sh
moe intent new <project>/<slug>                             # park a new intent in $EDITOR
moe intent edit [--chat [--agent <name>]] <project>/<slug>  # sharpen it — intents are living docs
moe intent list [--project <id>]                            # the open intents
moe intent cat <project>/<slug>                             # dump one to stdout
moe intent log <project>/<slug>                             # read back a --chat session
moe intent runs <project>/<slug>                            # the work linked to it, by state
moe intent close <project>/<slug>                           # satisfied or abandoned (status -> closed)
moe intent reopen <project>/<slug>                          # undo a close; links stay
```

Intents are just runs in a single-stage `intent` workflow, and capture stays
cheap — `intent new` launches no agent. A project hub's `New intent` action
reaches the same capture seam from a phone or browser: it writes the intent and
returns without starting an agent. `intent edit --chat` opens an interactive
session on the intent's own document, with no project-source clone; `--agent
<name>` runs that one session on another backend without changing any stored
setting. The agent is a scribe there. It types what the conversation converges
on and asks the question that tightens the bet; it never originates direction.
The canvas body is freeform markdown: no fields, no priority, no until-date.
Parked = open.

Where intents reach the robots:

- **Stage prompts.** Every agent-facing stage on a project with open intents
  gets them between the digital twin and the lore catalog, each under a `slug —
  title` heading, framed as where the project is going. They aim the
  discretionary calls (what to propose, what to prioritise); they don't fence
  what's allowed. The rest of each entry depends on the prompt:

  | Prompt | Opening paragraph | Rest of the body | `status.md` | Canvas path |
  | --- | --- | --- | --- | --- |
  | SDLC design, build, push synthesis | Yes | No | No | Yes, with line count |
  | SDLC review | Yes | Yes | Yes | No |
  | `moe intent edit --chat` | Yes | Yes | Yes | No |

  Review reads the whole body and status because it decides which intent a run
  serves and whether that intent's standing changed. Write the opening
  paragraph as the summary: it is all design, build and push see.
- **Review.** A review turn knows what its run landed, so it keeps intents
  current. Its gate's `serves` key names the open intent the run serves,
  `{"status":"ready","serves":"moe/level-up"}`, which writes `intent` on the
  run's `run.json` in the turn's own commit; a closed or unknown intent holds
  the gate. In the same turn it may update that intent's `status.md` (plan,
  landed, blocked, needs you; a few lines, dated when it last changed), a
  companion file beside `run.json` that every reader shows under the canvas.
  The canvas stays the operator's. Two reviews that edit the same `status.md`
  both land, through the ordinary session rebase.
- **The dash.** Open intents render in a standing `INTENTS` section at the top
  of each project hub on `moe serve`, with the counts of linked work open and
  landed. The heading renders even at zero: an empty list is itself a signal
  that the robots are running unaimed. A closed intent is a finished goal and
  gets a row in the **Closed** section; the web intent page lists its linked
  work and offers reopen once it is closed.

A link follows its work to an `sdlc reopen` successor. Runs filed from a
linked run start unlinked: some serve the goal and some are tidying, and each
one's own review judges it.

## Chores

Recurring maintenance otherwise lives in your memory or in a cron job you don't
trust an agent to run unattended. A chore is standing intent instead: it turns
recurring project maintenance into a run MoE knows how to open. A chore
definition says what maintenance is due, when it becomes due, and which
workflow run to open for it. MoE evaluates chores against the journal and
`moe chore open` mints the seeded run. See [Chores, reviews and a red
branch](#chores-reviews-and-a-red-branch) for automatic openings.

A chore is a directory under `projects/<project>/chores/<name>/`; see [Chore
definitions](reference.md#chore-definitions) for its files:

    projects/my-project/chores/bump-deps/
      chore.json   # {"cadence":"720h","cooldown":"48h"}  -> due monthly, 48h cooldown
      prompt.md                                           -> the seed prompt the opened run starts from

    projects/my-project/chores/regen-docs/
      chore.json   # {"trigger":"go.mod","workflow":"sdlc"} -> due when merged work touches go.mod
      prompt.md                                            -> "Regenerate the dependency table; go.mod changed."

    projects/my-project/chores/readme-update/
      chore.json   # {"when":"a landed change altered user-facing behavior the README describes","cooldown":"7d"}
      prompt.md                                            -> "Bring README.md back in line with what shipped."

Chore conditions are mechanical, judged or one-time. Mechanical triggers
match merged paths, and cadences measure elapsed time. These conditions can
be combined, and a definition edit can also make mechanical work due. A
judged chore relies on a review's reading of the change. A one-time chore
checks a project-relative path at review. See [Chore
definitions](reference.md#chore-definitions) for the fields and validation
rules and [the docket rules](#chores-reviews-and-a-red-branch) for admission.

All registrations appear in CHORES after INTENTS at the top of each project hub
on the web. Due chores come first; the rest sort by project/name. Rows show an
open run, a local cooldown eligibility time, a due reason, `judged — review
decides`, one-time review status, or `not due`, alongside the condition or
schedule. A linked run keeps its ordinary run row. Registrations are shown
separately from active and Backlog runs.

Rows link to the chore's page and its open run. The page shows the full
condition or trigger/cadence, cooldown, last completion, cooldown eligibility,
linked run, workflow and seed prompt. `moe chore list` remains due-only and
omits review-only chores. `moe chore check` displays all families.

Manage definitions and open runs from the CLI:

```sh
moe chore new <project>/<name> [--cadence D] [--cooldown D]  # create in the editor
moe chore edit <project>/<name> [--cadence D]  # edit those fields, or open the editor with no flags
moe chore rm <project>/<name>                 # remove the definition
moe chore list [--project <p>]                # show what's due
moe chore check [--project <p>] [<project>/<chore>]  # dry-run validation and due-state
moe chore open [--now] [--park|--ship] <project>/<chore>  # open the seeded run for a due chore
moe chore skip <project>/<chore>              # record the chore as done without a run
```

[Chore definitions](reference.md#chore-definitions) covers the definition verbs,
the editor form, the web pages, what an edit makes due, and the [journaled
route](reference.md#hooks-and-environments) through an sdlc run.

`moe chore open` opens a seeded run off the docket and prints its run ID. Use that
ID with `moe docket add <project>/<run>` to queue it or `moe sdlc design
<project>/<run>` to start Design on an SDLC run. At a terminal, the usual prompt
offers to start the first stage. See [SDLC](#sdlc) for what `--park` and `--ship`
do in place of that prompt. Pass `--now` to waive the due and cooldown checks.
An already-open run still prevents another open. On the chore page, **Open now**
uses the same timing rules as `--now` and parks the run.

`moe chore skip` records the chore as done now without opening a run, and
refuses while a linked run is open; close that run instead. For recurring work,
a mechanical chore comes due again on its next trigger match, definition edit or
cadence, after any cooldown, and a judged chore's cooldown counts from the skip.
On a one-time chore the skip spends automatic admission instead; see [Chore
definitions](reference.md#chore-definitions).

### Shipped templates

The binary carries two starting points for project chores. Once installed, the
definition lives in the project's `chores/` directory and can be edited,
skipped or removed like any other.

- `seed-digital-twin` drafts a missing digital twin. A passing review installs
  it. See [Chores, reviews and a red branch](#chores-reviews-and-a-red-branch).
- `outside-activity` summarises work that reached the project's default branch
  through contributors, bots, or commits that predate project registration.
  See [Project Activity](#project-activity) to set it up.

#### Project Activity

Open **Activity** next to **Usage** on the project page. **All** shows recorded
MoE merges and published outside summaries together, in newest-first journal
order. Use **MoE merges** or **Outside activity** to filter. **Older activity**
continues from the last visible run. Open a summary's range for the full
commit IDs, source dates, a copy control, and its Design canvas.

Select **Set up outside activity** on Activity or **Outside activity** on the
new-chore form. Choose a local name, cadence and cooldown, and edit the Markdown
before adding the chore. Saving only registers the definition. For an installed
chore, use **Manage summaries** on Activity or open its registration under
**Chores** on the project hub. The CLI opens the same starting point in your
editor.

```sh
moe chore new my-project/weekly-brief --template outside-activity --cadence 14d
```

The cadence and cooldown both default to seven days. A newly installed chore
with no run history is due immediately. See [automatic
openings](#chores-reviews-and-a-red-branch) for how the chore joins a docket ride.
To open it early, use [the usual chore flags](#chores).

```sh
moe chore open --now my-project/weekly-brief
```

The shipped prompt starts at the root commit only when the history lookup
succeeds and finds no earlier summary. If the lookup succeeds and finds
summaries, the next range starts at the newest one's endpoint, including the tip
recorded by a quiet check. Reinstalling under another name keeps that boundary.
Cadence and cooldown follow the local chore name. If the newest summary has a
missing range, check its canvas at the publication revision. A failed lookup or
an unresolved gap leaves Design blocked.

The run summarises outside work by theme, updates the twin and knowledge when
needed, then closes at Design. The private journal retains published summaries
after chore removal. See [the CLI lookup and its
diagnostics](reference.md#project-activity) to read the same published history
with serve running or stopped.

## Docket

The docket is the one list of what the machine may start. It is a Markdown file
at the bureaucracy root, `docket.md`, one bullet per entry in the order you want
the work done:

```markdown
- moe/fix-red-main
- moe/change-auth-defaults
- tele/better-search
- moe/spark
```

An entry names an in-progress or pushed SDLC run as `- <project>/<slug>`, and
nothing else: the bullet is the reference. The docket stays flat: headings and
notes belong to the [Backlog's groups](#groups) and are refused here. The
machine works the list strictly from the top, one entry at a time, across
projects. You put work on the docket yourself or let the harness add it under
the [automatic filing rules](#chores-reviews-and-a-red-branch).

```sh
moe docket [list]                              # each entry with its state and why
moe docket add <project>/<slug> [--before <project>/<slug>]
moe docket rm <project>/<slug> [--group <name> [--before <project>/<slug>]]
moe docket edit                                # the whole file in $EDITOR, applied as one write
moe docket ride                                # the clock's step, by hand
```

`moe docket add` appends a new entry, or with `--before` moves an entry ahead
of another. Adding an entry already there without `--before` changes nothing
and makes no commit. Each change writes one journal commit. Saving from the
web or the editor checks the docket hash seen at open and refuses a stale edit.

`moe docket rm` takes an entry off, and the run returns to its saved Backlog
position; a running or asking run stays at the top, unranked, until the
[Backlog](#backlog) rule takes it. With `--group` it also files the run under
that Backlog heading in the same commit, as dragging a numbered entry into the
Backlog does on the Board; `--group Ungrouped` names the list under no heading.
There `--before` names a run in the destination list, unlike `moe backlog
docket`, where it names a docket entry; without it the run goes to the end of
the list:

```sh
moe docket rm widget/one --group Ungrouped --before widget/two
```

Placing refuses a run that would not land in the Backlog now, one running or
asking; take that off plainly.

`moe docket ride` follows the [heartbeat's journal refresh](#the-heartbeat)
before walking the docket and riding its pick.

`moe docket edit` opens the docket with undocketed in-progress and pushed runs
listed in groups of commented-out bullets. Remove a `// ` to put an entry on,
comment out a bullet to take it off, or move a line to reorder. Lines starting
with `//` are dropped; a `#` heading or `>` note pasted from the Backlog is
refused. The editor rejects duplicate entries, bare references and anything
after the reference on a line. For new entries it also rejects unknown IDs,
terminal runs and unsupported workflows. Errors include line numbers.

On the web, the Board's Docket section leads the page and shows each run at the
top once, as the [Backlog](#backlog) rule places it. Runs not on the docket that
are running or waiting on your answer come first, a dash in place of a position.
Each entry shows its board row's stage and age. Its status is the run's own word
when it has one. Otherwise the head reads **Next** when it can start on the next
ride, **Waiting** with what for (`for CI`, `for merge`, `for CI repair`) while
the machine will move it, or **Needs you** with `stuck` when only you can (the
reason shows on hover). A pushed head takes the heartbeat's last tick: the Board
calls no GitHub, so with serve stopped or its last tick stale it reads
**Waiting** `for merge`. A head with a [matching quota
retry](reference.md#subscription-quota-cooldown) reads **Waiting for quota**,
with the matching backend and stage and the earliest recheck in the server's
local time zone. The run page also shows a matching retry, and the Backlog shows
it beside **Parked**. Idle entries behind the head read **Queued**; the
positions and these words are the whole queue, with no count of what waits
behind the head. A docketed parked or pushed run shows only on its entry. A
project page has its own Active section. Finished runs sit under **Closed**.
With JavaScript, drag an entry to reorder it, and drag an undocketed or Backlog
run onto the entries to docket it where you drop it. Releasing it over the
undocketed rows adds nothing. [Groups](#groups) covers **Add to Docket** in a
card's **⋯**, and dragging a group there by its grip. Drag a numbered entry into
a Backlog position to take it off and file it there in one step, offered only
when the run would land in the Backlog. An entry's **×** takes it off as a plain
`moe docket rm` does. Each run page carries a **Docket** button, turning to
**Undocket** once it is on, which works without JavaScript and wherever dragging
does not. `moe docket edit` does the rest. The [MoE
conversation](#moe-conversation) can list, add and remove entries and add a
Backlog group; editing the whole file and riding stay with you and the clock.

### The walk

Each tick the heartbeat walks the docket from the top. Entries that left drop
out; the first entry that stays is the head, and only the head starts. An
entry is:

- **leaving** when its run merged or closed, or it names nothing on the
  board. A close or merge takes its entry with it in the same commit, so the
  heartbeat drops only the leaving entries those missed, in one commit.
- **next** when it is the head and the floor clears it. For a pushed run, next
  means a CI repair of its PR.
- **riding** when it is the head and a stage of it is running now.
- **waiting** when it is the head and the floor holds it, but something the
  machine runs will move it with no act of yours: its PR's checks are still
  running, its green PR awaits the heartbeat's merge (or GitHub's mergeability
  check, or a session or owner on the run, first), a CI repair's backoff or a
  repair in flight, or a quota retry's deadline. The reason says which; nothing
  on the docket starts until it moves.
- **held** when it is the head and the floor holds it until you act, with the
  reason. Nothing on the docket starts until it moves.
- **queued** for every entry below the head.

A waiting or held head stops the docket rather than letting later work, or
another project's, slip past it. Act on a held one, move another entry above it,
or take it off. A pushed run stays on the docket until its PR merges or closes;
as the head, it waits there until then, and is held only when the merge or
repair needs you: repairs used up or parked, a merge hold, a conflict, a draft,
or a refusal from GitHub.

The walk asks the floor about the head alone. Every live entry below it is
queued, even one that is running or would be held itself. The floor holds the
head for an open session or live owner, an operator hold or handoff, a review
loop that stopped and asked, a [matching quota
retry](reference.md#subscription-quota-cooldown) before its deadline, the reap's
tombstone after a dead turn (below), an open PR of another run in its project,
or a stage that closed with its gate blocked. The journal preserves a gate park
across restarts. Input or an edit on the run committed after the blocked turn
releases it for one more turn; journal order decides, so input in the turn's own
second counts. moe's own bookkeeping does not count, whoever typed the command
that wrote it: the delivery of input to a turn, a conversation launch receipt,
an owner settling a control request, a stage's archived diagnostic. A design
parked on a prerequisite its gate names also resumes when that prerequisite
settles. See [prerequisite filings](#chores-reviews-and-a-red-branch).

A picked run that nobody has started rides from design under its own slug;
its brief is the design canvas the first turn reads. Removing an unpicked
run's entry leaves it parked in the Backlog.

A picked run follows the [cascade rules](#cascades-the-bang-vocabulary) and
rides through ship. A stage you already ran and passed advances without another
turn. A blocked gate parks the run on the docket, where it holds the docket
until you touch it.

The walk decides what starts. Automatic merges of green docketed PRs keep their
own conditions; see [Ship route and merges](#ship-route-and-merges).

### Chores, reviews and a red branch

Three things append to the docket without you, each on rules you wrote or
accepted:

- **A due mechanical chore.** Before the walk, a docket ride opens seeded runs
  for due mechanical chores and appends those runs to the docket. Each run
  rides when it reaches the top.
- **A chore admitted by review.** A passing SDLC review can nominate judged
  chores in its gate, for example `{"status":"ready","chores":["readme-sync"]}`.
  It also checks the project's one-time conditions without a nomination. A new
  run opens in the same commit that appends it to the end of the docket. An
  eligible existing run keeps its identity. Existing docket positions stay
  in effect. The journal records membership changes as qualified
  `MoE-Docket-Added` and `MoE-Docket-Removed` trailers. A recorded removal
  spends one-time admission in the chore's project, even if its owner moves
  away. Scheduling counts a run and its completion only while it belongs to
  the chore's project. A refused nomination leaves the review verdict in
  place. Queueing leaves execution to an eligible ride. For both existing and
  new projects, the first eligible review lazily installs the editable
  `seed-digital-twin` definition if the twin is absent or empty. A removed
  definition stays removed. Registration and idle ticks leave the definition
  alone.
- **A red default branch.** For every project with a docket entry or a run
  merged in the last day, the heartbeat reads the default branch's latest CI.
  The day covers the merge that took the project's last entry off the docket
  before its CI ran. When the head commit has a failed workflow, it files one
  parked fix run whose brief names the head and each failure, and places it
  first on the docket. Only the head starts, so every later entry, in any
  project, waits behind the fix; [The walk](#the-walk) says why. That order
  governs automatic rides and CI repairs only: PR polling, automatic merges of
  green docketed PRs and work you start yourself keep their own conditions.
  Nothing more is filed for the same head, a second failing workflow or a
  restart, or while a fix with that slug is open or parked. If the branch turns
  green while the fix is still on the docket and nothing has started on it,
  the entry is dropped and the run closed. Any other project is not read.

An empty docket can acquire work when a mechanical chore comes due or the
heartbeat finds a red default branch in a recently merged project. With
nothing eligible after these checks, the heartbeat starts no stage.

A prerequisite is filed only when it belongs to another project, should land
whether or not the source does, or must produce evidence before the source's
design can finish; otherwise the source builds it in place. A run's filings are
the runs opened from it (their open commits carry its `MoE-From-Run`) and any
run its blocked first gate names, in backticks inside its `## Gate` section, as
`<project>/<slug>` or as a bare slug in its own project. To depend on live work
it did not open, the gate names that run. A design that parked itself with a
blocked first gate naming a filing is released for one more ride once that
filing's run merges or closes. Closure may mean
the prerequisite was dropped, so any code still needed must have landed on
default; a pushed PR is not settled. One settlement buys one resume, and only a
run that is itself on the docket is resumed. The stage's exit lists each filing
and, for one not yet on the docket, prints the `moe docket add` command that
puts it ahead of the run, with a second command for the run when the run is not
an entry either.

### Prose, both directions

Give a run input in the **Input** section of its web page or with
`moe input add`. In-progress and pushed runs accept input, and the next agent
turn receives it verbatim, a parked run's first design turn included. Closed,
merged, and promoted records refuse new input.

```
moe input add moe/change-auth-defaults "The failing test is a known flake — skip it and ship."
moe input add moe/change-auth-defaults          # no text: reads stdin
```

Saving input writes one journal commit. It can release a [gate park](#the-walk)
or license another [CI repair](#the-heartbeat). The next docket walk picks up
eligible work.

Input sent while an interactive stage session is open reaches that session
without anyone typing in the terminal: Claude Code is woken by a stop hook,
Codex is given a new turn or steered into the running one. A headless turn
takes input only when it starts. A stage turn that ends cleanly while input no
turn has received is waiting enters that same stage again, so the run does not
move on past it.

The Board marks a run with input no turn has read yet **Unread input**. Input
reaches exactly one successful turn, then lives on the run page as saved
history, **Read at** that turn's stage. Save durable direction in the canvas
that turn writes. A failed turn leaves the input unread for the next attempt.

Input is one concept on the web and the CLI. A run that asks you something is
**Waiting for input** on the Board. Waiting runs come first wherever active
runs are listed newest first: among the Board's undocketed runs, in a project
page's Active section and in `moe run list`. A docket entry keeps its position.
The web side nav's **Board** entry carries a dot while any run is waiting. You
answer on the run page: it shows the newest few entries and any open question,
each **Unread** or **Read at** the stage whose turn took it, with older input
behind **Show earlier**, and has one input box; when the run is waiting for
input, what you send answers it. A closed run keeps its input on its own page.
`moe input add moe/change-auth-defaults "<prose>"` does the same. The next turn
gets the question and answer as a pair. Each run can have one open question.
While it is unanswered, turns see it, proceed on their best judgment and note
the call on the canvas.

If a later review passes its gate, it withdraws the still-unanswered
question from the stopped review loop, even if the run stops before push.
The review canvas needs a ready verdict and a filled **Followups filed**
section when that heading is present. The withdrawn question stops waiting
for input and appears as **Withdrawn** in the run's input history. See
[Blocked gates](#cascades-the-bang-vocabulary) for the recovery path. Input
starts no agent and does not clear an explicit pause or handoff.

There is no dismiss verb. A question you'd rather not answer is discharged by
answering it — "not relevant, proceed" is prose the next turn can read.

### Comments on a canvas

A run page's **Stages** section has a card per stage: its views and their
gates, its opening prose, and its comments (how many, how many saved and not
sent, how many the agent has not read yet). Every stage page has a row of
tabs, one per view, even when there is only one: **Canvas** for a stage with
one canvas file, one tab per file for a stage with several (build's **Code**
and **Test**), and **Diff** on a stage that has one. The card names its views
as the tabs do and links each. A page is titled and crumbed by stage then tab
("Build · Code"), and its status line's pill is the canvas's gate, or on a
Diff tab the branch the diff is on. The comment count above the tabs covers
all of them, and each tab shows its own.

A canvas page takes comments on its passages. Select text, or hover or focus a
block and press `c`, and the comment box opens beside it: in the right rail on a
wide window, under the block on a narrow one. `Ctrl`/`⌘`+`Enter` saves. A saved
comment is held: no agent sees it, and it does not release a gate park, until it
is sent. Held comments reach an agent in one of two ways. **Send to agent**, or
`moe input send`, sends every held comment on the run in one act. And a stage
turn that ends cleanly while comments are held releases them and [enters that
same stage again](#prose-both-directions). Until a comment is sent you can edit
or withdraw it. An unsaved draft stays in the browser across reloads. The CLI
does the same:

```
moe input add moe/change-auth-defaults --at design:42-45 "Why hourly?"
moe input add moe/change-auth-defaults --at build/code.md:12 "Name the flag."
moe input send moe/change-auth-defaults
```

The canvas page numbers the source lines in a quiet gutter beside the prose, the
numbers a comment and `--at` address; a drawn diagram shows only its first and
last line, at its top and bottom. Clicking a comment, or pressing `Enter` on it,
scrolls its passage into view and marks it.

With JavaScript, a valid gate with more than four lines of JSON first shows
four, so the gutter skips from there to the line after the block. **Show all N
lines** opens the rest and **Show less** folds it again. Folding changes no
line's number, following a comment on the gate unfolds it, and the block's copy
button takes all of it. A shorter or malformed gate, and any gate without
JavaScript, shows in full. [Cascades](#cascades-the-bang-vocabulary) has the
gate's grammar.

A fenced `mermaid` block draws as a diagram in the page's light or dark theme,
using the Mermaid build vendored in the binary, which has no mindmap,
architecture or math diagrams. One that does not parse shows its source and
Mermaid's message. A comment on a diagram addresses the fence's lines.
`![alt](name.png)` shows an image file saved beside the Markdown file that names
it (`.png`, `.jpg`, `.jpeg`, `.gif`, `.webp` or `.svg`), here and on knowledge,
twin and lore pages; any other target, a URL or a path, stays text. On the same
pages `[text](#slug)` links to a heading in the same file by GitHub's slug: the
heading's text lowercased, punctuation dropped, each space a hyphen, and `-1`,
`-2` on a repeat, so `## A & B` is `#a--b`. On every web page, Markdown in a
chat or a status file included, a link to another site opens in a new tab, as
does a linked commit or PR. A link to the board itself, at the address the page
was loaded from, a relative or in-page link and a mail link open in place.

A comment records its stage, file, lines and quoted text, and the canvas
version it was made on: the file's Git blob id, shown as `blob <id>`, or
**uncommitted** when the canvas read differed from its checkout's head. A blob
id names the file's content, so it survives the rebase that closes a session,
and `git show <id>` prints the canvas as it was. The comment reaches the agent
as ordinary input, quoting the passage. The agent can answer each comment once
per turn; the answer shows under the comment as the turn writes it and is kept
when the turn ends. A comment whose passage has since been rewritten is marked
as referring to changed text.

A sent comment reaches the agent [as other input
does](#prose-both-directions). The run page lists each comment by its address,
linked to the passage.

### Comments on the run's diff

Build's **Diff** shows the run's committed branch diff against its merge base
with the default branch. The Build card links to it with the patch totals.
The **Files** list starts with changed paths in patch order. **Base** opens
the original file, including the old name of a rename. The list also shows
nominations with their stage and reason, and paths with saved base feedback.
**Find file** searches the base by path or basename. Paste a repository-relative
path and press Enter to jump to it. Opening a file gives it a bookmarkable URL.
A saved base comment adds its path to the list.

Each row in **Files** ends in an eye, your own checklist for keeping your
place: a slashed eye while the file is unread, an open eye once you mark it
read. The same eye sits at the right end of the file's header, on its patch or
in the base reader, so you can mark a file where you read it. Either one
changes both. Only clicking an eye, or pressing Space on it, changes the mark:
opening, scrolling, commenting, sending and refreshing never do. The mark
approves nothing and reaches no agent, gate or journal. It lives in this
browser's site data for the server, so another browser starts empty and
clearing site data loses it. A mark belongs to one version of its file: a
changed file, or a new merge base for a file the diff leaves alone, starts
unread, and returning to the same version restores it.

Use this to review a package before making changes. In Design's first gate, add
a `review_files` array of entries such as
`{"path":"internal/example.go","reason":"Defines the behavior under review."}`.
End Design and park the run. As soon as Design nominates a file, the run page
shows a **Build** card, **Diff · Review N files**, before Build has a canvas,
with or without Advance; **Review N files** on the Design canvas goes to the
same Diff. Opening it changes no run state. Save feedback on file headers or
lines, then click **Send to agent**, which releases every saved comment on the
run to its next receiving turn. Start `moe sdlc build` for the run to receive
it. Build's `code.md` and Review's canvas can also nominate files. On a
review-only run with zero commits, declare `"ship":"none"` in Build's `test.md`
to close through the ordinary ship gate.

The Diff uses the canvas comment rail. Hover a row and press `c` or the
comment button, select text inside a line, or select a range. Hover a file
header to comment on the whole file, including a binary file or gitlink.
The base reader uses one numbered column. The patch starts with its changes
and three lines around them. **Show whole file** expands it, and **Inline**
and **Side by side** switch its view. The status says **Commits only** and
checks for uncommitted changes separately.

```
moe input add moe/change-auth-defaults --at code:internal/auth/flags.go:40-44 "Why a flag?"
moe input add moe/change-auth-defaults --at base:internal/auth/old.go:12 "Still needed?"
moe input add moe/change-auth-defaults --at code:docs/logo.png "Lighter, please."
```

A code comment records its path, side, Git object, base and head. A line
comment also saves a bounded excerpt. As code moves, the rail looks for the
quoted text and marks a passage that changed. **Open base file** finds the
comment in the displayed comparison. **Show the diff as reviewed** opens
the comparison recorded with the comment, at the original file and range
for base feedback. The agent receives the address, quote and feedback when
the comment is sent.

A run's commits live in its source tree until they ship, so MoE keeps them in
the project's canonical repository, `projects/<p>/src`, under
`refs/moe/review/<run>/`: one ref per head a code comment was made on, and, when
the run is pushed and again when the tree is released (a merge, a reconciled PR,
a close, a rebind or a reap), `final`, the branch tip, and `base`, its merge
base. A comment whose pin fails is saved all the same, with a warning. The refs
stay on this box: nothing pushes them, and a fresh checkout of the bureaucracy
has none. Once the tree is gone, Build's Diff tab can show `base..final` or an
individual comment's pinned comparison, read-only. A merged run's push page
carries a Diff tab of its own, linked from the Push card, of what the merge
shipped, worked out from the merged commit and the two pins by comparing trees,
so a squash, a rebase and a merge commit all show the run's own change; when the
merged result was altered while merging, the tab shows the merge's last commit
and says so. Until the pointer bump brings the merge into the canonical
repository, the tab says that, and links the PR when there is one. The push tab
lists no code comments: they are build's review, and build's tab keeps them. A
run that shipped before MoE kept a run's diff says the diff is not available on
both tabs, and build's still lists its comments. `moe run review --project <p>
--run <r>` (the `read_review` operation, for an MCP client) prints each of these
diffs as a pair of commits in a named repository, with its refs, page and files.

### The heartbeat

`moe serve --dynamic` arms the heartbeat. Every five minutes it refreshes the
journal, reaps dead machine sessions, polls every recorded PR, reconciles
finished PRs, checks for [automatic merges](#ship-route-and-merges), reads
[default-branch CI](#chores-reviews-and-a-red-branch), drops leaving entries
and walks the docket. When the walk picks an entry or a mechanical chore is
due, the heartbeat runs one `moe docket ride` and waits for it to finish before
starting another. An explicit [MoE conversation](#moe-conversation) handoff
can start a different run during the ride, subject to ordinary run ownership
and gates. Stopping serve stops new rides. A ride hosted in Rex can finish
after serve stops. Ctrl-C in its Rex block cancels it. See
[The server](reference.md#the-server-moe-serve) for hosting.

Every armed tick refreshes the bureaucracy from the checked-out branch's
configured upstream, including with an empty docket, paused rides or a ride in
flight. A typed ride and the child the heartbeat starts each refresh before
bookkeeping and selection. Git rebases local journal commits onto the fetched
tip. A branch with no upstream proceeds silently. Newly fetched parked runs
appear in the Backlog. They can start when they are added to the docket and
reach its head.

A refresh has one minute. A Git operation paused in the bureaucracy, tracked
changes there on a branch with an upstream, or a pull that fails or runs past
the minute holds it. The heartbeat records the hold on `/serve`, logs the
cause, skips the rest of the tick and tries again on the next. A ride exits 1
before bookkeeping. Ctrl-C, SIGTERM or a terminal hangup during the refresh
stops the ride with exit 130. MoE aborts a rebase that its own failed pull
started. The message names what to inspect: start with `git status` in the
bureaucracy, then run `moe sync` to reconcile. Sync also updates a project
checkout that a refresh left behind its recorded revision.

`moe serve pause` pauses new docket rides across the bureaucracy until
`moe serve unpause` clears it; `moe serve status` reports it. The commands work
with serve stopped. Pausing an active pause is a no-op. On the web, every page's
side nav shows "Rides paused" while it holds and links to `/serve`, where the
**Docket rides** switch pauses and unpauses and reports a read error. See
[Model Stylesheet](reference.md#model-stylesheet) for settings revisions.

A pause caps admission of new automatic rides: an already-admitted ride may
finish. It does not stop current work, arm serve, change the docket or reset
failure/quota history. Unpause permits the next otherwise-eligible five-minute
tick; it starts nothing immediately. Human stage commands, `moe docket ride`,
HTTP, journal pushing and reap/GC hygiene remain usable. The pause is kept in
the tracked root [`overrides.json`](reference.md#model-stylesheet); malformed or
unreadable state holds automatic starts and reports an error.

The web shows what the heartbeat is doing. Every page's side nav reads the
snapshot serve keeps on disk and carries its status — armed or not, when the
next tick lands — and `/serve`'s status line adds the uptime and host; the
Board's status line leaves them to the nav and leads with the project counts.
The status reports `N unpushed` while commits are waiting and `push failing 12m
· 3 unpushed` when origin is refusing; `/serve` shows git's reason. An empty
queue stays quiet. A merge, cherry-pick, revert or rebase stopped in the
bureaucracy root reads `rebase paused` (or the operation's name) ahead of the
queue, and `/serve` names the way out, because every moe commit refuses until it
is finished or aborted. The count and the pause come from git at render, so
they are honest about a serve that has crashed or was never running; the rest
comes from the pusher's own record. Pages update while visible and on return to
the tab. Without JavaScript, reload refreshes status. The nav status links to
`/serve` for the trace of recent tick decisions, the run each ride is on, and
failed ride output tails. Repeated identical tick decisions can share one row,
dated by the latest tick and showing the count and first occurrence (for
example, `48 ticks, first 4h ago`). Quiet ticks add no rows. That trace is the
running process's memory rather than history — a restart starts it over, and
the durable record of a ride is the run it rode.

The tick decides nothing you did not write down. The walk is a pure reading of
the docket and the board, every hold is a journal fact, and a release from a
hold is a journal commit or a deadline the journal recorded, such as a quota
retry's, so a restart walks to the same answer.

Recorded pushed PRs are polled at this cadence outside the journal lock, in
every project. A pushed run's board row shows what the last poll saw: `CI
failed: #N` when a check failed, `awaiting CI: #N` while one is pending, and
`awaiting merge: #N` otherwise. On the web Board and the run page, `#N` links to
the PR in a new tab; [Backlog](#backlog) says where a card puts it. The row
reads serve's status file, so it lags GitHub by up to a tick, and without an
armed serve, or once its last tick is more than one interval overdue, every row
reads `awaiting merge`. A merged or closed PR's run is reconciled on the tick
that sees it, with `MoE-Consent: dynamic` on its terminal commit and no agent
turn; run `moe sync` for immediate reconciliation.

For a pushed run at the head of the docket, the walk's pick is a **CI repair**.
A completed failure, timeout or cancellation qualifies, even when GitHub gives
no cancellation reason. Pending, green or unavailable checks do not nominate
repair. An unused operator input can also admit a follow-up on a readable open
PR and reaches build through the run's input channel.

Each PR gets three automatic failure-driven claims; the allowance is fixed.
Claims count across new heads, workflow reruns, green intervals, restarts and
docket changes. The first claim is eligible immediately. Later claims wait
5 minutes, 10 minutes, then twice the previous interval up to one hour, measured
from the time recorded in the latest failure-driven claim. A journal rebase
does not move it. While a repair at the head waits, the docket waits with it.

After build quota admission, the harness rechecks the PR and claims the attempt
in the journal. Ready build canvases and fresh passing review allow push to
update the existing PR at its pinned head. A ready build with no change can
retry after the delay. A blocked gate, escalation, nominated close or quota
stop after claiming parks the repair. So does a worker that stops before
recording the repair's outcome, whatever its stage reached. Quota deferral
before the claim spends nothing. A failed push still spends the claim.

At exhaustion the docket shows **waiting for operator input**. Use `moe input
add <project>/<run>` to authorize another claim after exhaustion or a repair
park. The claim spends its unused input IDs together, even if delivery fails. A
failure-driven claim authorized by input still observes the delay and counts
against the PR's total. An input-only follow-up spends its input IDs and leaves
the CI count unchanged. Green CI can still go through the merge gate.

The per-stage wait policy, its controls and exit codes, and the retry a ride
records when quota is exhausted are in [Subscription quota
cooldown](reference.md#subscription-quota-cooldown). Stopping or unarming serve
leaves retry dates inert.

Failure cools itself off: consecutive failed rides back the clock off
exponentially, so a dead network does not start a pile of failing turns, and a
clean ride resets the failure history. [The
server](reference.md#the-server-moe-serve) says which ride exits count as
failures.

The heartbeat also recovers machine sessions whose matching claim proves the
owner dead (see [Cleanup And Recovery](reference.md#cleanup-and-recovery)). It
checks ownership again before acting and leaves a session resumed meanwhile
alone. Recovery first tries normal session close: if that succeeds, committed
work lands in the bureaucracy journal. The run stays open at its stage; recovery
itself neither advances nor ships it, and leaves no reap tombstone.

If close refuses because there is no committed canvas change, recovery stamps a
tombstone before abandoning the session so the run re-parks. The tombstone names
the unfinished stage, the reap time (not the agent's exit time), and the
abandoned branch tip. The Board marks the row **Unfinished**. Look on the run
page and in the reap commit for `moe <workflow> log <project>/<run> <stage>`
to read the recorded outcome, when available. Reaping alone does not
establish why the turn stopped. Older turns may lack archived diagnostics,
but the abandoned tip may contain session evidence readable until Git GC
prunes it. Archived diagnostics are retained separately. Other close
failures leave the session in place for inspection and recovery. The log
names `moe session resolve` and `moe session abandon`.

For an abandoned session, the tombstone is a brake as well as a record, and that
is what keeps one refusal from costing a stage turn every tick: a headless stage
that refuses because the work needs you can leave no committed canvas change, so
with no brake a later walk could run the same stage again. While the tombstone
stands the floor holds the run. Any touch of your own on the run — input, an
advance, anything else landing a journal commit the machine didn't stamp, other
than moe's own [bookkeeping](#the-walk) — releases it for one retry, and opening
a stage there clears it outright. If that retry refuses too, its fresh tombstone
re-arms the hold: each thing you do buys one attempt and no more.

Claim-based recovery leaves operator sessions and sessions with unknown
ownership alone. Separately, the heartbeat runs `moe session gc`'s orphan rules;
`moe session resolve` and `moe session abandon` stay yours. [Cleanup And
Recovery](reference.md#cleanup-and-recovery) has the rules, what holds a
session, and manual recovery.

### Ship route and merges

Per project, `moe project ship <id> pr|merge` picks how a finished run lands
there: fast-forwarded onto the default branch, or pushed as a PR that reconcile
flips to merged or closed. A run's first unflagged ship — bare `moe sdlc push`,
`!!`, or a docket ride — follows the project setting. A follow-up cascade or CI
repair on a pushed run with a recorded PR ships only to that PR; see
[Cascades](#cascades-the-bang-vocabulary).

Before either route runs the project's pre-push scripts, push fetches the
default branch and requires the run branch to descend from its tip with no
merge commits above it. A linear branch that already contains the tip ships as
it stands, and one behind the tip is rebased onto it. A branch with a merge
above the tip, whether it merged the default or a side branch, is replayed onto
the tip without its merges. MoE keeps that replay only when it adds commits and
its tree matches the original tip's, or, when the default has moved, the clean
merge of the default and the original tip. A replay conflict opens build
recovery as a rebase conflict, and a failed check opens it as a merge replay.
Either way the run branch is back at its original tip, which the kickoff names.
Push stops without recovery when it cannot read the history, start the rebase
or restore the checkout, and names the branch and commits involved.

On the PR route, MoE publishes the reviewed branch before it runs the push
canvas turn. Synthesis refreshes the canvas on each push. A new PR takes its
description from the canvas's `## PR body`, and an existing PR keeps its
description. When that section is blank or still holds only the seeded template
line, push exits 1 without opening or recording a PR; the branch stays
published and `moe sdlc push --pr <project>/<run>` reruns synthesis. The
workspace must stay on the run branch at the published commit with a clean
tracked index and working tree. Synthesis allows untracked scratch files in the
workspace and its submodules. If the tracked-state check fails, MoE keeps the
canvas and the local work and refuses to open or record the PR. The reviewed
commit is already on the remote branch. When the synthesis agent exits with a
failure status, `moe sdlc push` returns that status.

The refusal names the workspace, run branch and full published commit. Until
the checkout matches again, every stage that would open that workspace refuses
with the same details before it switches or freshens the checkout. That
includes `review --ship`, a finish and a CI repair. Use
`git status --short --branch` in that workspace and inspect the commits between
the published commit and the local run branch. Save useful work separately,
then restore the run branch, checkout and tracked files to the published
commit. Run `moe sdlc push --pr <project>/<run>` to retry. Bring any saved
changes through build and review for a later push.

Headless ships give each run-clone fetch, branch lookup, and push one minute
and disable Git's terminal prompts and askpass. Ctrl-C, SIGTERM, or a terminal
hangup cancels the active transfer before the run lock is released. A timeout
or interrupt during publication can leave the remote ref updated, so inspect
the ref named in the error before retrying. If the fast-forward was already
confirmed, MoE records the merge even when branch deletion is interrupted.
Direct `moe sdlc push` and the push prompt's `m` and `p` choices keep
foreground Git for longer transfers and credential entry.

An unpaused heartbeat can merge an owned PR when its pushed run is on the docket
and the project's standing route is `pr`. A one-off `--pr` in a project set to
`merge` leaves the PR for you to merge. Every check must be successful, neutral
or skipped, with at least one success, on two consecutive ticks. The PR and
clone must both be at the head MoE last shipped. Drafts, conflicts, unread
input, open sessions, live owners and operator holds block automatic merge. MoE
uses the first method the repository allows of rebase, squash and merge. A
refusal shows in the entry's docket reason (`is not merged: GitHub refused the
merge: …`) and retries after 30 minutes. Take the run off the docket and its PR
waits for you.

To keep one PR open while its run stays on the docket, use `moe control
hold-merge <project>/<run> --reason "Awaiting release sign-off"`. The reason
defaults to “held by operator”. The hold survives new commits and serve
restarts, and the run list and board show the reason. Input can still reach
follow-ups and CI repair can still ship to the same PR. Unread input on its own
only holds the PR until a turn reads it. Manual merge and close on GitHub still
reconcile normally.

Use `moe control release-merge <project>/<run>` to let the next eligible tick
merge. Both controls work with serve stopped. The web run page and shared chat
also take these actions. A release from a view or chat names the hold it was
shown. If an automatic merge already owns the run, the control reports
contention. A merge request already received by GitHub can still finish.

Bangs, stage verbs and explicit conversation requests carry your consent
whatever the docket says. Serve's **advance mark** records the stage you just
read as done. [Ship route](reference.md#ship-route) lists each value, the
per-invocation overrides and where the setting is stored and changed.

## Twin

Code records what was built; it never records what was intended. So agents
re-derive intent from the code and get it subtly wrong, run after run — the
same misread of a boundary or a non-goal, rediscovered every time. The digital
twin exists to write that intent down once. It is recorded intent in five fixed
documents — `vision`, `architecture`, `patterns`, `operations`, `glossary` —
that every stage reads before substantive work.

What makes it steering rather than documentation is the precedence rule: when
the code and the twin disagree, the twin wins until a deliberate edit updates
it. A run that would contradict a recorded decision has to name the conflict
first, not quietly diverge. Intent leads; implementation follows.

The twin has no maintenance verb. An `sdlc` run that establishes something the
twin should record edits the five documents in place, and the edit rides that
stage's own [per-turn commit](reference.md#hooks-and-environments). The
`moe-twin` skill carries the writing contract: fill a genuine gap freely,
tighten wording on evidence, reverse a stated bet only loudly, and treat
compression as a valid edit. A stage that leaves the tree structurally broken —
a dangling cross-reference, an empty doc — doesn't get to close on it.

A twin change too large for the run, or one seen from a session without twin
write access, is deferred as an ordinary new run. A project with no twin yet
gets its first draft from a chore that a passing review queues; see [Chores,
reviews and a red branch](#chores-reviews-and-a-red-branch).

## Hooks

Some project guidance has to be deterministic rather than prose an agent
interprets: bringing up a dev environment, tearing it down, gating a push.
Hooks are that layer — drop-in executable scripts with no manifest, discovered
by directory.

`moe hook fire <project> <event>` is the iteration loop: it creates a transient
sandbox, runs one event's scripts once, prints `sandbox: <path>`, and exits. See
[Hooks And Environments](reference.md#hooks-and-environments) for where the
sandbox lives and what cleans it up.

No run is needed to test a 30-line bash change. Landing a change is a plain file
edit, or an sdlc run whose [per-turn
commit](reference.md#hooks-and-environments) picks it up when you want the edit
journaled with a canvas.

The hook events themselves (`dev-env.d`, `dev-env-teardown.d`, `pre-push.d`,
`session-cleanup.d`) and per-project dev secrets are covered in
[reference.md §Hooks And Environments](reference.md#hooks-and-environments).
