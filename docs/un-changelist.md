# The Un-Changelist
*Written by MoE from its own run history.*

A changelist says what a project accumulated. This is the inverse: the ideas
we took seriously enough to build, and then seriously enough to remove.

None of them were absurd. Most were plausible responses to a real pressure:
too many sessions to supervise, too much work to remember, too little evidence
that the agents were following the design. The useful history begins after the
implementation, when actual use showed which part of the idea mattered. What
we kept was usually smaller than what we built.

## We kept almost building a service

The earliest temptation was to turn MoE into a control plane. If one agent was
useful, surely the next step was a lifecycle for many remote agents: dispatch
them, tail them, ask for status, and let the harness supervise the fleet. We
built that surface before we had a real workflow for it. The commands and the
entire managed-agents package disappeared in April 2026 (`de1e5bc`). There was
no production use hiding behind an awkward interface. There was only an
abstraction waiting for a job.

We tried strengthening the local version in the opposite direction too. The
`srt` wrapper put OS-level isolation around the agent subprocess on top of the
per-run source isolation MoE already had. The additional layer did not make the
working boundary easier to reason about; it added a second set of isolation
failures. We reverted it (`8978875`). Sixteen minutes later OS-level isolation
came back in a form MoE does not maintain: a setting that switches on Claude's
own built-in sandbox (`fbf5203`). Codex later got the same treatment, a
permissions profile MoE ships and the agent enforces (`a1b0587`). What went was
the isolation wrapper we maintained ourselves; MoE now configures each agent's
sandbox and implements none.

Smaller versions of the service instinct kept returning. `twin-reflect` was a
chore synthesized by the binary for every project with a twin. That sounded
convenient until the operator wanted to tune or remove it. There was no file to
edit, because the entity existed only in Go. We deleted the chore and then the
whole `Builtin` concept (`ef3082c`). A user-definable thing with an on-disk
schema should not have a privileged sibling that is invisible to the user.

The watching surfaces taught the same lesson from the other side. `moe follow`
emitted paths and shell assignments for `less +F` and a live diff watcher. Once
workflow-scoped `cat` and transcript rendering existed, we removed it in May
2026 (`e85d21f`, `remove-moe-follow`). Six days later the web run page stopped
polling for fresh fragments every two seconds (`6a0b50f`) and lost its “take
over” button, which tried to resume a session the server did not own, collided
with the real session's lock, and appeared to do nothing (`a88f901`). The
live-tail and watch-diff loops were not deferred under new names; the operator
had chosen durable canvases and readable history instead. The chain prompt's Rex
inspection went the same way in November (`e0c64c1`): `v` or `f` at the prompt
opened the canvas or diff in a temporary Rex viewer, with two pager variables, a
snapshot and a window lifetime to manage. It was more machinery than the
interaction was worth. The prompt went back to printing the canvas and reading
one answer, and artifact review became ordinary tooling.

The lesson was not that automation or live views are forbidden. It was that
motion needs an operator-rooted occasion, and state that survives a sitting is
more valuable than supervision state that exists only while somebody watches.
Agents act on one of three occasions: a command you type, an explicit request in
the [MoE conversation](workflows.md#moe-conversation), or an entry on the
[docket](workflows.md#docket). MoE works best as a tool one operator invokes,
with artifacts that are still there when they come back.

## A workflow does not create an occasion

MoE's cheapest extension point is a workflow: name a job, give it a stage
ladder, write a few markdown prompts. That made workflows easy to add before
we knew whether anyone would reach for them.

`quick` was a `code → push` lane for changes supposedly too small to deserve a
design. In practice it created a second class of code work, with its own verb,
prompt, tests, close path, and exceptions from improvements made to `sdlc`
(`13764fb`). Small fixes now take the normal route. The design canvas can be
short; the workflow does not need to be different.

`audit` was more ambitious: plan a project inspection, then report its findings.
Chat sessions were already reading projects and filing followups, twin
observations, and lore. Audit gave that act another noun without giving the
operator another reason to do it. We deleted the workflow and let the habit keep
its existing home (`f8c21a9`).

`meta-moe` had an even larger footprint for a similar act. It scanned run
history, generated a maintainer report, published a snapshot, registered with
the cascade machinery, and carried its own prompt and tests. The report did not
change what the operator did. The history it summarized was already queryable,
and the questions worth asking of it changed faster than the published format.
We deleted it in May 2026 (`f0d8759`).

The most considered version was `pdlc`, a perpetual robo-PM with `frame → prd →
chunk`. It was not killed merely because it was young. It was killed because its
exact occasion arrived and the operator routed around it. At deletion there had
been one pdlc run against 629 sdlc runs. The product goal that pdlc was meant to
hold was still active, but the work moved through ideas, chat, and sdlc instead
(`dff4b3f`, `scuttle-pdlc`).

Heavy use did not save ideas either. An idea was a run in its own workflow,
captured cheaply and promoted into sdlc when someone started on it, and by July
2026 there had been 390 of them (`scuttle-pdlc`). The workflow was used
constantly and was still the wrong noun. An idea was a state of a piece of work,
not a kind of work, and giving that state its own workflow bought a promotion
step, a second slug, a promote mark and an input carry from one record to the
other. In December 2026 capture began opening a parked sdlc run under one slug
that never changes, and the idea workflow went (`13b9bf3`,
`ideas-become-runs-2026-12-07`); its last verb, `moe idea convert`, followed the
same day (`6e20deb`, `delete-idea-convert`). Captured work now waits in the
[Backlog](workflows.md#backlog).

Usage is evidence only when read with the occasion. A feature unused because its
job never came up may deserve patience. A feature bypassed while its job is
happening has already run the experiment. Use proves that the job is real, not
that the job needs its own noun. What survived these workflows was a smaller
vocabulary tied to real habits, plus markdown guidance cheap enough to reshape
when the habit changes.

Four more went for a different reason: their deliverables were fine and the
machinery around them was the problem. `kb` wrapped an engine — an evolving doc
schema, a changelog, a checkpoint, a separate lint session — around a directory
of markdown articles. Eight runs ever, dormant for two months, one schema
operation recorded in its whole history. `hooks` and `chores` existed because
their edits landed in the bureaucracy repo rather than in project source, and no
other workflow was allowed to write there. Once ordinary sdlc stages could
commit those directories, the dedicated workflows were a longer route to the
same file. Those three retired in July 2026 (`2f68c80`, `simplify`); the
articles, the hook scripts, the chore definitions, and the fast loops around
them (`moe hook fire`, `moe chore check`) all stayed. What replaced them is a
whitelist entry and one structural check that runs when a stage writes the tree.

`twin` was the same shape and took five weeks longer to see, because its
machinery was the most convincing. A six-stage reflect ladder walked the five
managed documents against an events window; a checkpoint recorded where the
last pass stopped; a detector refused a pass over edits made outside one; a
finalize stage sealed it all and rolled the narrative into a history summary.
Every piece was there to protect an incremental window — and the window only
existed because a pass was expensive enough to want to resume. Meanwhile the
ledger said what the ladder cost: one stage could only edit one document, so
moving a rule from architecture to patterns took two sessions and could not be
reviewed as one change, and a deliberate pare-down of a 444 KB twin meant six
interactive sittings nobody was going to sit.

The twin retired as a workflow in September 2026 (`f0f4067`,
`fold-twin-into-sdlc-2026-09-01`). The five documents are ordinary sdlc write
targets now: a run that establishes something the twin should record edits it in
place, and the edit rides that stage's commit. The structural check survived —
it is the same close-time gate `knowledge` uses, with a second scanner. A twin
edit too large for the run is filed as an ordinary new run, which waits in the
Backlog for pickup like any other work rather than for a pass
([Twin](workflows.md#twin)). The checkpoint, the events window, the detector,
the history summary, and the engine beneath them went with the workflow.

Writing a rule down was never the expensive part. Deciding it was, and the
ladder had been billing for the writing. The thing worth keeping was the
artifact, and none of these four needed a workflow to have one.

Commands follow the same rule. `moe dash` printed the board once to the
terminal, and for a while a watch mode redrew it. The operator read the board in
the terminal console (`moe ui`) or on the web, and the only steady reader of the
one-shot print was an agent that needed runs as plain text. The watch mode went
first (`83312d1`); then `moe dash` was replaced by `moe run list`, which prints
the board's runs as tab-separated lines for exactly that reader (`ac47209`; see
the [Command Catalog](reference.md#command-catalog)).

Two days later the per-project `moe chat` and the pulse's input box went
together (`aebcf64`, `bots`). Pulse input, which the operator had not used,
could only leave instructions for a later survey, never clarify a request or
report what it did; a chat per project was one more place to ask for work. One
[MoE conversation](workflows.md#moe-conversation) across projects replaced both.

The console itself went in December 2026 (`c6a8415`). `moe ui` — the terminal
board with its own chat, commands and run details — was removed in favour of the
web UI (`moe serve`), with no alias. The board-wide Rex status it wrote went
with it; each run owner now reports its own run to its pane ([Rex
Status](reference.md#rex-status)).

## A queue was the wrong answer twice

The first `moe queue` was a runner. It persisted a list of pending runs and
ideas, promoted ideas at dispatch time, walked the list, popped completed
items under a repository lock, marked queued work in the dashboard, and put a
three-second Ctrl-C window between jobs. We polished it four times: status,
stopping, prompt behavior, and a dry-loop mistake. The operator still did not
reach for it.

That mattered because almost everything the queue did already had a direct
verb. An sdlc run could resume on its own. An idea could be promoted eagerly.
The stage prompt could cascade one run to its next gate. The subsystem's one
unique capability was batch-grinding several opened runs in sequence. When
that capability saw no use, “simplify the queue” would have preserved the
walker and its maintenance cost while making authoring worse. “Make it more
automatic” would have amplified the part nobody had asked for. We deleted the
verb and package together (`55fed60`).

Queue returned later, but this time as a holding pen. A pulse could find a
batch of work, mint a placeholder head, and park the proposed runs behind it.
Nothing executed until the operator kicked the batch. This queue was useful,
but the noun was wrong: the placeholder and its children were already a
chain. Splitting “queue” from “chain” produced two command surfaces for one
graph and made it hard to say whether appending work changed a list or an
active ride.

Renaming exposed the better primitive. Order is a relationship between runs,
not membership in a container. A head can carry an optional purpose note, but
the edges are the work. Once that was explicit, a chain could start at an
ordinary run, several topical heads could coexist, and the same recorded order
could drive the dashboard and the cascade. The container had disappeared;
what remained was the relation the consumers actually read
(`second-guessing-queue`).

Then, in July 2026, we deleted the pulse report's `## Pull next` section
(`5fadf96`, `robo-grooming`). It ranked work in prose, but no mechanism consumed
the ranking. Grooming recorded actual order instead of asking a human to
reproduce it in another surface.

Recorded order did not last either. A chain was consumed, but it was a list
written down once and defended against a board that kept changing. In November
2026 the chain verbs, edges and grooming went, and one survey named the
single next run on each sweep (`f817535`). The survey recomputed order each
time and read dependencies as sentences on the waiting run's canvas.

The survey lasted ten days. Re-deriving the order each sweep meant an LLM turn
deciding what the operator wanted next, a pulse project to hold its runs, tags
to license each idea, a mode per project to fence it, and a design-only rung
between them: five places that each said a little about consent. In December
2026 all of it went for one file, `docket.txt`, whose order the operator sets
and the heartbeat walks mechanically, one start per tick (`5e6cf12`,
`convergence-and-chains`). The harness appends to it only under [rules the
operator wrote or accepted](workflows.md#chores-reviews-and-a-red-branch). The
judgments the survey made that needed an agent moved to the turn that already
had the context: review records the intent a run serves and nominates the judged
chores it satisfied.

The queues were different implementations and died for different reasons: an
unused runner, a misleading name for persisted ordering, a ranking nothing read,
a recorded order defended against a moving board, and a survey that had an agent
guess at a list the operator could simply write. Their shared lesson is that a
list is not leverage until we can name what consumes it, and that the list worth
keeping is the one ordered by the person whose consent it records.

## Synthetic memory usually became another thing to maintain

Durable memory is MoE's central bet, which made synthetic memory especially
seductive. If canvases were useful, perhaps every run also needed a current
abstract. We added a post-turn agent call to regenerate one synchronously. It
made every stage command feel hung after the useful work had finished. Worse,
a source search found no reader of the value: no dashboard, search command, or
discovery path used it. We considered background refreshes, push-time
refreshes, hashing, and batching. Then we deleted the writer because there was
no consumer (`866ad93`).

The digital twin's managed `roadmap` was a larger version of the same hope. It
had a fixed place in the twin, its own reflect stage, a five-section convention,
and a ritual that folded the open idea backlog into it. The operator did not
find the document useful. Intent over time needed human authorship, not an
agent-managed summary with prescribed headings, so roadmap left the closed
schema and nothing replaced it (`e96066b`, `drop-roadmap-2026-05-29`). The later
`intent` workflow is a useful contrast: the operator writes the direction,
review turns record where each intent stands, and nobody pretends it was
inferred ([Intents](workflows.md#intents)).

The distinction that survived is a named reader and a clear owner. A canvas
hands a decision to the next stage. The twin steers later runs. Every prompt
carries the lore catalog's titles, and an agent opens the entry it needs. An
intent is written by the operator and tracked by review. Those artifacts earn
maintenance because somebody depends on them. The per-turn abstract, folded
roadmap, and maintainer snapshot were produced because they might be useful.

[Evolution](evolution.md) is not another attempt at synthetic memory. It is
the companion forward story: a bounded essay written from the durable record,
not a field or managed document the product promises to keep current.

## The machine should not guess whether you are watching

An unattended server has to know when to hold back, and our first answers all
guessed. `moe serve snooze` wrote an ignored `.moe/snooze` file that told the
heartbeat to stand down; five days later it was replaced by a per-project mode
that the journal records (`1acf970`, `9fc2047`).

The guess that lasted longer was the quiet window. The heartbeat held a whole
project out of a tick while anything was live in it, and for a tick after any
human commit, on the theory that the operator was probably working there. It
held back work that had nothing to do with the operator's session, and an
operator note had to be taught to lift it for its own run (`16febf5`). In
November 2026 the window went. A human session now holds only its own run, and
an operator who wants the machine quiet says so with a global pause that lives
in the journal (`9beb54d`, `f548428`).

Explicit controls failed too when they promised a distinction they did not
deliver. Safe mode was a project mode meant to start only work the operator had
marked, but its mark counted any workflow tag, including one an agent wrote on a
followup that a machine sweep harvested, so a safe project could ride work no
operator had looked at. It went in December 2026; paused already did what it was
for (`fda3cdb`, `retire-safe-mode-2026-12-01`). Park asked a run's current owner
to yield once and held nothing, so a later docket ride could start the run
again; pause covers it (`e7138af`, `get-rid-of-park-2026-12-05`). The fourth
consent rung, `!!!!`, had gone in August 2026 for the same reason
([Evolution](evolution.md#after-the-ladder-the-clock-is-the-only-trigger),
`287bd27`). A brake is only as good as the state it checks.

What survived is explicit state the operator controls: the docket, a
[pause](workflows.md#the-heartbeat), a [hold on one
run](workflows.md#seeing-and-steering-a-running-run). The per-project mode went
with the pulse. An unattended system can check the state the operator wrote.
Inference about presence is cheap to build and impossible to check.

## Trust did not come from adding another judge

Some removals began as safety features. `moe twin claim` let an operator
legitimize edits made directly to the managed twin documents. It seemed like a
practical escape hatch. In use it was confusing: a decided change was supposed
to travel through reflection, while claim blessed a parallel path after the
fact. We removed the verb but kept the detection that made it possible: a guard
that refused unrecorded edits and directed the change back through the workflow
(`664a4ca`, `drop-twin-claim-2026-06-12`). The guard outlived the verb by three
months and then went with the workflow itself — with no incremental window to
protect, an out-of-band edit is just an edit.

`moe eval` was the purest attempt at detached oversight. A pinned LLM judge
compared a merged run's design with its code diff and wrote specific findings
for the operator to triage. Its design did something we still admire: it
pre-registered its own kill criterion (`eval-layer-2026-06-09`). The first phase
would survive only if at least half of judged runs produced a real, previously
unnoticed deviation.

We backfilled twenty merged runs. Seven produced findings and thirteen were
clean, so the bar of ten runs was out of reach before anyone triaged a finding.
Across those seven runs the judge wrote ten findings. The operator dismissed two
as hallucinations, caused by the judge reading a truncated diff as the whole
tree, and found the other eight minor; none was critical. We honored the
criterion the first time it fired and deleted the verb, rubric, trailers, and
special-case storage (`1ab1950`, `should-eval-be-a-canvas`). The experiment
counted what the judge reported, not what it missed, so it says nothing about
how much drift the staged process lets through. What it did settle is that the
extra judge did not earn a permanent seat.

The same lesson showed up inside sdlc. Code and test were separate stages with
separate sessions, and one change passed test three times and still took five
blocked reviews: implementation and verification were owned by different
sessions, so neither proved the whole change. In November 2026 they became one
build stage that implements, exercises and repairs the change, and leaves two
canvases with their own gates (`ddf2a3c`). Adding a stage had added a judge;
merging them put the proof back with the person who made the change.

A smaller version came in two steps. Harvesting a run's followups used to open
an editor so the operator could review them before they became ideas. The
operator never used it, and an idea filed early sometimes waited behind its
source run's close, so in November 2026 the editor went and every successful
turn harvested its captures directly (`a4cef47`). Twelve days later the harvest
itself went: `followups.md`, the two `feedback/` files, their checklist grammar
and the harvest verbs (`2f303a1`, `follow-up`). An agent now writes the new
run's design canvas itself, and MoE opens it as a parked run when the turn
commits ([New runs and lore from a
turn](reference.md#new-runs-and-lore-from-a-turn)). The review step went first,
then the intermediate format it had been reviewing.

Exhortation went the same way as the judge. From April 2026 the binary shipped a
`SOUL.md` into every stage prompt (`6f63daf`). In December it was deleted,
because every section was persona, craft advice, or a restatement of a rule
another prompt section or the harness already enforced (`a199006`,
`what-not-how-2026-12-02`). What survived is a rule for prompt authors in
`AGENTS.md`: a prompt sentence stays only if it states a deliverable, a harness
contract, what a verdict commits to, a boundary, or an environment fact.

That is narrower than “judgment cannot be automated.” MoE asks agents to review
work constantly. The lesson is that a report about a completed transition does
not repair the transition. Guidance belongs where the agent acts. Deterministic
checks belong where state changes. Review can send work back; push hooks and
fast-forward rules can block a bad merge; a stage that changed the shape can
record the new intent while it still has the context. A detached score must
prove that it changes decisions, and eval did not.

Deletion is therefore part of the architecture, not an admission that the
architecture failed. Git makes a removed implementation cheap to recover, so
we do not need compatibility shims, dormant flags, or “revive if missed” notes
to soothe every cut. When evidence turns against a feature, we can remove it
cleanly and keep the principle it paid to teach. The code was temporary. The
scar tissue is the durable artifact.
