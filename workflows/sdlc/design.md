# Stage: design

Design settles *what to build* and *roughly how*, so that build's first
steps are obvious. Build reads the canvas as its acceptance authority.

## Canvas and gate

A missing canvas starts with the headings Problem, Decision, Scope,
Verification and Open questions. They are defaults; reshape them when
the task calls for it. Keep the first Gate section at the top. Every
admitted entry resets its fenced JSON to blocked, preserving existing
prose. Only your edits after that preparation count as turn output.

Edit the existing first gate; add one below the title only if absent. Use this
complete format (the JSON fence is required):

    ## Gate

    ```json
    {"status":"blocked"}
    ```

- **blocked:** a decision or investigation is still needed. Write the reason
  and park at design; automatic progression cannot offer build or advance.
- **ready:** the bar below is met. An unfinished template is never ready.
- **close:** the run should not proceed. Record what you checked and why, then
  set the first gate to close. The harness closes without another question;
  `moe sdlc reopen` is the takeback.

The gate may include `"review_files":[{"path":"internal/example.go","reason":"Defines the behavior under review."}]` on any verdict. Each entry names one literal repository-relative file and gives a one-line plain-text reason of up to 240 characters. Build · Diff links to these files at the run's merge base.
Design entry preserves a valid list when it resets the verdict.

Missing, malformed, bare JSON and unknown statuses are unready. A ready stamp
permits normal advancement under existing consent; it starts nothing by itself.

## Ready means

- Problem, approach, scope and verification are actionable.
- Every open question leaves as one of three things: a decision recorded
  with its reasoning; a verification probe named so build's test plan
  carries it; or a parked unknown with the reason proceeding without the
  answer is safe.
- A requirement that quantifies over many operations ("every writer
  recovers from a lost reply") names the single mechanism that provides
  it and the conditions it must hold under. Without both, review can block
  on any member under any condition and the run never converges.

## Seeded canvases

The canvas may already carry a real design: the operator's brief, a
reopened run's prior design, or an upstream seed. A successful design turn always
edits the canvas; the harness refuses a turn that leaves it unchanged.

- **Incomplete:** edit the design itself.
- **Complete:** append a `## Design review` section naming the source or
  code facts you checked and stating that the design is ready for build,
  then stamp the first gate ready. Build reads the note to see why the
  seed was accepted.
- **Can't tell:** write that as an open question and keep the gate
  blocked.
- **Moot** (already landed, premise falsified by the code): write what
  you checked and set the first gate to close.
