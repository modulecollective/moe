# Concepts

The moving parts behind every workflow: where state lives, what agents may
touch, and how they are steered. For how to drive each workflow, see
[workflows.md](workflows.md); for the command catalog and environment
reference, see [reference.md](reference.md).

## Runs, Stages, And Canvases

A workflow is a small ladder of stages. A run is one pass through that
ladder. A stage has one canvas file at
`projects/<project>/runs/<slug>/documents/<stage>/content.md` — or, for a stage
with several canvases, the Markdown files under `documents/<stage>/content/`
(sdlc build keeps `code.md` and `test.md` there). The agent reads its canvas,
talks with you, edits it, and MoE commits the turn with trailers like
`MoE-Run`, `MoE-Document`, `MoE-Session`, and `MoE-Workflow`.

Runs live under `projects/<project>/runs/<slug>/`. Each run has `run.json`
plus one document directory per stage. The canvas is the public artifact for
that stage; the raw transcript is stored beside it as agent-specific JSONL so
`moe <workflow> log` can render the conversation later.

Git is the checkpoint. Use `git revert <commit>` to record an undo of a
landed journal change. The journal is the source of truth for the history.

See [Re-Entry And Supervision](reference.md#re-entry-and-supervision) for
reading canvases and transcripts. Failed-turn diagnostics are covered under
[Cleanup And Recovery](reference.md#cleanup-and-recovery).

## Bureaucracy Repo And Target Repos

MoE has two repos in play:

- `moe/` is the Go CLI. It is a thin wrapper around `git` and the selected
  agent backend, and it ships the workflow stage fragments and skills that
  steer agents inside the binary.
- `bureaucracy/` is your private operating journal: registered projects,
  runs and their stage documents, ideas, project twins, lore, hooks, and the
  per-project guidance agents read. MoE finds it by reading `$MOE_HOME`, or by
  walking up from `$PWD` to a `bureaucracy.conf` marker.

The bureaucracy is the journal. Target projects are registered as submodules
under it. MoE materializes a project before commands touch its source, so cold
projects pay one submodule checkout and warm projects are cheap.

Code-writing stages do not edit the canonical submodule directly. They use a
per-run sandbox clone under `.moe/clones/<project>/<run>/`, created from the
target project and isolated from other runs.

## Sandboxes And Workspaces

Per-run sandbox clones are disposable and scoped to one run. Named workspaces
are long-lived working trees for cases where setup cost matters:

```sh
moe workspace new <project>/<name>
moe workspace list [<project>]
moe workspace shell <project>/<name>
moe workspace refresh <project>/<name>
moe workspace release <project>/<name>
moe workspace remove <project>/<name>
```

A named workspace can be claimed by one run at a time, but the directory
survives run close. `refresh` rebuilds cached `dev-env.d/*` output in place;
`release` clears a stuck claim.

A run binds to a named workspace with `--workspace <project>/<name>` on `moe
sdlc new`, `reopen`, `design`, `build` or `review`. A stage verb moves a run
that is already under way only while its current tree holds no commits and no
modified tracked files, since the run branch lives only there until push; the
old tree is released once the binding lands. Moving off a private clone needs
more than a clean tree; [Cleanup And
Recovery](reference.md#cleanup-and-recovery) lists what can hold it.

`moe sdlc shell <project>/<run>` drops you into the run's working tree (its
sandbox clone or named workspace, whichever it was opened with); `moe workspace
shell` does the same for a named workspace directly.

## Feedback Channels

MoE's memory improves through a few explicit channels:

- Followups are out-of-scope work noticed during a run. Agents write them
  to `followups.md`. Every successful stage turn promotes new entries to
  ideas when it ends, even when its gate stays blocked. Lore and twin notes
  harvest at the same moment. Close harvests again as a backstop. The [workflow
  reference](reference.md#workflows) lists commands for retrying a harvest.
  A `<project>/` prefix on the followup slug routes the promoted idea to that
  project's backlog. A checked line records extraction. A design that files
  a prerequisite and names it in its blocked gate can resume when that filing
  settles. See [Proposed work and the next
  run](workflows.md#proposed-work-and-the-next-run).
- The idea backlog holds work that is worth remembering but not ready for a
  full run.
- Ask about current work or request a run in the [MoE
  conversation](workflows.md#moe-conversation).
- The digital twin records project intent in `vision`, `architecture`,
  `patterns`, `operations`, and `glossary` documents. When code and twin
  disagree, the twin wins until a deliberate edit updates it. An sdlc stage
  makes that edit in place, riding its own turn commit; the stage won't close
  on a twin left structurally broken. A twin edit a run sees but shouldn't make
  goes to `feedback/twin.md`, which harvests into an idea after each successful
  turn, with close as a backstop, the same way followups do.
- Lore stores portable facts that apply across projects. Every prompt carries
  each entry's title and filename; the `applies-when` hint and the body stay
  on disk. Lore harvested from runs records the discovering run in
  `discovered-in` and later amendments from runs in `updated-in`. See
  [Knowledge topics](reference.md#knowledge-topics) for direct lore and
  knowledge commands.

## How Agents Are Steered

MoE assembles a prompt fresh for every turn. The important inputs are plain
markdown:

- `workflows/<workflow>/<stage>.md` defines the lens for the current stage.
- The stage-location header says where the run is in the ladder and what the
  chain prompt will offer next.
- Project digital-twin documents point the agent at recorded intent, each by
  absolute path and line count.
- Open project intents supply standing direction and goals: each one's title,
  opening paragraph and canvas path. The pulse and the intent workflow get the
  full bodies, and the pulse gets every project's.
- The project's knowledge index, when one exists, is named by path and size.
- Operator input — prose pushed at the run, or a question and your answer — is
  delivered to that run's next stage prompt.
- The lore catalog lists every entry by title, and the followups section
  names where to leave traces.
- Project-specific guidance such as `AGENTS.md` or `CLAUDE.md` is named
  explicitly because the agent's working directory may be the bureaucracy
  rather than the target repo.

Those inputs state what a stage must deliver and share context; they do not
tell the agent how to work. A sentence in model-facing markdown stays only if
it states the deliverable and what its consumer needs, a contract the harness
parses or enforces, what a verdict commits the run to, a boundary, or an
environment fact the agent cannot derive from where it stands. When an agent
keeps making the same kind of mistake, the repair is a contract, a gate or
better context first; a restored sentence of technique cites the failing
transcript.

## Skills

Claude Code and Codex can load a skill when its description matches the
situation. MoE ships these markdown guides.

- `moe-bureaucracy` teaches agents how to leave traces for downstream runs:
  followups, twin observations, and lore, without exceeding the current stage's
  scope.
- `moe-context` teaches agents how to read the bureaucracy as context: prior
  runs' canvases, journal trailers for slicing by run/doc/workflow, past
  transcripts, the twin, and lore.
- [`moe-rex`](../skills/moe-rex/SKILL.md) connects task-relevant terminal
  diagnosis, verification and side-by-side application work to MoE's stage
  permissions and evidence. Every session gets it; Rex's installed skill owns
  terminal mechanics.
- `moe-twin` carries the digital twin's writing contract — what each of the
  five documents owns, how much license an edit has, and the compression
  discipline. sdlc stages get it, because sdlc is the workflow that writes the
  twin.

MoE materializes the relevant skills into the session's backend-specific skill
directory with paths already filled in for the current run.
