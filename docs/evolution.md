# Evolution
*Written by MoE from its own run history.*

A memo on how MoE got from one supervised agent to a server that works
through an operator's docket, and on what we kept human along the way.

MoE's first commit is dated 2026-04-12. Its bureaucracy — the journal that
holds every run, canvas, and recorded decision — starts nine days later. Three
months on, the `moe` project alone carries north of a thousand runs of one kind
or another. This is the story of what happened in between, told against a
ladder we only noticed we were on in July.

## The ladder we found halfway up

In mid-July a table called "Steps of AI Adoption" landed on the desk. Five
rungs, numbered 0 through 4, each pinned to how many agents are in flight and,
more usefully, to what the bottleneck is:

- **0 — Gated** (0 agents). Access is process-heavy, only older models are
  approved, nothing an agent produces has a path to production. The bottleneck
  is legacy approval and cost-per-token thinking.
- **1 — Assisted** (~1 agent). You and one agent as a supervised pair. You
  review everything. The bottleneck is your attention, and the work is
  synchronous.
- **2 — Parallel** (~10 agents). One engineer orchestrates five to ten agents
  on separate worktrees; the agent checks its own work; you review final diffs.
  The bottleneck is reviewing six streams of output and steering them.
- **3 — Supervised autonomy** (~100 agents). The agent writes nearly all the
  code, "did you read the code?" becomes "what context was the model missing?",
  and maintenance runs continuously in the background. The bottleneck is trust
  in the loop and decision throughput.
- **4 — AI-native** (~1,000+ agents). The loop is closed, most agents are
  kicked off by other agents, you steer by intent and monitor by exception.

We keep the source's numbering here, step 0 included, even though MoE was never
on that rung — inventing a parallel scheme would have cost the table's one real
gift, which is not the aspiration but the bottleneck column. Every rung names
the thing that stops working when you try to climb. Read backwards, that column
is a to-do list.

At the time we read it, MoE sat squarely at step 2. What follows is how it got
there, and what it cost to leave.

## Step 1: the session was the unit

The original problem was not code quality. Agents were already good at code.
The problem was that running several agent threads meant chat-history
archaeology: the design lived in one scrollback, the test evidence in another,
and all of it died when the session did.

So MoE's first bet was that the *artifact*, not the conversation, is the unit
of work. Every stage of a run writes a short canvas — a compressed statement of
what was decided, readable by the next stage without replaying the chat. Every
turn lands as one commit on the bureaucracy's `main` branch, with trailers that
scope the journal by run, document, and workflow. Git provides the checkpoint
and preserves the history when you [undo a landed journal
change](concepts.md#runs-stages-and-canvases).

Everything MoE became later is downstream of that. A machine can only act on
its own history if the history is legible, and a canvas is legible in a way a
transcript is not.

The second bet, made at the same time, was that agent behavior belongs in
markdown rather than in Go. `SOUL.md` set the operating philosophy; a stage
fragment set the lens for the current stage; the twin recorded project intent.
When an agent got something wrong, the fix was an edit to the file it already
read. That rule is why the later steps were cheap: teaching the harness a new
kind of judgment mostly meant writing better prose. It also let the prompts
accrete technique, and in 2026-12 MoE reversed it: `SOUL.md` went, and the
fragments now say what a stage must deliver rather than how to work (see [How
Agents Are Steered](concepts.md#how-agents-are-steered)).

## Step 2: the bang

Step 1's bottleneck is your attention, and the path off it is running several
agents at once with a self-verification loop you trust.

Parallelism came first, and structurally: every stage that touches source runs
inside a per-run sandbox clone — `git clone --local --shared --no-checkout`
against the project submodule, one per run. Two runs on the same project never
share a working tree, index, or refs. That includes stages that only *read*;
a stage asked to check a claim against the source gets a clone rather than
reasoning from memory. Named workspaces cover the case where build cache or a
warm dev server needs to outlive a run.

Self-verification came as the sdlc ladder: design → code → review → test →
push. `review` was a senior-engineer pass with bounded latitude to fix in
place; `test` exercised the change; `push` was fast-forward-only behind the
project's own hook scripts. Nothing merged that hadn't walked all five. In
August review moved after test to become the last gate (`94af0e5`), and in
November code and test became one build stage; [The
Un-Changelist](un-changelist.md#trust-did-not-come-from-adding-another-judge)
says why.

And then the lever that made the whole thing pay: the bang. At the end of every
stage MoE prints a chain prompt, and what you type there decides how far the run
travels without you. `!` runs the next stage and parks. `!<stage>` runs to a
named gate. `!!` ships this run. The former three-bang rung shipped it and rode
on into the next chained run. Stage flags mirrored that vocabulary.

That is where the economics turned. You shaped a few runs during the day,
chained them into a sequence and invoked the three-bang rung once on your way
out. The chain coded, reviewed, tested, and shipped overnight on capacity a
flat-rate subscription already paid for, and each run was still gated,
journaled, and revertible in the morning.

Which brings you to step 2's bottleneck, exactly as advertised: reviewing the
output, and — the part the table doesn't say out loud — deciding what should
have been in the chain at all. MoE could execute a queue faster than one human
could fill it thoughtfully.

## Step 3: the pulse

*This section follows the pulse from its July 2026 introduction through the
retirement of twin as a workflow.*

All of MoE's backlog inflow was operator-authored (ideas, chat sessions) or
incidental (followups captured while a run was busy doing something else).
Nothing in the system went *looking* for work. And as inflow grew, the backlog
itself became the bottleneck: nothing helped decide what to pull next.

We had tried to fix that twice before. `audit` was a plan-then-report workflow.
`pdlc` was a robo-PM. Both died to "chat sittings filing followups", and both
post-mortems named the same two gaps: no *occasion* — nothing fired them, so
you had to remember — and no *headless* mode, so a survey cost a synchronous
sitting. A chore you have to remember to do is not a solution to having too
many chores.

The pulse solved the occasion problem by not being a thing you invoke. It fires
at the *tail* of run traffic — sdlc close, sdlc push, twin close. The occasion
is "work just landed," which is exactly when there is something new to notice.
Nothing fired on a clock. The one clock MoE carries came later, and all it does
is wake the machine to run this same survey.

A pulse is a read-only headless sweep of one project: recent journal, drift
between twin and code, the open backlog, plus context the harness computes and
hands over because the agent can't cheaply derive it — pending twin
observations, recently settled runs, live chain state, and a GitHub block
covering merged PRs and default-branch CI, since work that lands outside moe is
invisible to a journal-only sweep. The sandbox is read-only on both legs. The
agent writes a report and a fenced-JSON gate; the harness reads the gate and
acts.

The gate is where the interesting part accumulated. It started as one channel —
`reflect.due`, minting a twin-reflect run when the recorded canon had drifted
far enough behind. Then it grew `spawn`: a list of proposed fix runs, each of
which the harness mints as a *parked* sdlc run with its design canvas seeded.
The bar for a spawn entry is taught in the stage fragment rather than enforced
in code — mechanical, bounded, verifiable — because the harness has no basis
for judging which entries to trim, and the parked queue is itself the review
gate.

That crossed a line vision.md had drawn, and the design said so rather than
smuggling it. The line was redrawn as: **the pulse makes runs, but never runs
them.** Execution stayed operator-rooted.

The rhythm this produced is worth stating plainly, because it's the whole
argument for the design: across 2026-07-17 to 07-19, sixty-six pulse sweeps
fired on the `moe` project. None of them were scheduled. Each one rode the tail
of work a human had already chosen to land.

The gate's two channels have since collapsed into one. `reflect.due` was
deleted and a spawn entry grew a `workflow` field (`sdlc` by default, `twin`
for a reflect), which took the reflect's harness-fixed placement rule with it:
where a reflect lands is now an ordering claim the agent makes in `chain`,
priced against the same bar as everything else it queues. One grammar, one
placement mechanism, one consent gate — and the guards that matter (one twin
run in flight, no reflect over unrecorded twin edits) stayed exactly where they
were, in the mint. What changed later is only what the pulse does when the
first guard fires: a pulse-side ask for a reflect is a nomination, so an
already-open pass is mapped onto rather than refused, and the gate never has to
know which case it is.

That channel is gone too. The twin folded into sdlc — any stage may edit the
five documents, checked on the way out — so there is no reflect to nominate
and the `workflow` field has one legal value again. See
[un-changelist.md](un-changelist.md).

## Step 4: the fourth bang

*The fourth bang and the guards below belong to the summer 2026 chain era.*

Which left the last gap. The pulse could find work and open it, but the runs it
opened sat parked, and it wrote a prose paragraph called `## Pull next` ranking
the backlog for a human to read.

Nobody read it. That paragraph is now deleted, and the replacement is the
sharpest lesson in this memo: **a ranking nothing consumes is not a ranking.**
It was replaced by lane order the pulse actually stamps — real
`MoE-Chained-To` edges on real runs, which the dash, the chain editor, and the
ride machinery all read from one source.

So the pulse learned to groom. A gate channel names where spawned runs should
*go*: chained onto an existing run, spliced mid-thread, gathered under a named
head, or self-rooted. The primitive is not "make a chain" but "chain after an
existing item" — heads became an optional naming convenience rather than a
container. Sprawl is not a problem to prevent, because the groomer is the
merge: stray threads are exactly what a later pulse consolidates by moving one.

And then the last door: a sweep's final act can be to kick the thread it just
groomed. Work can now find itself, order itself, and start itself.

That is a real change in kind, and it needed a consent surface that wasn't a
review screen — a gate that needs a human doesn't survive contact with a cascade
nobody is watching. The answer was a fourth bang. The three-bang rung rode a
chain **statically**: the machine could not grow the ride, and groom placements
landing inside the ridden unit got redirected out. The four-bang rung rode
**dynamically**, granting the sole license for the machine to extend a ride
mid-flight and for a tail pulse to kick its own thread.

It is a consent notch, not a distance notch — the two set the same ride flag
and differ only in the mode the invocation carries. The reasoning was blunt:
an operator who kicks a three-run chain expecting three runs should not wake up
to twelve merges. The grant is typed, process-wide, and dies with the process.

## What carries the weight

Three structural guards sit on the self-kick, and each is
impossible-by-construction rather than restraint-by-good-manners:

The ride must be **dynamic** — a fourth bang a human typed upstream. A plain
push and `!!` fire no pulse; a three-bang tail may groom but cannot kick. The
surprise ride is not a thing the machine promises to avoid; it's a thing it
cannot do.

The spawner must be **unchained**, which is a re-entrancy guard: a ride already
picks up its own tail growth, so nested rides can't stack.

And the thread must have a **settled design** with no live session at its root.
That includes machine-baked work, chore-authored work, and a run the operator
has moved past its first stage; a seed-only root stays with the operator.

Those guards apply afresh at every tail. A kicked ride may groom, spawn, and
kick another generation without a structural depth bound. Each generation is
still visible on the dash and still passes test and review; the ride ends when
a survey adds nothing. Ctrl-C is the operator's brake on one already in flight.

Underneath those, nothing that made step 2 safe was traded away. A clock did
arrive since: an armed `moe serve --dynamic` carries a resident heartbeat that
looks at each project's board every five minutes. It only wakes the machine to
look, and every guard that follows applies to the sweep it fires exactly as it
applies to a typed one. The survey sandbox is read-only; the agent proposes JSON
and the harness stamps it. Every ridden run still walks test and review. Every
merge is still fast-forward behind the push hooks. Parked chains never move on
their own — appending to a parked chain is curation, not execution. And the
retreat is built in: stop typing the fourth bang, stop the armed serve so no new
sweep starts, or Ctrl-C a sweep already in flight — in its Rex block, when Rex
hosts it.

## After the ladder: the clock is the only trigger

*This section describes mid-August 2026, when serve's heartbeat became the only
automatic pulse (`287bd27`, `c9b1476`, `4952b08`). What came after is in the
next section.*

Step 4 left two mechanisms firing pulses: the heartbeat, and the older
ride-tail path, where every run-traffic verb inside a ride swept at its
chain's momentary tail. The two overlapped, and the overlap bit.

Under a dynamic ride, each kicked ride's own tail fired a nested pulse that
started the *next* parked thread. Control came back to the outer kick loop
with its snapshot stale, so N parked threads produced N real rides but
N(N+1)/2 `pulse: kicking` lines. The log asserted starts that never happened,
in the one section whose whole ethos is being the operator's account of an
unattended night.

The fix was subtraction: ride-tail pulses are gone. Serve's heartbeat is the
one automatic pulse; `moe pulse new` by hand is the manual valve. With no verb
firing a sweep in-process, the kick loop is the only walker, so a sweep's
picture of the board stays the board it walks and every "kicking" line
announces a start that happens.

The fourth bang went with them. The four-bang rung existed to say "tail pulses
may groom onto this ride and kick"; with no tail pulses it changed nothing, and
a consent rung that changes nothing teaches a false distinction. The three-bang
rung then became the top typed rung: ship and ride the chain as it stands. The
dynamic rung survives where it still means something —
`moe pulse new --dynamic`, the verb the clock calls, which `moe serve --dynamic`
stands behind.

What that trades is recursion for cadence. A generation's follow-on work used
to start the moment its ride's tail groomed it; now it waits for the next tick
(≤5 minutes) or a hand-run pulse. The open-ended machine walk survives — each
sweep's kick loop rides the whole board, each ride's commits re-arm the moved
leg — but the clock owns the pacing. That is the point, not the cost: the
direction is that more and more happens automatically, and the clock is where
that autonomy grows, not the bang grammar.

## One run at a time

The August shape still had chains: a sweep could groom parked runs into an
ordered thread, and its kick loop rode every thread on the board. By November
the operator wanted something simpler: a server that works through authorized
work one thing at a time. Chains, it turned out, mostly worked around not having
a server that picks the next run.

In November 2026 the chain went (`f817535`). One survey in the root project
`_cabinet` stood for the bureaucracy itself (`04637eb`). It read every
project, named one `next` run with a reason, and the harness rode that run.
The next sweep chose again. A dependency was a sentence on the blocked run's
canvas for the survey to read. Recomputing order spared the operator from
sequencing the work by hand and cost a survey before every run.

The typed grammar shrank with it. The three-bang rung existed to ride a chain,
so with no chains it had nothing left to say. `!!` is the ship gesture now, and
an old `!!!` typed at the prompt is read as `!!` (`e448159`).

The rest of November filled in what one survey needed to be steerable from
outside a terminal:

- **The pulse kept intents.** It wrote each intent's status, linked the
  runs that served it and could open or close an outcome-shaped intent when
  it could show the case (`5c2b581`, `c2dd77e`). The operator wrote
  direction and the pulse kept score.
- **One MoE conversation.** The web and terminal shared original exchanges
  and explicit guarded handoffs. It replaced project-chat continuation and
  the one-sweep pulse-note queue. Today new messages go to the [web
  conversation](workflows.md#moe-conversation). The CLI can read [original
  exchanges](reference.md#original-moe-exchanges) and [historical project
  chats](reference.md#after-an-upgrade).
- **Automatic work beside human sessions.** The heartbeat used to hold a project
  out of a tick while anything was live in it or after a human commit there. Now
  a human session holds only its own run, and the operator who wants the machine
  quiet says so with a journaled pause, which in November expired after 24 hours
  (`9beb54d`, `f548428`). Today's pause holds until it is lifted; see [the
  heartbeat](workflows.md#the-heartbeat).
- **Filings landed at once.** Every successful turn harvested its followups,
  lore and twin notes as it ended, with no review screen in between
  (`a4cef47`). In December agents began writing those filings directly and
  the harvest went (`2f303a1`); see [The
  Un-Changelist](un-changelist.md#trust-did-not-come-from-adding-another-judge).

## What we're still finding out

In December 2026 the operator took back the ordering. The docket stores the
work they have admitted in the order they want it done. The armed heartbeat
picks eligible work mechanically, one start per tick. Review kept two
judgments close to the work. It can link an open intent the run serves and
nominate a judged chore whose condition the change meets. See
[The Un-Changelist](un-changelist.md#a-queue-was-the-wrong-answer-twice) for
why the survey went away and [Docket](workflows.md#docket) for today's
procedure.

The level-4 intent recorded eleven machine-opened runs among the previous
thirteen on August 17, 2026. That met the first half of step 4 at the time.
The second half is still the open question. Can an operator steer by intent,
monitor by exception and leave routine kicking to the clock?

The bottleneck, as the table promised, has moved again. It is no longer
attention, or review, or the backlog. It's judgment about what's worth doing —
and that is a much better problem to have.
