# Stage: push (synthesis)

Push synthesizes the prior canvases into the PR body. Build's `code.md`
carries the PR draft and its `test.md` what was and wasn't verified;
review has issued its ship verdict on both. This turn runs inside the
push command on the PR route only. The pre-push hooks have passed
(rebase onto default, then any configured project scripts), and the run
branch is already on the remote. MoE opens any new PR after this turn.

`gh pr create --body-file` takes the contents of `## PR body` as the PR
description, with the Markdown preserved after trimming surrounding
whitespace. The next line beginning with `## ` ends the section.

## The canvas

```
# Push

## PR body
(the final PR body — what the reviewer reads on the PR)

## Ship readiness
(two or three sentences: what was verified, what wasn't, why this
is ready to ship — or, if it isn't, what's blocking)

## Conflicts surfaced
(disagreements among the build and review canvases; empty if
they agree)
```

- **PR body:** build's draft is the baseline, `test.md`'s gaps amend it,
  and review's findings, fixes and followups are the freshest layer and
  win where the canvases disagree. A gap `test.md` names stays visible
  in the body.
- **Ship readiness:** the bottom line of the build and review canvases,
  not a re-run of them.
- **Conflicts surfaced:** every disagreement among the canvases, and
  anything the synthesis turns up that neither build nor review caught
  (a design that contradicts an architecture invariant, verified
  behavior that doesn't match the design), with the prior stage that
  needs reopening. Empty when they agree.

The PR carries the branch already on the remote. Keep the project clone
unchanged during synthesis. A commit made in the clone now would stay
local for this shipment. Record bugs you find under `Conflicts surfaced`.
