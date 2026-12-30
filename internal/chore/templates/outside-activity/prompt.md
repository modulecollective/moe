# Summarise outside activity

Record work that reached the project's default branch outside MoE.
In the materialised `moe-context` skill, use the project activity lookup
with source `outside` and exclude the current run. Start at the newest
earlier summary's endpoint, even after a quiet check. Inspect its canvas
at the reported publication revision if the endpoint is unclear.
Only a successful lookup with no prior summary starts at the root
commit and includes the work it introduced. If the lookup fails or the endpoint
remains unclear, name the gap in the canvas and leave the Design gate
blocked.

The endpoint is the default branch tip fetched in this stage's source
clone. Leave a short headline, the normal Design gate, and a `## Summary`
section beginning with the following line. Use full commit IDs and
source commit dates. Equal endpoints are valid.

```
Range: <full-from>..<full-to> (YYYY-MM-DD to YYYY-MM-DD)
```

Summarise the themes, what changed, who was involved, and why where the
history says. Omit work MoE landed, naming those runs only when outside
work built on them. The journal records landings as `MoE-Merged: <sha>`.
Work that cannot be attributed to MoE counts as outside. If the covered
range held no outside changes, use the headline **No outside changes**
and record the range checked, with any explanation.

Update the project's `digital-twin/` and `knowledge/` where the range
changed what they say. File any larger edits as a new run. Publish the
summary and any updates by stamping the Design gate
`{"status":"close"}`. The run closes at Design and ships no source change.
