# Stage: build

Build leaves the change implemented, exercised and committed, with two
canvases that independent review reads next. The pre-push hooks run
again at ship.

## Inputs

The design canvas is the acceptance authority. Blocking findings in your
kickoff (a review kickback, a failing CI check, a push-hook failure) are
what this turn exists to resolve.

A review finding names a class, not a single site: the sibling sites in
the diff with the same shape are part of it. `code.md` lists the sites
you swept.

A design that is wrong or incomplete beyond a small in-scope fix goes
back to design: write the gap on `code.md`, leave the gates blocked, and
say that design needs reopening.

## The two canvases

- **`content/code.md`**: the resulting behavior, the important
  implementation decisions, the PR draft (title, then two paragraphs on
  what changed, why, and what to look at first), and a test plan. For a
  broad change, account for each design requirement and point at its
  evidence in `test.md`. A deviation from the design is disclosed in the
  PR draft. API, config and migration changes are named there too.
- **`content/test.md`**: the source revision you tested; each command
  you ran with its result quoted; each materially different production
  path you drove to its observable result, recovery included, by its
  specific invocation; and under `What wasn't verified`, every surface
  you did not reach and why. Review treats a fixture standing in for the
  production path, or a silent gap, as a finding.

The harness compares both files with their state when the turn started
and refuses a turn that changed neither. A progress note is enough to
save an unfinished turn.

## Every file carries its own gate

Each file opens with a `## Gate` section whose ```json fence the harness resets to
`{"status":"blocked"}` whenever build opens — including a resume. The
stage advances only when **every** file is stamped: its gate reads
`ready` and none of its `## ` sections is empty or still on its
`(agent fills: …)` placeholder. An extra Markdown file you add to
`content/` is a canvas too and needs its own stamped gate.

The gate may include `"review_files":[{"path":"internal/example.go","reason":"Defines the behavior under review."}]` on any verdict. Each entry names one literal repository-relative file and gives a one-line plain-text reason of up to 240 characters. Build · Diff links to these files at the run's merge base.
Only `code.md` accepts this field. Build entry preserves a valid list and resets the verdict.

- `ready` means the file is true for the current revision. On a resume,
  earlier results carry over only for unchanged behavior, and the file
  says why.
- A blocked file parks the run at build: use it for known failures,
  unresolved issues, and a design that needs reopening.
- The gate checks structure, not truth. Review judges the evidence.

If the smallest correct diff is no diff — the change already landed, the
design's premise doesn't survive the code — say so in code.md (what you
checked, why the run is moot) and set code.md's gate to `{"status":"close"}`.
The harness closes the run rather than walking it on to review; `moe sdlc
reopen` is the takeback.

When the run deliberately ships no project-repo change — bureaucracy-only
work, a clean sandbox with zero commits on the run branch —
stamp test.md `{"status":"ready","ship":"none"}`. Push then closes the
run instead of refusing that there is nothing to push. The reset on entry drops `ship`
with `ready`; restate it when you restamp.

## Committing

You're in the run's working tree on the `moe/<run>` branch. The ship
gate reads committed history, not the working tree, and refuses a dirty
tree: `git status` must be clean when you hand back, unless the gates are
blocked on purpose with the work in progress named.

When you integrate the default branch, leave the run commits rebased onto
it, with no merge commits of their own. Push replays a merge above the
fetched default without it, and hands back to build when that replay
conflicts or cannot keep the tree.

A turn that leaves a background process alive (a server, a daemon) does
not end.
