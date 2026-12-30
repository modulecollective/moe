# ▓▒░ MINISTRY OF EVERYTHING ░▒▓

Ministry of Everything (MoE) is a command-line tool for getting finished work
out of coding agents. You describe a change. [Claude
Code](https://claude.com/claude-code) or [Codex](https://chatgpt.com/codex/)
designs, builds and reviews it. MoE ships the change at the push stage.

Coding agents are good at one task in one sitting. The trouble is everything
around the sitting. The design lives in one chat's scrollback and the test
results in another. Close the terminal and the context goes with it. Run five
agents at once and you become the person who has to remember what each one was
doing.

We think the fix is to keep the work in files, not in chats. MoE is built on
three ideas:

1. **The work leaves a written record.** Design, build and review record
   decisions and evidence in markdown canvases. The next stage can read those
   files to see what was decided and what was tested.
2. **The journal saves each turn.** Each stage turn commits its canvases, the
   agent's transcript and the input you gave it to a private Git repository
   called the bureaucracy. Code waits on the run's branch until push ships it.
   You can stop, come back next week, see what happened, and undo it. An agent's
   scratch files are not kept.
3. **You choose how far it goes alone.** Run one stage and look at the result.
   Or tell a run to ship itself. Or put work on the docket for an armed
   server to pick up later.

MoE is for one person. There are no accounts and nothing is shared; [One
operator, on purpose](#one-operator-on-purpose) says why. MoE uses these same
stages to ship its own changes.

## A Quick Taste

Set `$VISUAL` or `$EDITOR` first; [SDLC](docs/workflows.md#sdlc) covers scripts
and the other flags. Open a run for the change and write its brief: `moe sdlc
new` opens that editor on it, and `my-project` is the ID `moe project add`
printed when you [registered the project](#install):

```sh
moe sdlc new my-project/add-batch-support
```

The brief becomes the design canvas, and MoE offers to start the design stage,
where the agent turns your note into a plan you can review. When it ends, MoE
asks what to do next. Type `!!` to have the run build, review and ship without
you. Type `!` to run just the next stage and stop there for a look. The full
set of answers is in [The chain prompt](docs/workflows.md#the-chain-prompt).

## Leaving It Running

Agents have made careful work cheap. When a designed, reviewed, tested change
costs one conversation and two keystrokes, the discipline that used to be
overhead becomes the default path. What still costs is coordination: opening
work, handing context forward, checking progress, writing down the lessons
that should shape the next run. So coordination is what MoE automates.

To leave work for later, park a run with its brief and put it on the docket.

```sh
moe sdlc new --park my-project/improve-import-errors
moe docket add my-project/improve-import-errors
```

Run `moe serve --dynamic` to arm the heartbeat. Every few minutes it checks the
docket and can start the entry at its top, carrying the run through its stages
from design, subject to the run's gates. Without `--dynamic` or
`MOE_SERVE_DYNAMIC`, `moe serve` serves the web UI with the heartbeat unarmed.
See [The docket](docs/workflows.md#docket) for order and holds, and [The
heartbeat](docs/workflows.md#the-heartbeat) for timing and pause.

That is where the economics turn. Shape a few runs during the day, put the ones
you want done on the docket in the order you want them, and step away. The
server uses capacity your flat-rate subscription already pays for, and each run
is still gated, committed and revertible in the morning. When a run needs your
judgment, send it a sentence with `moe input add` or from your phone through the
web UI; [Seeing and steering a running
run](docs/workflows.md#seeing-and-steering-a-running-run) covers the other
controls.

![Ministry of Everything Screenshot](./docs/moe-screenshot.png)

## Is It For You?

You might want MoE if you:

- run several agent threads and want to resume them without digging through
  chat history;
- want agents to work from written designs, test evidence and review notes
  rather than one long prompt;
- want follow-up ideas, project direction and lessons learned to feed later
  runs on their own;
- would rather steer by stating direction and reviewing what merges than by
  starting each run yourself;
- want recurring maintenance to show up as ready-to-open work instead of living
  in your memory;
- pay for a flat-rate subscription that sits idle sixteen hours a day;
- prefer explicit CLI commands and Git history to a hosted product.

## One Operator, On Purpose

MoE is deliberately single-operator. There are no accounts, no sharing, and no
multi-operator coordination surface — that is a recorded non-goal, not a
feature that hasn't been built yet.

The reason is what capture buys. MoE commits the work as it goes: stage turns,
canvases, agent transcripts and the MoE conversation, in a private journal.
That record is what makes work resumable, auditable, and reusable — and it is
only comfortable because the journal is yours alone. Do the same across a team
and you inherit consent, privacy, and signal-to-noise problems that reshape the
whole system: who reads whose transcripts, what gets redacted before capture,
whose judgment a shared twin encodes.

So MoE is social in exactly one direction: between one operator and their
agents. That relationship is what accumulates — canvases, twin, lore, and
backlog are its shared memory — and the harness's whole job is to make that one
relationship compound rather than to coordinate many.

## Install

Requires Go 1.26+, Git, and at least one agent backend on your `PATH` and
signed in: [Claude Code](https://claude.com/claude-code) for `claude`, or Codex
for `codex`. GitHub pull requests and CI checks also need an authenticated
[`gh`](https://cli.github.com/); see [Ship Route](docs/reference.md#ship-route).

```sh
go install github.com/modulecollective/moe/cmd/moe@latest
```

Then initialize a bureaucracy — the private Git repo where all runs, canvases,
and project registrations live — and register a project:

```sh
mkdir my-bureaucracy && cd my-bureaucracy
moe init
moe project add <repo-url>
```

`moe init` offers to make the first commit, and `moe project add` prints the
project ID that run names start with. The journal stays local until it has a
remote to publish to; [Publishing the
journal](docs/reference.md#publishing-the-journal) covers `--remote` and the
first `moe sync`.

`moe serve` prints the address of the web UI. Start on the Board for runs, the
Backlog, the docket and the controls to steer work. Open a project hub for its
registered chores and [Activity](docs/workflows.md#project-activity). MoE uses
`claude` unless you choose otherwise. With only Codex installed, run `moe agent
codex` once after `moe init`. The [model
stylesheet](docs/reference.md#model-stylesheet) covers choosing a backend and
model, and `moe help` lists every command.

## The Workflows

Each workflow is a small ladder of stages; a run is one pass through the
ladder. One line each here — [docs/workflows.md](docs/workflows.md) has the
full treatment.

| Workflow | Stages | Use it for |
| --- | --- | --- |
| [`sdlc`](docs/workflows.md#sdlc) | `design` -> `build` -> `review` -> `push` | designed code changes with a ship gate |
| [`intent`](docs/workflows.md#intents) | one `intent` canvas, edited through verbs | standing direction and goals for a project |

Use the [MoE conversation](docs/workflows.md#moe-conversation) to ask about
current work or request a run.

Four bureaucracy-side artifacts have no workflow of their own — project
[hooks](docs/workflows.md#hooks), [chores](docs/workflows.md#chores), [knowledge
topics](docs/workflows.md#knowledge), and the [digital
twin](docs/workflows.md#twin). [Hooks And
Environments](docs/reference.md#hooks-and-environments) says how to land an edit
to any of them.

## Going Deeper

- [docs/workflows.md](docs/workflows.md) — how to drive each workflow:
  commands, stages, and cascades.
- [docs/concepts.md](docs/concepts.md) — the moving parts: runs and canvases,
  the bureaucracy repo, sandboxes and workspaces, feedback channels, and how
  agents are steered.
- [docs/reference.md](docs/reference.md) — the command catalog, the server,
  Codex setup, shell completion, hooks/dev-env/secrets, and cleanup and
  recovery.
- [docs/evolution.md](docs/evolution.md) — how MoE moved from supervised
  sessions to automatically riding the work you put in order.
- [docs/un-changelist.md](docs/un-changelist.md) — what removed experiments
  taught MoE about services, workflows, queues, memory, and trust.
- [docs/walkthrough.html](docs/walkthrough.html) — a 30-minute slide deck
  through the source tree, from `cmd/moe` to the heartbeat. Open the file in a
  browser from your clone; GitHub shows it as source.

## Status

MoE is pre-1.0 and under active development. The command surface, file layout,
and trailer conventions can change. Expect sharp edges.

## Contributing

Please don't contribute :-) Not accepting issues or PRs right now. This is one
firm's internal tool, shared in case it is useful.

## License

MIT. See [`LICENSE`](LICENSE).

## References

- [Module Collective: Building a Ministry of Everything](https://www.modulecollective.com/posts/building-a-ministry-of-everything/)
- [Module Collective: Reflecting on the first 750 runs of the Ministry of Everything](https://www.modulecollective.com/posts/reflecting-on-750-runs-of-moe/)
- [Boris Cherny: Steps of AI Adoption](https://claude.ai/code/artifact/bfdfaef9-bc62-4dfe-ba9e-c58a26c9accf)
- [Salvatore Sanfilippo: Control the ideas, not the code](https://antirez.com/news/169)
- [Anthropic: Effective Harnesses for Long-Running Agents](https://www.anthropic.com/engineering/effective-harnesses-for-long-running-agents)
- [Martin Fowler: Harness Engineering](https://martinfowler.com/articles/exploring-gen-ai/harness-engineering.html)
- [Chad Fowler: The Phoenix Architecture](https://aicoding.leaflet.pub/)
- [Andrej Karpathy: LLM Wiki gist](https://gist.github.com/karpathy/442a6bf555914893e9891c11519de94f)
- [Alasdair Monk: Quality Software](https://x.com/almonk/status/2079461952577802549)
- [Stanislav Zmiev: The Bitter Lesson Ate Your AI Factory](https://zmievsa.org/posts/the-bitter-lesson-ate-your-ai-factory/)
