---
name: moe-context
description: Read MoE canvases, transcripts, journal history, original conversation events and durable project context.
---

# Reading MoE context

The stage snapshot is the bureaucracy worktree at `{{.BureaucracyRoot}}`.
{{if .HasClone}}The separate per-run source clone is `{{.ClonePath}}`.
{{else}}No project source clone is assigned to this stage.
{{end}}
Use the stage's write permissions. Other runs, operator intents and
published lore are read-only. See `moe-bureaucracy` for filing updates.

## Paths in the session snapshot

| Context | Path under the bureaucracy root |
|---|---|
| Run metadata | `projects/<p>/runs/<slug>/run.json` |
| Canvas | `projects/<p>/runs/<slug>/documents/<stage>/content.md` |
| Multi-canvas stage | `projects/<p>/runs/<slug>/documents/<stage>/content/*.md` |
| Normal transcript and saved prompt | `documents/<stage>/thread-<agent>.jsonl` and `documents/<stage>/prompt-<agent>.md` under the run |
| Failed attempt | `diagnostics/<stage>/<attempt-id>/` under the run |
| Intent | `projects/<p>/runs/<slug>/documents/intent/content.md` |
| Knowledge | `projects/{{.Project}}/knowledge/index.md` and flat `topics/` |
| Twin | `projects/<p>/digital-twin/` |
| Portable lore | `lore/<slug>.md` |

New session worktrees omit other runs' raw transcripts and saved prompts
from disk. Their indexed blobs remain available. The active run and
durable context stay on disk. Existing full worktrees stay full.

## Published canvases and journal

For another run's latest published canvas, pin local bureaucracy
`main` once per lookup. From `{{.BureaucracyRoot}}`, with
`target_project` and `query` set:

```sh
revision=$(git rev-parse --verify 'refs/heads/main^{commit}') || exit 1
git grep -n -F -e "$query" "$revision" -- \
  ":(glob)projects/$target_project/runs/*/documents/*/content.md" \
  ":(glob)projects/$target_project/runs/*/documents/*/content/*.md"
git show "$revision:$canvas_path"
```

Here `canvas_path` is the returned repository-relative path. Cite the
commit and path together. This works with serve stopped.

For published outside summaries, use the project activity index with serve
running or stopped:

```sh
MOE_HOME='{{.BureaucracyRoot}}' moe project activity {{.Project}} --source outside
```

The index returns JSON in newest-first journal order with the covered source
range and the canvas path at `publication_revision`. A missing range leaves
the canvas available for inspection. A failed command or a nonempty
`problems` list means the lookup is incomplete.

Journal slices in the session repository:

```sh
git log --all --grep='MoE-Run: {{.Run}}'
git log --all --grep='MoE-Document: design'
git log --all --grep='MoE-Workflow: sdlc'
git log --all -- projects/{{.Project}}/runs/
```

## Stage transcripts and exact artifacts

```sh
MOE_HOME='{{.BureaucracyRoot}}' moe <workflow> log <project>/<slug> <stage> --agent <claude-or-codex>
```

`MOE_HOME` takes precedence over cwd. The workflow is in `run.json`.
The transcript filename identifies the backend. The flag is required
when both backends have normal transcripts. Log output can elide long
results and selects a normal transcript or the latest applicable failure
in journal order. It has no attempt selector.

To find omitted transcript blobs, from the bureaucracy root with
`pattern` set:

```sh
git grep --cached -l -i -E -e "$pattern" -- \
  ':(glob)projects/{{.Project}}/runs/*/documents/*/thread*.jsonl' \
  ':(glob)projects/{{.Project}}/runs/*/diagnostics/*/*/thread*.jsonl'
```

Use `projects/*/runs/` for cross-project scope. This searches the
session index, excluding unstaged edits and earlier revisions. Exit 1
means no matches. Hits can be quotes or injected material.

For exact paths, including omitted prompts and older failed attempts,
`git show ":$artifact_path"` reads the session index and
`git show "HEAD:$artifact_path"` reads the committed snapshot. For a
large transcript, redirect the successful Git read to a scratch file
and inspect the relevant original events. A failed Git read supplies no
artifact evidence. These reads leave sparsity intact.

## Original conversation events

Shared MoE conversation uses
`conversation/state.json` at the bureaucracy root and sealed original JSONL.
`moe archive` reads committed blobs in this snapshot without serve or
checkout hydration. Retired project chats remain accessible via
`moe chat log` and `moe chat cat`.

```sh
MOE_HOME='{{.BureaucracyRoot}}' moe archive --text 'deploy blocked' --limit 20
MOE_HOME='{{.BureaucracyRoot}}' moe archive --date 2026-11-29 --limit 20
MOE_HOME='{{.BureaucracyRoot}}' moe archive --turn '<turn-id>' --after 0 --limit 24
MOE_HOME='{{.BureaucracyRoot}}' moe archive --turn '<turn-id>' --event 3 --offset 0 --limit 65536
```

Search returns one hit per turn with an event sequence and a bounded
excerpt. Pass `before` back as `--before N` until zero, including on
empty pages. `--message ID` finds an original message or tool ID.
`--after N` pages a turn's events. For a large event, pass `next`
back as `--offset` until `done` to read the original JSON.

## Tools that require a full checkout

Scope any hydration to the session worktree. In that worktree,
`git config --bool --get core.sparseCheckout` reports `true` for
a sparse checkout. False or unset needs no change. For MoE's non-cone,
non-sparse-index worktree, preserve the original patterns:

```sh
patterns_file=$(mktemp "$TMPDIR/moe-context-sparse.XXXXXX") || exit 1
git sparse-checkout list > "$patterns_file" && test -s "$patterns_file" || exit 1
git sparse-checkout disable || exit 1
```

After the tool finishes, restore from the same file:

```sh
git sparse-checkout set --no-cone --no-sparse-index --stdin < "$patterns_file" || exit 1
rm -- "$patterns_file"
```

Preserve local edits throughout. Sparsity may leave modified paths on disk.
