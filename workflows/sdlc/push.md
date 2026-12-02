# Stage: push (synthesis)

Push synthesizes the prior canvases into the PR body. Build's `code.md`
carries the PR draft and its `test.md` what was and wasn't verified;
review has issued its ship verdict on both. This stage runs inside the
push command before either ship route, and the pre-push hooks (lint,
test, build, rebase-onto-default) run after it.

On the PR route, `gh pr create --body-file` reads the `## PR body`
section of this canvas verbatim — headings, links, code blocks and all —
as the PR description. On the fast-forward merge route the merge commit
body stays bare, and the canvas is the run's durable shipping record.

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

Push does not re-verify and does not change the diff; the hooks re-run
the checks, and a bug found here goes under `Conflicts surfaced`.

## Committing

Your one commit is the push canvas write, in the run's working tree.
`git status` must be clean when you hand back.
