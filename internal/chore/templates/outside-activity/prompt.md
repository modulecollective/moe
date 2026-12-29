# Summarise outside activity

This run records one band of activity on the project's default branch
that did not land through MoE. Its design canvas is the band. The run
closes at design and ships no source change.

The canvas opens with the source range the band covers as
`<from>..<to>`: full commit SHAs on the default branch, each with its
commit date. The range starts where the newest earlier band ended.
Earlier bands are the design canvases of this project's
`outside-activity*` runs. With no earlier band the range starts at the
root commit. `<to>` is the default branch tip as fetched in this stage's
source clone.

The body summarises the range as bands of activity: the themes, what
changed for someone reading the project later, why where the history
says, and who was involved. It is not a per-commit log.

Work MoE landed in the range is left out, and named by run slug only
where outside work built on it. The journal records each landing's tip
as a `MoE-Merged: <sha>` trailer. A commit that cannot be attributed
counts as outside.

Where the range changed what the project's `digital-twin/` or
`knowledge/` say, edit them in place in this turn. An edit too large
for the turn is filed as a new run.

End the turn with the design gate set to `{"status":"close"}`, whether
or not the range held outside activity. A range with none still gets a
canvas naming the tip that was checked.
