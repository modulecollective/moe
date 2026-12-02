# Agents working on moe

This file applies when you are editing the moe CLI itself (this repo).
It does not apply to agents dispatched by moe to work on target
projects — those get their own prompt assembled from `workflows/*` and
the sections `internal/cli/stage_prompt.go` generates.

## Ground rules

- **Stdlib only where practical.** moe is a thin wrapper around
  `claude -p`, `git`, and the Go standard library. No YAML parser, no
  CLI framework, no DAG engine, no third-party dependency without a
  reason that survives review.
- **All `git` calls go through `internal/git`.** That package owns
  the index-lock retry, the error shape, the tracing hook, and the
  refusal to start `git commit` while a merge, cherry-pick, revert or
  rebase is paused (`*git.PausedError`) — bypassing it skips all four.
  Reach for `git.Run` / `Output` / `Combined` / `Probe` / `Stream`, or
  one of the typed wrappers (`HEAD`, `HasRef`, `Upstream`, `AheadOf`,
  `LsRemoteDefault`, `RevParse`, `Status`). Raw `exec.Command("git", …)`
  outside that package fails CI.
- **Rewrap the paragraph you edit in `docs/` and `README.md`.** When
  an edit touches a wrapped prose paragraph (a bullet's body counts),
  reflow the whole paragraph to the file's ~80-column prose wrap —
  not just the lines you changed. Rewriting the front of a paragraph
  and leaving the old tail behind strands it on a stub line that
  renders as a notch and costs a later cleanup run. Code fences,
  tables, link targets, and command grammars don't wrap — leave them
  alone.
- **A doc fact has one home.** When a change touches documented
  behaviour, find where `docs/` already says it, edit that sentence,
  and link to it from anywhere else that needs it — don't restate it
  where your change happened to land. Notes that only matter to
  someone upgrading from an older binary go under "After An Upgrade"
  in `docs/reference.md`, not in guide prose. A command-catalog bullet
  in `docs/reference.md` stays at about eight lines (synopsis, what
  it's for, a link); anything longer gets its own section.

## Editing model-facing prompts

The stage fragments under `workflows/`, the sections
`internal/cli/stage_prompt.go` generates, the skills and every other
prompt moe hands an agent follow one rule: say what, not how. A sentence
stays only if it states one of:

1. the deliverable — what the stage must leave, and what its consumer
   needs from it;
2. a harness contract — anything the binary parses, resets, refuses or
   acts on (gate grammar, canvas names and required sections, commit
   requirements, entry grammars);
3. what a verdict (`ready`, `blocked`, `close`, `escalate`, `ship`)
   commits the run to, and the bar for it;
4. a boundary — what the stage may and may not touch;
5. an environment fact the agent cannot derive from where it stands.

Everything else goes: how to think, design, code, test or write;
persona and tone; a rule's rationale; a restatement of another section.
A rule's history does not earn it a place. If a cut sentence turns out
to matter, repair with a contract, a gate or better context first, and
restore the sentence only with the failing transcript cited.

Required kickoff actions and filing-time rules stay inline in the
always-on prompt; a skill name or path does not guarantee its body gets
read. Detailed, task-dependent procedure belongs in an on-demand skill.

## Before you say you're done

**Run `gofmt -l -w . && go vet ./...` at the end of every round of Go
edits.** Not optional — not even for a one-line fix, not even if the
tests already pass. If you're about to write "fixed it" or "done",
you're about to run these two commands first.

For the full race suite, run `make test-race`, the same target CI uses.

## Running moe itself

Keep cached dev-env paths valid through push. If disk pressure requires
relocating a Go cache, use the source clone's ignored `.moe/` directory.
Session worktrees are removed between stages, while pre-push hooks reuse
the run's cached environment; a cache symlink into a session worktree
will break after that session closes.

In build stage, it is OK to run `moe` when exercising the change calls for
an end-to-end CLI path. It's easy to screw up state unless you configure
things exactly right: use the run's configured dev environment and a
scratch bureaucracy, keep the invocation scoped to the surface under test,
and record the command and result in build's `content/test.md`. Prefer Go
tests for everything they can reach.

When the surface under test sits behind an agent turn — the rendered
prompt text a stage hands its agent, the sandbox boundary gate — don't
spend a live session. Put a **fake `claude` early on `PATH`** that dumps
its argv to a file and writes the stage canvas itself. Both backends
resolve their binary through `exec.LookPath` — the same seam the
`fakeClaudeOnPath` test helper uses — so real `moe sdlc` / `twin` /
`pulse` invocations against a scratch bureaucracy run end-to-end with no
session spent. Two gotchas: stage ladders are ordered (walk from the
first stage), and a build turn names its two canvases under "Your
canvases for this document are these files" rather than a single file,
so the fake has to write and stamp both (`fakeBuildCanvasesSnippet` is
the shape). Full recipe: the project's knowledge topic
`knowledge/topics/driving-moe-end-to-end.md`.

In build stage, **don't** spawn `moe serve` to check rendered HTML or
HTTP status — assert it in-process with `httptest` against
`s.Handler()` (the existing `internal/serve` test idiom). If a live
server is genuinely unavoidable, run it inside a single Bash call:
`serve & PID=$!; <readiness-poll>; <probe>; kill $PID; wait`. Never
`run_in_background` a server and never a bare blocking `moe serve` —
both detach into their own network namespace (curl from a later call
can't reach them) and wedge the turn. Browser- or TTY-only checks
can't be curled at all; record them under `What wasn't verified`,
don't defer them to a human.

## Tools worth reaching for

Go's off-putting CLIs are agent superpowers — the ergonomics that make
them awkward for humans make them clean for tools.

- `go doc <pkg>` / `go doc <pkg>.<Symbol>` — the fastest way to check a
  signature or a package's public surface. Reach for it before guessing
  an API, including on the stdlib.
- `gopls` — find-references, go-to-def, and workspace symbol search.
  Beats grepping by name when navigating unfamiliar code; catches
  shadowed names and renames grep misses.
