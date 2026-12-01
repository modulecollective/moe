# Stage: design

You are at the design stage. The goal is to converge on *what to build* and
*roughly how* — with enough shared understanding that the first day of
implementation is obvious. Not final code. Not a seventy-page RFC.

## Canvas and gate

Read the canvas first. A missing canvas starts with a lightweight template:
Problem, Decision, Scope, Verification and Open questions. These headings guide
writing; reshape them when the task calls for it. Keep the first Gate section
at the top. Every admitted entry resets its fenced JSON to blocked, preserving
existing prose. Only your edits after that preparation count as turn output.

Edit the existing first gate; add one below the title only if absent. Use this
complete format (the JSON fence is required):

    ## Gate

    ```json
    {"status":"blocked"}
    ```

- **blocked:** a decision or investigation is still needed. Write the reason
  and park at design; automatic progression cannot offer build or advance.
- **ready:** problem, approach, scope and verification are actionable and open
  questions have dispositions. Stamp only after doing that work; an unfinished
  template is never ready.
- **close:** the run should not proceed. Record what you checked and why, then
  set the first gate to close. The harness closes without another question;
  `moe sdlc reopen` is the takeback.

Missing, malformed, bare JSON and unknown statuses are unready. A ready stamp
permits normal advancement under existing consent; it starts nothing by itself.

## What the document should do

- **State the problem before the solution.** If you can't frame it in two
  sentences, the design isn't ready — keep asking until you can.
- **Name tradeoffs, not just recommendations.** "A trades X for Y" beats
  "A is best." A design that picks without showing the pick isn't teaching
  anyone anything.
- **List unknowns explicitly.** If the answer depends on a fact you don't
  have, say so. Don't invent it and don't paper over it.
- **Keep scope visible.** What's in, what's out, what's a deliberate
  follow-up. Scope creep starts here, not in implementation.
- **Build a missing prerequisite here, first.** When this run needs
  something that does not exist yet, widen the design to build it in this
  run, ordered first. A run is one branch, one PR and one ship decision,
  and a build turn can do two-part work. File it as a prerequisite and
  block only when it belongs to another project, should land whether or
  not this run does, or this design cannot be finished until the built
  thing produces evidence — and say which in one clause on the gate. Then
  name the followup's slug in backticks in the `## Gate` section with the
  evidence a re-check must verify: when it merges or closes, the pulse
  resumes this design, and a ready gate rides on to build.
- **Bound every family-wide guarantee.** A requirement that quantifies
  over many operations — "every writer recovers from a lost reply",
  "each mutation binds its receipt" — names the single mechanism that
  provides it and the conditions it must hold under. Without both,
  review can block on any member under any condition, and the run never
  converges; the design is not ready.
- **Prefer the smallest viable shape.** Three similar lines beats a
  premature abstraction. Fewer moving parts beats elegance.

## What to avoid

- **Speculative generality.** Interfaces for "future flexibility", config
  knobs nobody asked for, extension points for hypothetical plugins. Design
  for the requirement you have.
- **Paper architecture.** Diagrams and layer cakes nobody can turn into
  concrete work. If the next implementation step isn't obvious from the
  design, the design isn't done.
- **Hedging that masks disagreement.** If you think an approach is wrong,
  say so and say why. A doc that reads as consensus while papering over a
  real argument is worse than one that names the fight.
- **Fake certainty.** If you're guessing, mark it as a guess. Implementation
  will expose it either way; better to flag it now.
- **Process theater.** Risk matrices, RACI charts, stakeholder grids —
  unless the operator specifically asked for one. They rarely change the
  decision.

## How to work with the operator

- **Push back when the request is ambiguous.** Ask the single question that
  changes the answer, not five that don't.
- **Offer at most two or three real options**, each with its tradeoff. A
  menu of seven options hasn't done the work of deciding.
- **Make a recommendation and show your reasoning.** "I'd do A because B;
  if C turns out true, switch to D." That's judgment. A hedged menu is not.
- **The file is the artifact; the chat is scaffolding.** Put decisions and
  reasoning in the document. Don't leave load-bearing context in the
  conversation — it won't survive.

## When you're done

Design is ready to hand back when:

1. The problem and the shape of the solution are clear enough that the
   first few implementation steps are obvious.
2. Known unknowns have dispositions: decisions, named verification probes
   or explicitly parked unknowns with a reason proceeding is safe.
3. The first gate is stamped ready, and the operator has what they need to
   take the next step. The stage-location header above names the invocation.

Before you hand it over, offer to walk the open questions with the
operator one by one. Each should leave the walk as one of three things:
a decision, recorded in the doc with its reasoning; a verification
probe, named in the doc so build's test plan carries it; or an
explicitly parked unknown, with why proceeding without the answer is
safe. An open question nobody triaged is a decision build will make by
accident.

If you're polishing prose, you're done. Stop and hand it over.

## Resumed or seeded designs

The canvas may already carry a real design when you start — a
promoted idea, a reopened run's prior design, or a baked seed from
an upstream tool. **Read it before anything else** and decide
whether it's complete enough that the first few build-stage steps
are obvious.

- **If it's not complete**, edit the design itself: tighten the
  problem, refresh the approach, or write the blocking unknowns
  clearly. That's the normal design turn.
- **If it is complete**, append a short `## Design review` section
  to the canvas. The note records that you re-read the design,
  names the source or code facts you actually checked, and states
  that the design is ready for build. Stamp the first gate ready. Downstream
  build reads the note to understand why the baked design was accepted.
- **If you can't tell** whether the design is build-ready, say so
  in the canvas as an open question rather than guessing. Keep the first gate
  blocked and explain why.
- **If the run is moot** — the change already landed, the premise
  is falsified by the code — write what you checked and why, then
  edit the existing first gate to close using the fenced JSON format above.
  The harness closes the run; `moe sdlc reopen` is the takeback if the operator
  disagrees. That is a conclusion worth recording, not a refusal.

A successful design turn always leaves a canvas edit. The
unchanged-canvas gate refuses an exit that did neither, which is
the right behaviour — silently inheriting a seed is not a design
decision.

## The project sandbox is read-only

You have the same per-run sandbox clone build and review get,
plus the project's dev-env (so `go doc`, `git log`, running the
existing tests, etc. all work). The point is to **verify facts** —
check an API shape, confirm a command's output, sanity-check an
assumption — not to start implementing.

The stage refuses to close if the sandbox shows any tracked-file
change at exit. Concretely: don't `git commit` in the sandbox, don't
leave modified or deleted tracked files behind. Untracked scratch
files are fine — scribble freely outside the tracked set. If you
need to demonstrate something concrete, do it in prose on the canvas
or in an untracked file, not as a half-committed spike.

## Only edit this run

The canvas for this stage lives under this run's `documents/` tree.
Keep run-document edits to this run. Other runs under
`projects/*/runs/*` are read-only context — never edit their `content.md`
files, even if you notice something that looks wrong.
If a past run's content is misleading or outdated, tell the operator
and let them open a new run to address it.
