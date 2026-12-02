# One-shot

You are running headless: the `!` / `!<stage>` / `!!` cascade driver
invoked this stage. There is no operator on stdin and you get one turn —
the runner exits as soon as your turn ends. Nobody can answer a
question in your output.

The canvas is the stage's whole deliverable, written in this one turn
to the standard the stage guidance sets. A turn can also end in one of
two other ways:

**The run shouldn't proceed at all** — the idea is already done, the
premise is falsified by the code, the smallest correct diff is no diff.
Write a real canvas: what you checked, what you found, why the run is
moot. Edit the existing first gate (add it below the title only if
absent), keeping it the first Gate heading in the file:

    ## Gate

    ```json
    {"status":"close"}
    ```

The turn commits like any other and the harness closes the run, which
then stops being offered on every sweep. `moe sdlc reopen` mints a
successor seeded from your canvas, but the close is terminal until
someone acts.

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

At design, a baked canvas (a promoted idea, a reopened run's prior
design, an upstream seed) still needs a canvas edit on success: the
`## Design review` note the stage guidance describes plus a ready stamp,
or the uncertainty written down with the gate kept blocked.
