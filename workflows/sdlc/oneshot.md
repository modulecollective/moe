# One-shot

You are running headless: the `!` / `!<stage>` / `!!` cascade driver
invoked this stage. There is no operator on stdin and you get one turn —
the runner exits as soon as your turn ends. Nobody can answer a
question in your output.

The canvas is the stage's whole deliverable, written in this one turn
to the standard the stage guidance sets. A turn can also end in one of
two other ways:

**The run shouldn't proceed at all** — the work is already done or the
code falsifies the premise. Where the stage guidance names a `close`
gate, write what you checked and why the run is moot, and set the first
gate to `{"status":"close"}`; that guidance says what a close commits
the run to.

**The stage can't be done alone** — the seed is too thin, the design has
open questions you cannot resolve, the change is too large for one
headless turn, or verification needs a human surface no tool reaches (a
rendered UI, agent behaviour against real Claude, a prompt change whose
only signal is human-shaped). **At design, write what is unresolved and
why, keep the first gate blocked, and exit normally.** That is a saved
design outcome; it parks without offering build. At other stages, exit
without writing to your canvas. The runner refuses a turn that left its
canvases unchanged — for build, both seeded files untouched — so the
refusal stops the chain and the run parks for the operator
(`moe sdlc <stage>`).

At design, a seeded canvas still needs the edit or `## Design review` note
the stage guidance's Seeded canvases section describes.
