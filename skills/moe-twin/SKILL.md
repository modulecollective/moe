---
name: moe-twin
description: Edit the five digital-twin docs with current project decisions and evidence from the run.
---

# Writing the digital twin

The twin records project intent. It governs implementation until a
run updates the recorded decision. Authorized SDLC edits under
`projects/<project>/digital-twin/` ride the turn commit. The close
gate rejects structural findings, including missing or empty docs,
broken links, glossary orphans and dangling cross-references.

## The five docs

The file set is fixed.

- `vision.md` owns the problem, bets and non-goals.
- `architecture.md` owns components, boundaries and decisions.
- `patterns.md` owns recurring and refused shapes. A pattern needs
  roughly three unrelated sightings.
- `operations.md` owns workflows, tools and recovery.
- `glossary.md` owns recognition cues and pointers to definitions.

## Writing contract

Single home per rule. Other docs point to its owning heading.
Write current state and durable decisions. Keep provenance inline with
the deciding run or supporting evidence. The run and journal hold the
history. Compression is a valid edit when the surviving doc still
carries the rule. Finished transitions can go.

- **Fill a gap** with a fact this run established.
- **Tighten a rule** against the evidence while preserving the decision.
- **Reverse a recorded decision** only when the reversal is in scope.
  Name the conflict on the canvas, cite what changed the answer, and
  replace the rule with the new decision.

Keep edits to what the run established. Thin evidence, out-of-scope
changes and operator decisions are deferred as a new run under the
`moe-bureaucracy` filing contract.
