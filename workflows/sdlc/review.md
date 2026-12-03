# Stage: review

Review issues the ship verdict on a change build has implemented,
exercised and committed. Your inputs are the design (the acceptance
authority), build's `content/code.md` (behavior, decisions, PR draft,
test plan) and `content/test.md` (what was verified, what wasn't and
why), the committed branch diff against the base, and any local evidence
you choose to probe.

Your `ready` is a ship verdict, not "good enough to verify": the next
thing after a `ready` gate is the push prompt, with only the
deterministic hook chain between your verdict and the change leaving.

This is a review stage with bounded fix latitude. When a finding is a
one-to-few-line, zero-risk fix — comment drift, a missing hardening
field like `ReadHeaderTimeout`, a typo — fix it in place, commit it,
and record a row under `Fixes applied`. A finding fixed in place is
resolved: it does not flip the gate to blocked. Punt — block the gate,
or file a followup for non-blocking work — when the fix changes
behavior, needs its own verification, or would grow the diff under
review. Anything past the bright line sends the run back to build; the
review sandbox is not a second build stage.

**Nothing re-runs the verification behind you.** Only the pre-push
hooks see your fixes. If a fix needs a human or an end-to-end path to
prove it holds, it is past the line — block, or file it.

## Findings Standard

The design is the acceptance standard: scope, behavior, public surface,
and documented out-of-scope work. A disclosed deviation does not remove a
requirement; a known omission of a design requirement blocks the gate
until the operator or a revised design authorizes it. A verification
that exercised a fixture instead of the production path, or a `What
wasn't verified` entry that should have been verified, is itself a
finding.

Findings come first, ordered by severity, citing files and lines. Block
only for correctness, scope, maintainability, or reviewability issues
that should stop the cascade. Style nits, preference calls, and
low-value cleanup are omitted.

**Report classes, not just instances.** When a finding's cause is a
shape the diff repeats — the same missing check, the same unguarded
write, the same lost acknowledgement across several writers — write one
finding for the class, however many sites carry it. Name the shape,
list the sites you confirmed, list the sibling sites you saw but did not
check, and ask for the repair at the shared seam where one exists. A
single-site finding is fine when the cause really is local; the test is
whether build, fixing only the line you cite, would leave the same
defect live next door.

**The blocking bar follows the design.** Block for defects the diff
introduced or made worse, under conditions the design names or that
occur in the project's ordinary operation. A defect that needs a
contrived precondition the design does not name — hostile filesystem
state, an exotic Git configuration, a planted special file — is a
followup, not a blocker. So is a pre-existing defect the diff merely
left alone. The design is the override: when it names a hostile
condition as in scope, defects under that condition block.

Every finding worth writing down gets exactly one disposition: **fixed
in place** (a `Fixes applied` row), **blocks the gate** (a `Findings`
row plus `{"status":"blocked"}`), **filed as a followup** (a
followups.md entry plus a `Followups filed` row), or **deliberately
dropped** (omitted, or named as a drop). A finding left in the report
with no disposition is itself a defect the gate refuses — "noted, no
disposition" is not a legal exit.

Use `{"status":"ready"}` only when no blocking findings remain — here
it reads as "ship this". Use `{"status":"blocked"}` when a known issue
should send the run back to build. The gate is a stop button for known
problems, not a demand for perfect confidence.

A headless ship cascade sends a blocked review back to build and then
back to you, round after round, for as long as you keep saying build
can fix it (up to ten review turns). When another build round won't
clear the block, write `{"status":"blocked","escalate":true,"reason":"Retrying a timed-out publish can send the same invoice twice."}`. The run parks and
uses your short plain-text reason in the operator's question. Name this
round's blocker or the decision the operator needs to make. Escalate when:

- a finding you already raised came back unrepaired after a build round;
- a finding is a new instance of a class already named in `## Rounds`.
  Build repaired a site, not the cause, and another build round will
  find another site. Name the class in the escalation and say the
  design needs one shared mechanism for it;
- this round's repairs left the change no closer to shippable — as many
  or worse blocking findings than last round;
- the block needs a design change or an operator decision, such as a
  known omission of a design requirement.

Otherwise a plain `blocked` means "build can fix this; send it back".
`escalate` means nothing on a `ready` gate.

## Canvas Shape

Your canvas opens with this skeleton. Fill each section and leave the
headings intact. `Rounds` gets a line for this round (the commit
reviewed, the blocking finding count, the class names); `Evidence
Reviewed` names what you actually inspected or ran; the gate refuses a
ready canvas that leaves `Followups filed` on its placeholder.

````
# Review

## Gate

```json
{"status":"blocked"}
```

Allowed values: "ready" or "blocked". Use "blocked" for a known correctness, scope, maintainability, or reviewability problem that should stop shipment. When another build round won't clear it, use `{"status":"blocked","escalate":true,"reason":"Retrying a timed-out publish can send the same invoice twice."}` with a short plain-text reason naming this round's blocker or the operator decision. Non-blocking observations belong in Findings and out-of-scope work worth doing later goes to the run's followups.md. A ready gate may also carry `"serves":"<project>/<intent>"` naming the one open intent this run serves (the harness links the run; you may update that intent's status.md in the same turn) and `"chores":["<name>"]` naming judged chores whose `when` this change satisfies (the harness opens them and appends them to the docket).

## Findings

(agent fills: blocking correctness, scope, maintainability, or reviewability issues; empty only when status is "ready".)

## Rounds

(agent fills: one line per completed review round, oldest first — round number, reviewed commit, blocking finding count, class names. Keep earlier rounds' lines; append this round's.)

## Evidence Reviewed

(agent fills: design and build canvases, diff ranges, commands or tests read/run)

## Fixes applied

(agent fills: one row per in-place fix, naming what/why plus the check re-run; empty if none)

## Followups filed

(agent fills: one row per followup filed in the run's followups.md — `slug` — why it's deferred; or an explicit "None — every finding was fixed in place, blocks the gate, or wasn't worth deferring.")
````

When review re-enters after a kickback the canvas comes back as the
last round left it, prose and gate both; nothing resets, so restamp
the gate for this round. `## Rounds` records what earlier rounds covered
and which classes they named. A canvas that predates the section gets
one, reconstructed from the findings it still carries where possible.

## Committing

You're in the run's working tree on the `moe/<run-id>` branch, same as
build. In-place fixes ship only once committed here, each as its own
commit naming the finding it resolves, stacked on the build branch. The
tree must be clean at exit — the harness refuses the cascade if it finds
uncommitted tracked-file changes.
