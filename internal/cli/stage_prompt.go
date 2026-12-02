package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	moe "github.com/modulecollective/moe"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/lore"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/stylesheet"
	"github.com/modulecollective/moe/internal/twin"
)

// buildSystemPrompt assembles the `--append-system-prompt` payload in the
// order described in docs/concepts.md §"How Agents Are Steered":
//
//	stages/<stage>.md      → lifecycle-phase lens (for the doc being edited)
//	operational core       → what specifically this invocation is doing
//	project AGENTS.md      → project-specific guidance from the clone
//	upstream-change banner → prereq docs that moved since last turn
//
// Per-document fragments, overrides, and upstream-document assembly are
// expected later passes; each new source of guidance slots in as another
// (string, error)-returning block below.
//
// sandboxReadOnly renders the clone paragraph in its read-only variant
// (verify facts, don't edit) instead of the writable one. Set by
// BuildSpec for the strict-boundary stages — design, chat, pulse —
// whose close gate refuses any tracked-file change.
//
// agent is the backend name ("claude", "codex"); the twin section uses it
// to spell out the codex tool-result cap.
//
// The second return is the operator-input entry ids this prompt
// rendered. The caller stamps them delivered once the turn succeeds, so
// what was consumed is exactly what the agent was shown. Nil for the
// runs — nearly all of them — carrying no input record.
func buildSystemPrompt(root string, md *run.Metadata, docID, clonePath string, sandboxReadOnly bool, agent string) (string, []int, error) {
	var sections []string

	// Stage-location header lands before the stage fragment so the
	// agent reads "you are at code, downstream is test, then push"
	// *before* the code lens. The lens then answers "given that
	// location, here's the job." Lets every fragment stay on-topic
	// (the lens) and keeps neighbor-command names out of hand-written
	// prose — see TestFragmentsDoNotMentionNeighborCommands.
	if loc := stageLocationSection(md, docID); loc != "" {
		sections = append(sections, loc)
	}

	if frag := moe.Stage(md.Workflow, docID); frag != "" {
		sections = append(sections, frag)
	}

	// Twin-as-context: every stage gets a reference block pointing at
	// the project's digital-twin/ dir (when one exists). Lands early:
	// what the project *is* frames everything that follows.
	if ref := twin.ReferenceSectionAt(root, md.Project, agent); ref != "" {
		sections = append(sections, ref)
	}

	// Intents-as-context: the project's open intents, the operator's
	// standing direction. Lands between the twin (what the project *is*)
	// and the lore catalog (project-agnostic operational facts) — the
	// same ordering argument the lore placement records, one level up:
	// project-specific direction reads before project-agnostic facts.
	// Empty when the project has no open intents, so most turns pay
	// nothing.
	fullIntents := md.Workflow == dash.PulseWorkflow || md.Workflow == dash.IntentWorkflow
	if ref := intentsReferenceSection(root, md.Project, fullIntents); ref != "" {
		sections = append(sections, ref)
	}

	// Knowledge-as-context: one line naming the project's knowledge
	// catalog, when it has one. It used to be named only inside the
	// moe-context skill, which the 2026-11 transcript audit found Claude
	// almost never loads outside the pulse; the always-on line reaches
	// both backends. The catalog itself stays on disk.
	if ref := knowledgeReferenceSection(root, md.Project); ref != "" {
		sections = append(sections, ref)
	}

	// Lore-as-context: portable, cross-project facts catalog. Lands
	// after the intents and knowledge so project-specific context is read before
	// the project-agnostic operational facts that build on it.
	if ref := lore.ReferenceSectionAt(root); ref != "" {
		sections = append(sections, ref)
	}

	// Followups has no read-shaped reference block of its own, so a
	// nudge section names the per-run path and points at the skill.
	// Sibling of twin/lore: each of the three trace channels gets one
	// recognise-and-contribute cue before operationalCore.
	sections = append(sections, followupsReferenceSection(root, md))

	sections = append(sections, operationalCore(root, md, docID, clonePath, sandboxReadOnly))

	// Project-specific AGENTS.md / CLAUDE.md from the clone. Codex /
	// claude both walk from cwd up to the git root looking for these
	// files; under the cwd-inversion shape cwd = bureaucracy worktree,
	// so the project's clone-rooted AGENTS.md no longer auto-loads.
	// Read it explicitly and append as a section so project-specific
	// guidance still reaches the agent.
	if guidance := projectAgentsGuidance(clonePath); guidance != "" {
		sections = append(sections, guidance)
	}

	// Operator input: prose the operator pushed at this run, plus the
	// standing state of any question it asked them. Lands after project
	// guidance and before prior-run lineage — direction given *on this
	// run* reads closer to the work than the history of a run before it.
	// Empty for every run with no input record, which is nearly all of
	// them.
	inputs, deliveredIDs := operatorInputSection(root, md)
	if inputs != "" {
		sections = append(sections, inputs)
	}

	// Prior-runs lineage: when md is a reopen, name the prior run(s)
	// and the artifacts on disk so the agent reads what was tried
	// previously before substantive work. Lands after project guidance
	// (project rules first, then run-specific lineage) and is empty
	// for non-reopen runs, so the common case pays zero prompt cost.
	if priors := priorRunsSection(root, md); priors != "" {
		sections = append(sections, priors)
	}

	banner, err := upstreamChangeBanner(root, md, docID)
	if err != nil {
		return "", nil, err
	}
	if banner != "" {
		sections = append(sections, banner)
	}

	return strings.Join(sections, "\n---\n\n"), deliveredIDs, nil
}

// stageLocationSection renders the generated "Stage location" block that
// tells the agent where this stage sits in the workflow ladder and, when
// applicable, the exact invocation the operator's chain prompt will
// offer once this turn closes. Sourced from the workflow registry — the
// DAG is canonical, the prose fragments stay on the lens (what to do at
// this stage), not the location.
//
// Returns "" for unknown workflows or unregistered docIDs so an upstream
// data bug fails by producing no header rather than a wrong one.
// buildSystemPrompt drops empty sections the same way it drops a missing
// stage fragment.
func stageLocationSection(md *run.Metadata, docID string) string {
	wf, err := LookupWorkflow(md.Workflow)
	if err != nil {
		return ""
	}
	stages := wf.Stages()
	inLadder := slices.Contains(stages, docID)
	if !inLadder {
		return ""
	}

	var b strings.Builder
	b.WriteString("## Stage location\n\n")
	fmt.Fprintf(&b, "Workflow: %s — %s\n", wf.Name, renderStageLadder(stages, docID))
	fmt.Fprintf(&b, "You are at: %s\n", docID)

	prereqs := wf.Prereqs(docID)
	if len(prereqs) > 0 {
		fmt.Fprintf(&b, "\nPrevious stage: %s\n", prereqs[0])
	}

	next := wf.Successor(docID)
	if next != "" {
		// Same gate promptNextStage uses: only render the invocation
		// hint when the paired CommandGroup actually has a runnable
		// command for the successor. Stage names that live in the DAG
		// without a matching verb (idea today) get a bare stage name
		// and no hint.
		fmt.Fprintf(&b, "Next stage: %s\n", next)
		if g, err := LookupGroup(wf.Name); err == nil {
			if cmd := g.Lookup(next); cmd != nil {
				fmt.Fprintf(&b,
					"  When this turn closes, the chain prompt will offer\n  `moe %s %s %s/%s`.\n",
					wf.Name, next, md.Project, md.ID)
			}
		}
	}
	// The successor gate is what keeps this off a capture workflow. An
	// idea can now carry DesignOnly itself (`moe idea tag
	// --design-only`), and the idea workflow's single stage is also its
	// first — so without `next != ""` an operator sitting in `moe idea
	// edit --chat` would be told nobody is going to walk their open
	// questions with them. A capture workflow has no successor by
	// construction; a ride that can be bounded has one.
	if md.DesignOnly && docID == stages[0] && next != "" {
		b.WriteString(designOnlyStageNote)
	}
	if docID == "build" && md.Status == run.StatusPushed {
		fmt.Fprintf(&b, pushedBuildStageNote, md.Project, md.ID)
	}
	return b.String()
}

// pushedBuildStageNote is a pushed run's build turn: the work is a
// follow-up on an open PR, and the one wrong move — a raw `git push` from
// the clone — is easy to reach for when the operator says "push it". Run
// state, so generated here like designOnlyStageNote.
const pushedBuildStageNote = `
This run is already pushed and its PR is open. Commit your work and
stop. Do not run ` + "`git push`" + `: a raw push skips the fresh review, the
pre-push hooks and the journal record of what shipped. When this turn
closes, ` + "`!!`" + ` at the chain prompt (or ` + "`moe sdlc review --ship %s/%s`" + `)
reviews the change and updates the same PR. If the operator asks you
to push, tell them that.
`

// designOnlyStageNote is the paragraph a design-only run's first stage
// gets on top of its location block. The successor line above it
// is true — `moe sdlc build …` is exactly what the operator will be
// offered — but nothing walks there on its own, and an agent that
// believes a code stage is coming writes a different document: it
// leaves the hard calls for the walk it expects, and the walk never
// comes.
//
// It lives here rather than in design.md because design.md is the lens
// for every design turn and this is one run's provenance. Same reason
// the location block is generated at all: the ladder is data, the
// fragment is prose.
const designOnlyStageNote = `
This run is **design-only**. The brief on the canvas is a sweep's
finding or an idea the operator tagged design-only, and it bought you
exactly this one turn. When it closes the run parks — nothing walks on
to the next stage until the operator reads what you wrote and either
advances the run (a full ride follows on the next sweep), pushes you a
note (which buys one more design turn), or closes it.

Write for that reader. The problem in two sentences at the top. One
recommendation, named, with the tradeoff it makes. Unknowns as a list.
Nobody is going to walk your open questions with you, so triage them
yourself: decide what you can decide, and for the rest say what you
would do and why proceeding on that assumption is safe. A canvas that
ends in questions ends the run.

If the brief's premise doesn't survive contact with the code, the
close gate still applies — say what you checked and nominate the
close.
`

// renderStageLadder returns the workflow's stages joined with → arrows,
// with current emphasised in **bold**. The current stage is always
// present in stages by stageLocationSection's caller — callers that
// can't guarantee it must filter first.
func renderStageLadder(stages []string, current string) string {
	parts := make([]string, len(stages))
	for i, s := range stages {
		if s == current {
			parts[i] = "**" + s + "**"
		} else {
			parts[i] = s
		}
	}
	return strings.Join(parts, " → ")
}

// upstreamChangeBanner returns a system-prompt section listing prerequisite
// documents that were re-committed after this document's most recent work
// turn, or "" if there is nothing to surface. The banner names each
// prerequisite, the absolute path to its content.md, and the SHA the agent
// last ran on, so the agent can `git -C <root> diff <sha>..HEAD -- <relpath>`
// to see what changed.
//
// Conditions for firing:
//   - docID has prerequisites declared by the run's workflow. design
//     has none in sdlc, so this is a no-op there.
//   - There has been at least one prior work turn for docID. First-turn
//     sessions get no banner — the agent will read prerequisites fresh on
//     its own; there is no "since" to compute against.
//   - At least one prerequisite document had its latest work-turn
//     commit land *after* the active doc's last work turn.
//
// The banner is advisory: it makes a prerequisite's move legible
// instead of trusting the agent to notice on its own.
func upstreamChangeBanner(root string, md *run.Metadata, docID string) (string, error) {
	wf, err := LookupWorkflow(md.Workflow)
	if err != nil {
		return "", err
	}
	deps := wf.Prereqs(docID)
	if len(deps) == 0 {
		return "", nil
	}

	lastSHA, lastWhen, err := run.LatestWorkTurnSHA(root, md.Project, md.ID, docID)
	if err != nil {
		return "", err
	}
	if lastSHA == "" {
		return "", nil
	}

	type move struct {
		doc     string
		when    time.Time
		relPath string
	}
	var moved []move
	for _, dep := range deps {
		_, depWhen, err := run.LatestWorkTurnSHA(root, md.Project, md.ID, dep)
		if err != nil {
			return "", err
		}
		if depWhen.IsZero() || !depWhen.After(lastWhen) {
			continue
		}
		moved = append(moved, move{
			doc:     dep,
			when:    depWhen,
			relPath: canvasDiffPath(md, dep),
		})
	}
	if len(moved) == 0 {
		return "", nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Since your last turn on %q (bureaucracy commit %s),\n", docID, lastSHA)
	b.WriteString("the following prerequisite document(s) were updated and may have\n")
	b.WriteString("changed under you:\n\n")
	for _, m := range moved {
		fmt.Fprintf(&b, "- %s (updated %s)\n", m.doc, m.when.Format(time.RFC3339))
		fmt.Fprintf(&b, "  document: %s\n", filepath.Join(root, m.relPath))
		fmt.Fprintf(&b, "  diff:     git -C %s diff %s..HEAD -- %s\n", root, lastSHA, m.relPath)
	}
	b.WriteString("\nRe-read the prerequisite document(s) and reconcile your in-progress work\n")
	b.WriteString("before continuing. If the change invalidates the approach, surface it to\n")
	b.WriteString("the operator rather than smuggling a deviation in.\n")
	return b.String(), nil
}

// intentsReferenceSection renders the project's open intents — the
// operator's standing direction — under one `### `slug` — Title` heading
// each, title from the canvas's first heading.
//
// With full set (the pulse and the intent workflow) each body follows,
// that heading dropped and the rest demoted two levels so an intent's own
// `## ` sections can't pose as prompt sections, plus the pulse-kept
// status. Keeping the status is the pulse's job, so the bodies are its
// input and ride inline. Every other stage gets the opening paragraph —
// the intent format asks for a title and a paragraph, so that paragraph
// is the operator's own summary — and the canvas path with its line
// count; later sections and the status stay on disk.
//
// Returns "" when the project has no open intents (or on any scan
// error), so the empty case slots cleanly into buildSystemPrompt's
// section join and most turns pay nothing.
func intentsReferenceSection(root, projectID string, full bool) string {
	if root == "" || projectID == "" {
		return ""
	}
	mds, err := run.Scan(root)
	if err != nil {
		return ""
	}
	open := map[string][]*run.Metadata{}
	var projects []string
	for _, md := range mds {
		if md.Workflow != dash.IntentWorkflow || md.Status != run.StatusInProgress {
			continue
		}
		if len(open[md.Project]) == 0 {
			projects = append(projects, md.Project)
		}
		open[md.Project] = append(open[md.Project], md)
	}
	sort.Strings(projects)
	// shown says what form the intents below take; it ends a sentence
	// and starts a line in both intros.
	shown := "They are inlined below."
	if !full {
		shown = "Each is listed below by its title and opening paragraph,\nits canvas on disk."
	}
	var sections []string
	add := func(s string) {
		if s != "" {
			sections = append(sections, s)
		}
	}
	add(intentsSection(root, open[project.RootID], full, "Bureaucracy intents",
		`The bureaucracy has open intents that span its projects — short,
operator-authored statements of where the whole of it is going.
`+shown+` They aim the discretionary calls the way a project's own
do.
`))
	if projectID == project.RootID {
		// The pulse lives here and keeps every project's intents, so it
		// reads all of them, each project under its own heading.
		for _, p := range projects {
			if p != project.RootID {
				add(intentsSection(root, open[p], full, "Intents of `"+p+"`", ""))
			}
		}
	} else {
		add(intentsSection(root, open[projectID], full, "Project intents",
			`This project has open intents — short, operator-authored statements
of where it's going: a theme, a bet, a direction it's heading.
`+shown+` They aim the discretionary calls (what to propose,
what to prioritise); they don't fence what's allowed.
`))
	}
	if len(sections) == 0 {
		return ""
	}
	closing := `
You read intents; the pulse keeps each one's Status and the links from
runs to the intent they serve. If your work changes where an intent
stands, say so on your canvas, and the next pulse will carry it.
`
	if projectID == project.RootID {
		closing = `
Every open intent in the bureaucracy is above. The stage guidance says how
the pulse keeps them.
`
	}
	return strings.Join(sections, "\n") + closing
}

// intentsSection renders one project's open intents under heading, or ""
// when it has none. An intent a pulse opened says so beside its title.
// full selects the whole body and status over the opening paragraph and
// path; see intentsReferenceSection.
func intentsSection(root string, intents []*run.Metadata, full bool, heading, intro string) string {
	if len(intents) == 0 {
		return ""
	}
	sort.Slice(intents, func(i, j int) bool { return intents[i].ID < intents[j].ID })
	var b strings.Builder
	b.WriteString("## " + heading + "\n\n")
	b.WriteString(intro)
	for _, md := range intents {
		title := intentTitle(root, md.Project, md.ID)
		fmt.Fprintf(&b, "\n### `%s` — %s%s\n", md.ID, title, intentMarks(md))
		path := filepath.Join(root, run.ContentPath(md.Project, md.ID, dash.IntentDocID))
		content, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		body := intentPromptBody(string(content))
		if !full {
			if para := firstParagraph(body); para != "" {
				b.WriteString("\n" + para + "\n")
			}
			fmt.Fprintf(&b, "\nCanvas: %s (%d lines)\n", path, strings.Count(string(content), "\n"))
			continue
		}
		if body != "" {
			b.WriteString("\n" + body + "\n")
		}
		if status, err := os.ReadFile(filepath.Join(root, run.StatusPath(md.Project, md.ID))); err == nil {
			if text := strings.TrimSpace(string(status)); text != "" {
				b.WriteString("\n#### Status\n\n" + text + "\n")
			}
		}
	}
	return b.String()
}

// firstParagraph returns the first blank-line-delimited block of body
// that is not a heading, or "" when there is none.
func firstParagraph(body string) string {
	for block := range strings.SplitSeq(body, "\n\n") {
		block = strings.TrimSpace(block)
		if block != "" && !strings.HasPrefix(block, "#") {
			return block
		}
	}
	return ""
}

// intentMarks is the provenance note beside an intent's title: who
// opened it when a pulse did, and an operator reopen after a pulse
// close. Both read fields the harness already writes.
func intentMarks(md *run.Metadata) string {
	var marks []string
	if md.SpawnedBy != "" {
		marks = append(marks, "opened by pulse")
	}
	if md.ClosedBy != "" && md.Status == run.StatusInProgress {
		marks = append(marks, "reopened by the operator")
	}
	if len(marks) == 0 {
		return ""
	}
	return " (" + strings.Join(marks, ", ") + ")"
}

// intentPromptBody returns an intent canvas ready to sit under its
// `### ` heading: the first `# ` heading (already the title) dropped,
// every other ATX heading outside a code fence demoted two levels, and
// surrounding blank lines trimmed.
func intentPromptBody(content string) string {
	var out []string
	titleDropped, inFence := false, false
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
		}
		if rest := strings.TrimLeft(line, "#"); !inFence && rest != line && (rest == "" || rest[0] == ' ') {
			if !titleDropped && strings.HasPrefix(line, "# ") {
				titleDropped = true
				continue
			}
			line = "##" + line
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// knowledgeReferenceSection names the project's knowledge catalog by
// absolute path and size, when `knowledge/index.md` exists. The
// moe-context skill keeps the longer rule (reuse the read while it is
// current, refresh on change); this line is the first-read cue for the
// backend that never loads the skill. Returns "" without an index.
func knowledgeReferenceSection(root, projectID string) string {
	if root == "" || projectID == "" {
		return ""
	}
	path := filepath.Join(root, project.Dir(projectID), "knowledge", "index.md")
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Count(string(data), "\n")
	return fmt.Sprintf(`## Project knowledge

This project's knowledge catalog is at
  %s (%d lines)
Read it before substantive work, then open the topics under
`+"`knowledge/topics/`"+` that bear on the task — not every topic.
`, path, lines)
}

// followupsReferenceSection names the run's followups path and carries
// what the close-time harvest parses and acts on: the entry grammar, the
// tag rule, channel routing, and the prerequisite and live-dependency
// contract. This section is the single home of that contract in the
// prompt; the stage fragments do not restate it. It is inlined rather
// than left to the moe-bureaucracy skill because an agent that never
// opens the skill still has to write a shape the harvest can parse.
func followupsReferenceSection(root string, md *run.Metadata) string {
	if root == "" || md == nil || md.Project == "" || md.ID == "" {
		return ""
	}
	path := filepath.Join(root, run.FollowupsPath(md.Project, md.ID))
	return fmt.Sprintf(`## Out-of-scope work

Work worth doing but out of scope for this canvas goes to
  %s
Each entry is `+"`- [ ] `slug` — Title`"+` (backticked lowercase
slug, em-dash separator) plus an indented body of a sentence or
two — the entry becomes an idea canvas verbatim, so it gives the
symptom and why it matters, not just a path. A wrong shape is
rejected at harvest, not silently dropped; the `+"`moe-bureaucracy`"+`
skill has the full format.
Tag an entry (sdlc) only when the work is mechanical, bounded AND
verifiable; human decisions stay untagged.
Example: - [ ] `+"`required-fix`"+` (sdlc) — Implement the decided contract.
Followups, lore and twin notes are all harvested when this turn ends
successfully, even on a blocked gate: a tagged followup becomes an idea
the machine may start, an untagged one an idea the operator promotes.
Later edits to an entry do not reach what it became; here, checked
means extracted, never done. The turn's exit prints the harvest
command, so the operator needs no instruction to harvest or promote.
An entry whose action would edit a digital-twin doc belongs in
`+"`feedback/twin.md`"+` (same grammar); a portable fact that applies to
other projects belongs in `+"`feedback/lore.md`"+`. Only what's left is a
followup.

When this run needs something that does not exist yet, the design
widens to build it here, first, unless it belongs to another project, it
should land whether or not this run does, or this design cannot be
finished until the built thing produces evidence. Only then is it filed
as a prerequisite with the first gate kept blocked, the gate saying in
one clause which of the three applies and naming the followup slug in
backticks inside the `+"`## Gate`"+` section, with the evidence the
re-check must verify: when that filing merges or closes, the pulse
resumes this run, design re-checks, and a ready gate rides on to build
without the operator. Code prerequisites must land on default through
the existing merge/PR route; a pushed PR alone is insufficient. Chains
batch independent work. For a dependency on live work, file an entry
under the owner's slug: it links rather than duplicates, and this run
becomes due when the owner settles. A finished owner matches nothing;
name it on the canvas and re-check its evidence in this turn. A separate
request needs a new slug.
`, path)
}

// operationalCore is the "what are you doing right now" framing: canvas
// file, clone workspace (if any), run title. It's the one section
// that's always present — everything else in the prompt is optional
// guidance layered on top.
//
// Trace-recording guidance (twin observations, portable lore,
// followups) used to live here too, repeating ~90 lines on every
// turn even when nothing got recorded. That block moved to the
// moe-bureaucracy skill (skills/moe-bureaucracy/SKILL.md, materialised
// into each backend's skills/ tree — claude under sessionCwd, codex
// under the session worktree — at session open) so both backends load
// it via progressive disclosure and pay the prose cost only on turns
// where the agent actually reaches for it.
func operationalCore(root string, md *run.Metadata, docID, clonePath string, sandboxReadOnly bool) string {
	// Every agent-writable path is now its natural absolute bureaucracy
	// path. Code-bearing stages run with cwd = bureaucracy session
	// worktree and reach the project clone via --add-dir; document-only
	// stages run with cwd = sessionCwd under .moe/sessions/ and reach
	// the bureaucracy root via --add-dir. Either way, writes to canvas,
	// followups, and twin feedback land at the same absolute paths
	// MoE's commit-turn logic reads back from.
	canvasPara := fmt.Sprintf(`Your canvas for this document is the single file:
  %s

The file is this stage's artifact (create it if it doesn't exist); later
stages read it as upstream context.
`, filepath.Join(root, run.ContentPath(md.Project, md.ID, docID)))
	if files := stageCanvasFiles(md.Workflow, docID); files != nil {
		var paths strings.Builder
		for _, f := range files {
			fmt.Fprintf(&paths, "  %s\n", filepath.Join(root, run.ContentFilePath(md.Project, md.ID, docID, f.Name)))
		}
		canvasPara = `Your canvases for this document are these files, all writable:
` + paths.String() + `
The files are this stage's artifact; later stages read them as upstream
context.

Each file carries its own ` + "`## Gate`" + `, reset to blocked when this
stage opens. The stage advances only when every file is stamped ready
and none of its sections is empty or still on its placeholder.
`
	}

	out := fmt.Sprintf(`You are collaborating with the operator on the %q document
for run %q (project %q) in a Ministry of Everything bureaucracy repo.

%s`, docID, md.ID, md.Project, canvasPara) + `
The ` + "`moe-context`" + ` skill reaches this project's prior runs: their
canvases, their stage transcripts, and the journal sliced by run, doc or
workflow.

Before using Rex for MoE work, read the ` + "`moe-rex`" + ` skill and the
installed Rex guide (or ` + "`rex skill show`" + `). Terminal access does
not expand stage permissions.
`

	if clonePath != "" && sandboxReadOnly {
		// Read-only variant for the strict-boundary stages: the single
		// home of the read-only sandbox contract, so no fragment
		// restates it.
		out += fmt.Sprintf(`
Your project's source tree is exposed read-only as an additional
directory at:
  %s
That's a private per-run clone of the target project's submodule,
with the project's dev-env set up so its toolchain works.

The stage refuses to close if any tracked file in the clone changed,
so don't commit and don't leave modified or deleted tracked files
behind. Untracked scratch files are fine.

Your working directory is the bureaucracy session worktree, where the
canvas above lives at its natural path. Write run artifacts (canvas,
followups, twin feedback) at the absolute bureaucracy paths named in
this prompt. Run metadata, prior canvases, digital-twin docs, and
other bureaucracy paths are read-only context; do not edit those
paths.
`, clonePath)
	} else if clonePath != "" {
		out += fmt.Sprintf(`
Your project's source tree is exposed as an additional writable
directory at:
  %s
That's where you read and edit the project's code — a private
per-run clone of the target project's submodule. Your edits there
are isolated from other concurrent activities and from the canonical
submodule until the run is pushed.

Your working directory is the bureaucracy session worktree, where the
canvas above lives at its natural path. Edit code under the clone
path, edit run artifacts (canvas, followups, twin feedback) at the
absolute bureaucracy paths named in this prompt. Run metadata, prior
canvases, digital-twin docs, and other bureaucracy paths are
read-only context; do not edit those paths.
`, clonePath)
	}
	out += `
The harness commits run artifacts after the turn; never run ` + "`git add` or `git commit`" + ` in the bureaucracy worktree.
`

	// Names the paths that ride the turn commit. Without it the
	// read-only-context sentence above reads as covering the whole
	// bureaucracy, and a stage that writes a hook, a chore, or a
	// knowledge topic has no way to know it landed. Rendered from
	// stageCommitPaths so the prompt can't drift from what
	// stageCommitPathsPresent actually stages; empty for workflows that
	// stage none, so most turns pay nothing.
	//
	// Each path gets a one-line routing cue and the skill carries the
	// rest — the same inline-the-routing / skill-for-the-how split
	// followupsReferenceSection makes. The knowledge line is the one
	// that has to *invite*: nothing else tells an agent that a durable
	// domain fact it just learned has a home.
	if allowed := stageCommitPaths(md); len(allowed) > 0 {
		routing := map[string]string{
			filepath.Join(project.Dir(md.Project), "hooks"):     "drop-in scripts under `<event>.d/`; `moe hook fire` is the loop",
			filepath.Join(project.Dir(md.Project), "chores"):    "chore definitions (`chore.json` + `prompt.md`); `moe chore check` is the dry run",
			filepath.Join(project.Dir(md.Project), "knowledge"): "the project's durable domain reference — research findings, external surveys, facts worth citing across runs",
			filepath.Join(project.Dir(md.Project), twin.DirRel): "the project's recorded intent; the `moe-twin` skill has the writing contract",
			proposedStylesheetPath(md):                          "proposed model/backend selection: a full replacement for the root `" + stylesheet.FileName + "` (copy it here, then edit); moe applies it when this run ships, and turns keep using the root file until then",
		}
		paths := make([]string, len(allowed))
		for i, name := range allowed {
			paths[i] = name
			if cue := routing[name]; cue != "" {
				paths[i] += "\n      " + cue
			}
		}
		out += fmt.Sprintf(`
The exception: you may write at the paths below in this session
worktree. This turn's commit also picks up edits to them, so they land
with the canvas rather than dropping when the session worktree is
pruned.

  %s

Write to `+"`knowledge/`"+` on your own initiative, not only when asked: a
fact about the project's domain that a future run would want to cite
belongs in a topic file there, folded into an existing topic where one
fits, and listed in `+"`index.md`"+`. The stage refuses to close on a structurally broken
`+"`knowledge/`"+` or `+"`digital-twin/`"+` — orphaned topics, broken links,
empty docs, dangling cross-references.

Route by what the note *is*: domain reference → `+"`knowledge/`"+`; what
this project *is* or how it works, when this run has the evidence →
edit `+"`digital-twin/`"+` in place (the `+"`moe-twin`"+` skill has the
writing contract); a twin edit you can see but this run shouldn't make
→ `+"`feedback/twin.md`"+`; a portable fact true of other projects too →
`+"`feedback/lore.md`"+`; other work worth doing later →
`+"`followups.md`"+`. Run-specific notes stay on the canvas.
The `+"`moe-bureaucracy`"+` skill has the conventions for each.
`, strings.Join(paths, "\n  "))
	}
	return out
}

// projectAgentsGuidance emits a path-mention section pointing the agent
// at the project's AGENTS.md / CLAUDE.md inside the clone. Under the
// cwd-inversion shape cwd is the bureaucracy session worktree, not the
// clone, so codex's / claude's native cwd-walk discovery doesn't reach
// these files; the prompt tells the agent where they live and trusts
// it to read them on its first relevant action.
//
// Only paths that actually exist on disk are mentioned, so a project
// without these files gets no prompt cost and no false instruction.
// Returns "" when clonePath is empty or neither file exists — the
// caller drops empty sections.
//
// This replaces the prior body-inline approach: AGENTS.md / CLAUDE.md
// can run hundreds of lines (moe's own AGENTS.md is the existence
// proof) and inlining it on every turn paid the cost even when the
// guidance never got read. The path-mention is one short paragraph
// the agent reads once.
func projectAgentsGuidance(clonePath string) string {
	if clonePath == "" {
		return ""
	}
	var existing []string
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		path := filepath.Join(clonePath, name)
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			continue
		}
		existing = append(existing, path)
	}
	if len(existing) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Project guidance\n\n")
	b.WriteString("The project's source tree is at:\n")
	fmt.Fprintf(&b, "  %s\n", clonePath)
	b.WriteString("A project-specific agent guidance file exists at:\n")
	for _, p := range existing {
		fmt.Fprintf(&b, "  %s\n", p)
	}
	b.WriteString("Read it before substantive project work — it carries\n")
	b.WriteString("project-specific rules (build conventions, internal seams,\n")
	b.WriteString("etc.) that override general defaults.\n")
	return b.String()
}

// priorRunsDepthCap bounds the reopen chain walk. Realistic chains
// are 1–2 deep; the cap is a defensive ceiling so a pathological
// chain (or a loop, though Metadata.ReopenOf is set once at open and
// never edited) can't blow the prompt.
const priorRunsDepthCap = 8

// priorRunsSection emits a "## Prior runs" block when md is a reopen,
// naming each prior run in the chain (most-recent first) and listing
// the existing document content.md paths plus followups.md so the
// agent reads what was tried previously before substantive work.
//
// Chain walk: load md's prior via Metadata.ReopenOf, then its prior,
// repeating until a run with empty ReopenOf, a load error (treated
// as a chain terminator — don't take down the prompt over a missing
// or unreadable prior), or the depth cap.
//
// Returns "" when md.ReopenOf is empty, so non-reopen runs pay zero
// prompt cost.
func priorRunsSection(root string, md *run.Metadata) string {
	if root == "" || md == nil || md.ReopenOf == "" || md.Project == "" {
		return ""
	}
	type priorEntry struct {
		slug   string
		status string
		paths  []string
	}
	var priors []priorEntry
	slug := md.ReopenOf
	for depth := 0; depth < priorRunsDepthCap && slug != ""; depth++ {
		pmd, err := run.Load(root, md.Project, slug)
		if err != nil {
			break
		}
		priors = append(priors, priorEntry{
			slug:   slug,
			status: pmd.Status,
			paths:  priorRunArtifactPaths(root, md.Project, slug),
		})
		slug = pmd.ReopenOf
	}
	if len(priors) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Prior runs\n\n")
	b.WriteString("This run is a reopen. Read the prior runs' artifacts before\n")
	b.WriteString("substantive work — they record what was tried previously and\n")
	b.WriteString("why this run exists at all. Listed most-recent first:\n")
	for _, p := range priors {
		b.WriteString("\n")
		fmt.Fprintf(&b, "`%s` (status: %s):\n", p.slug, p.status)
		for _, path := range p.paths {
			fmt.Fprintf(&b, "  %s\n", path)
		}
	}
	return b.String()
}

// priorRunArtifactPaths returns absolute paths to a prior run's
// document canvases — content.md for file-form documents, each direct
// Markdown file under content/ for directory-form ones — and
// followups.md if present. Sorted so prompt output is deterministic
// across runs. A document with an ambiguous layout contributes nothing
// rather than a guess. Returns nil when nothing on disk matches — the
// caller still emits the slug line so the agent knows the prior
// existed.
func priorRunArtifactPaths(root, projectID, slug string) []string {
	runDir := filepath.Join(root, run.Dir(projectID, slug))
	docDirs, _ := filepath.Glob(filepath.Join(runDir, "documents", "*"))
	var paths []string
	for _, docDir := range docDirs {
		canvases, err := run.DocCanvases(docDir)
		if err != nil {
			continue
		}
		for _, c := range canvases {
			paths = append(paths, c.Path)
		}
	}
	sort.Strings(paths)
	followups := filepath.Join(root, run.FollowupsPath(projectID, slug))
	if _, err := os.Stat(followups); err == nil {
		paths = append(paths, followups)
	}
	return paths
}
