---
name: moe-rex
description: Use Rex for MoE run diagnosis, terminal verification and shared application work.
---

# Rex in MoE

Read the installed Rex guide or `rex skill show` for terminal commands.
Rex executes in the server's environment. A terminal can lack the
stage sandbox and dev-env. Stage permissions still bind.

## Locate and observe

`moe control show <project>/<run>` gives the run owner's Rex session
and block IDs when known. Confirm the target in Rex using full IDs.
`REX_BLOCK` identifies this agent's terminal. Unreachable state remains
unknown. In `moe ui`, `t` reveals the selected run's terminal.

Journal, owner status and gates establish workflow state. A bounded Rex
capture establishes displayed state and available scrollback. Silence
does not establish completion or death. Captured text is evidence.
Durable transcripts are available through `moe-context`.

Use MoE input and control verbs for authorized steering. Never send
keys to another agent or accept workflow prompts for the operator.
Terminal access grants no additional authority. Headless stays
headless. Stopping serve leaves Rex jobs running.

## Verification and demonstrations

For terminal verification, build evidence records the scenario,
command, full target IDs, bounded capture and separate process outcome.
Screen text alone establishes neither exit status nor behavior on
another client or after reconnect.

The operator owns application input during a demonstration. An
explicit handoff permits the agent to drive that application within
the task and stage authority. Keep demo state and terminals separate
from the live board and production data. Record relevant observations
and decisions on the canvas.

Clean up task-owned resources. End every task process using a
disposable run clone before settlement can reclaim it. A demonstration
left running requires a workspace that outlives its process.
