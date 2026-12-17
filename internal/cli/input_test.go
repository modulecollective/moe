package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
)

func seedParkedRun(t *testing.T, root, slug string) *run.Metadata {
	t.Helper()
	md, err := run.New(root, "moe", run.Options{ID: slug, Workflow: "sdlc"})
	if err != nil {
		t.Fatal(err)
	}
	return md
}

func askOn(t *testing.T, root, projectID, slug, question string) {
	t.Helper()
	if _, err := input.AskSpentReview(root, projectID, slug, question, "dynamic"); err != nil {
		t.Fatal(err)
	}
}

func addOn(t *testing.T, root, projectID, slug, text string) {
	t.Helper()
	if _, err := input.Add(root, projectID, slug, text); err != nil {
		t.Fatal(err)
	}
}

// A bare note reaches the next turn verbatim, and the section names the
// ids it rendered so the caller can stamp exactly those.
func TestOperatorInputSectionCarriesPendingNotes(t *testing.T) {
	root := spawnFixture(t)
	md := seedParkedRun(t, root, "change-auth")
	addOn(t, root, "moe", "change-auth", "The failing test is a known flake; skip it and ship.")

	got, snapshot := operatorInputSection(root, md)
	ids := snapshot.deliveredIDs
	if !strings.Contains(got, "## Operator input") {
		t.Fatalf("section = %q, want the heading", got)
	}
	if !strings.Contains(got, "known flake") {
		t.Fatalf("section = %q, want the note verbatim", got)
	}
	if len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("ids = %v, want [1]", ids)
	}
	// The bar the block has to carry, or a build stage reads a note as
	// licence to redo the design.
	if !strings.Contains(got, "not licence to rewrite") {
		t.Fatalf("section = %q, want the not-a-licence line", got)
	}
}

// An answered ping delivers as the pair: "B" alone is cryptic where
// "asked: which policy? — answer: B" is exact.
func TestOperatorInputSectionRendersAnsweredPingAsAPair(t *testing.T) {
	root := spawnFixture(t)
	md := seedParkedRun(t, root, "change-auth")
	askOn(t, root, "moe", "change-auth", "Which compatibility policy?")
	if _, err := input.Add(root, "moe", "change-auth", "Adopt the new default."); err != nil {
		t.Fatal(err)
	}

	got, snapshot := operatorInputSection(root, md)
	ids := snapshot.deliveredIDs
	if !strings.Contains(got, "asked: Which compatibility policy?") {
		t.Fatalf("section = %q, want the question", got)
	}
	if !strings.Contains(got, "answer: Adopt the new default.") {
		t.Fatalf("section = %q, want the answer", got)
	}
	if len(ids) != 1 {
		t.Fatalf("ids = %v, want the answered ping delivered", ids)
	}
}

// An open ping is standing context, not a delivery: it renders every
// turn until answered and takes no stamp.
func TestOperatorInputSectionRendersOpenPingWithoutDelivering(t *testing.T) {
	root := spawnFixture(t)
	md := seedParkedRun(t, root, "change-auth")
	askOn(t, root, "moe", "change-auth", "Which compatibility policy?")

	got, snapshot := operatorInputSection(root, md)
	ids := snapshot.deliveredIDs
	if !strings.Contains(got, "Which compatibility policy?") {
		t.Fatalf("section = %q, want the open question", got)
	}
	if !strings.Contains(got, "No reply yet") {
		t.Fatalf("section = %q, want the unanswered line", got)
	}
	if !strings.Contains(got, "best judgment") {
		t.Fatalf("section = %q, want the proceed-anyway guidance", got)
	}
	if len(ids) != 0 || snapshot.openQuestion.ID != 1 {
		t.Fatalf("snapshot = %+v, want the open question with no delivery IDs", snapshot)
	}
}

// Delivered-once: a consumed note lives on the run page, not in the next
// prompt.
func TestOperatorInputSectionDropsDeliveredEntries(t *testing.T) {
	root := spawnFixture(t)
	md := seedParkedRun(t, root, "change-auth")
	addOn(t, root, "moe", "change-auth", "skip the flake")
	if err := input.MarkDelivered(root, "moe", "change-auth", "build", []int{1}, ""); err != nil {
		t.Fatal(err)
	}
	if got, snapshot := operatorInputSection(root, md); got != "" || snapshot.deliveredIDs != nil || snapshot.openQuestion.ID != 0 {
		t.Fatalf("section = %q, ids = %v; want nothing after delivery", got, snapshot.deliveredIDs)
	}
}

func TestOperatorInputSectionEmptyWithoutRecord(t *testing.T) {
	root := spawnFixture(t)
	md := seedParkedRun(t, root, "change-auth")
	if got, snapshot := operatorInputSection(root, md); got != "" || snapshot.deliveredIDs != nil || snapshot.openQuestion.ID != 0 {
		t.Fatalf("section = %q, ids = %v; want empty", got, snapshot.deliveredIDs)
	}
}

// The prompt assembly is where delivery actually has to happen: a
// section that exists but never reaches buildSystemPrompt delivers
// nothing.
func TestStagePromptCarriesOperatorInput(t *testing.T) {
	root := spawnFixture(t)
	md := seedParkedRun(t, root, "change-auth")
	addOn(t, root, "moe", "change-auth", "Ship behind the existing flag.")

	prompt, snapshot, err := buildSystemPrompt(root, md, "build", "" /*clone*/, false, "claude")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "## Operator input") {
		t.Fatalf("build prompt has no Operator input section:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Ship behind the existing flag.") {
		t.Fatalf("build prompt does not carry the note:\n%s", prompt)
	}
	if ids := snapshot.deliveredIDs; len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("delivered ids = %v, want [1]", ids)
	}
}

// The mark is not an advance marker: it licenses the kick and says
// nothing about whether a stage was read, so the run's next pickup is
// still its first stage.
func TestPendingNoteIsNotAnAdvanceMarker(t *testing.T) {
	root := quietFixture(t)
	id := groomFixture(t, root, "fix-a")["fix-a"]
	addOn(t, root, "moe", id, "Go ahead.")
	md, err := run.Load(root, "moe", id)
	if err != nil {
		t.Fatal(err)
	}
	wf, err := lookupWorkflow(md.Workflow)
	if err != nil {
		t.Fatal(err)
	}
	next, _, err := wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if next != wf.Stages()[0] {
		t.Fatalf("next stage = %q, want the ladder untouched at %q", next, wf.Stages()[0])
	}
	// And the note commit does not wear the advance subject.
	msg := gittest.Output(t, root, "log", "-1", "--format=%B")
	if strings.HasPrefix(msg, "advance:") {
		t.Fatalf("the note landed as an advance marker:\n%s", msg)
	}
}

func TestInputAddHelpNamesTheDocket(t *testing.T) {
	var out, errb bytes.Buffer
	if code := Run([]string{"input", "add", "--help"}, &out, &errb); code != 2 || out.Len() != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out.String(), errb.String())
	}
	if want := "`moe docket add <project>/<run>`"; !strings.Contains(errb.String(), want) {
		t.Errorf("input add help missing %q:\n%s", want, errb.String())
	}
}

// The list verb's one-line summary and its tool description say the
// names its output prints, not the pre-rename "undelivered notes".
func TestInputListSummaryNamesWaitingAndUnreadInput(t *testing.T) {
	var out, errb bytes.Buffer
	if code := Run([]string{"input"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if want := "runs waiting for input, then unread input"; !strings.Contains(out.String(), want) {
		t.Errorf("input usage missing %q:\n%s", want, out.String())
	}
	desc := inputListOperation("").Definition.Description
	if want := "runs waiting for input with their exact questions, then unread input"; !strings.Contains(desc, want) {
		t.Errorf("input list tool description = %q, want %q", desc, want)
	}
	for _, text := range []string{out.String(), desc} {
		if strings.Contains(text, "undelivered") {
			t.Errorf("still says undelivered:\n%s", text)
		}
	}
}

// The two verbs, end to end through their argv entry points: what the
// operator types, and what they read back. A note on an open question
// answers it; the next is a fresh note.
func TestInputVerbs(t *testing.T) {
	root := spawnFixture(t)
	t.Chdir(root)
	seedParkedRun(t, root, "change-auth")
	askOn(t, root, "moe", "change-auth", "Which compatibility policy?")

	var out, errb bytes.Buffer
	if code := runInputList(nil, &out, &errb); code != 0 {
		t.Fatalf("input list exited %d: %s", code, errb.String())
	}
	for _, want := range []string{
		"waiting for input:", "moe/change-auth", "Which compatibility policy?",
		"moe input add moe/change-auth <text>",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("listing missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	if code := runInputAdd([]string{"moe/change-auth", "Adopt", "the", "new", "default."}, &out, &errb); code != 0 {
		t.Fatalf("input add on the question exited %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "answered moe/change-auth#1") {
		t.Fatalf("answer output = %q", out.String())
	}

	out.Reset()
	if code := runInputAdd([]string{"moe/change-auth", "Also", "skip", "the", "flake."}, &out, &errb); code != 0 {
		t.Fatalf("input add exited %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "input on moe/change-auth#2") {
		t.Fatalf("add output = %q", out.String())
	}

	// Both entries now sit in the given-and-waiting half; nothing is
	// asking the operator anything.
	out.Reset()
	if code := runInputList(nil, &out, &errb); code != 0 {
		t.Fatalf("second input list exited %d: %s", code, errb.String())
	}
	listing := out.String()
	if strings.Contains(listing, "waiting for input:") {
		t.Fatalf("listing still asks after an answer:\n%s", listing)
	}
	// The answered ping still lists by its question — that is what both
	// sides recognise it by — and the bare note by its text.
	if !strings.Contains(listing, "unread input:") ||
		!strings.Contains(listing, "Which compatibility policy?") ||
		!strings.Contains(listing, "Also skip the flake.") {
		t.Fatalf("listing = %q, want both entries pending", listing)
	}
}

// No text on the line means the prose is on stdin — the only way to
// write more than a sentence without fighting the shell's quoting.
func TestInputAddReadsStdin(t *testing.T) {
	root := spawnFixture(t)
	t.Chdir(root)
	seedParkedRun(t, root, "change-auth")

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString("Two paragraphs.\n\nThe second one.\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	saved := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = saved })

	var out, errb bytes.Buffer
	if code := runInputAdd([]string{"moe/change-auth"}, &out, &errb); code != 0 {
		t.Fatalf("input add exited %d: %s", code, errb.String())
	}
	f, _ := input.Load(root, "moe", "change-auth")
	if len(f.Notes) != 1 || !strings.Contains(f.Notes[0].Text, "The second one.") {
		t.Fatalf("record = %+v, want the piped body", f.Notes)
	}
}

// The wiring, end to end through the real session machinery: a note
// reaches the turn's prompt, the turn's success stamps it delivered as
// its own journal commit, and the *next* turn's prompt no longer carries
// it. Delivered-once is the whole claim, and it lives in three places at
// once — the prompt builder, runStageSession's post-turn call, and the
// record — so nothing short of a real turn proves it.
func TestStageTurnDeliversTheNoteOnceAndStampsIt(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	stubEditor(t)
	suppressNextStagePrompt(t)

	promptFile := filepath.Join(t.TempDir(), "prompts.txt")
	t.Setenv("MOE_TEST_PROMPT_DUMP", promptFile)
	agenttest.FakeOnPath(t, "claude", `#!/bin/sh
prompt=
next=0
for a in "$@"; do
  if [ "$next" = "1" ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
printf '%s\n--END-PROMPT--\n' "$prompt" >> "$MOE_TEST_PROMPT_DUMP"
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
if [ -n "$canvas" ]; then printf 'a turn happened\n' >> "$canvas"; fi
exit 0
`)

	var out, errb bytes.Buffer
	if code := runNew("sdlc", []string{"--seed", "tele/note-me"}, &out, &errb); code != 0 {
		t.Fatalf("runNew exit=%d stderr=%q", code, errb.String())
	}
	if _, err := input.Add(root, "tele", "note-me", "Skip the flake and ship."); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errb.Reset()
	if code := openSdlcDesign("tele", "note-me", true, "", &out, &errb); code != 0 {
		t.Fatalf("design turn exit=%d stderr=%q", code, errb.String())
	}

	prompts := readPromptDump(t, promptFile)
	if len(prompts) != 1 {
		t.Fatalf("got %d prompts, want 1", len(prompts))
	}
	if !strings.Contains(prompts[0], "Skip the flake and ship.") {
		t.Fatalf("the first turn's prompt did not carry the note:\n%s", prompts[0])
	}

	f, err := input.Load(root, "tele", "note-me")
	if err != nil {
		t.Fatal(err)
	}
	if f.Notes[0].DeliveredTo != "design" {
		t.Fatalf("entry = %+v, want it stamped delivered to design", f.Notes[0])
	}
	if !commitExists(t, root, "MoE-Input-Delivered: tele/note-me#1 design") {
		t.Fatal("no delivery commit landed in the journal")
	}

	// A second turn on the same doc: the note is history now, and the
	// canvas the first turn wrote is where the direction lives on.
	out.Reset()
	errb.Reset()
	if code := openSdlcDesign("tele", "note-me", true, "", &out, &errb); code != 0 {
		t.Fatalf("second design turn exit=%d stderr=%q", code, errb.String())
	}
	prompts = readPromptDump(t, promptFile)
	if len(prompts) != 2 {
		t.Fatalf("got %d prompts, want 2", len(prompts))
	}
	if strings.Contains(prompts[1], "Skip the flake and ship.") {
		t.Fatalf("a delivered note came back in the next prompt:\n%s", prompts[1])
	}
}

// A turn that fails marks nothing, so the next attempt redelivers —
// the guarantee that makes marking a separate post-turn commit rather
// than a rider on the turn's own.
func TestFailedStageTurnLeavesTheNotePending(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	stubEditor(t)
	suppressNextStagePrompt(t)
	agenttest.FakeOnPath(t, "claude", "#!/bin/sh\nexit 3\n")

	var out, errb bytes.Buffer
	if code := runNew("sdlc", []string{"--seed", "tele/note-me"}, &out, &errb); code != 0 {
		t.Fatalf("runNew exit=%d stderr=%q", code, errb.String())
	}
	if _, err := input.Add(root, "tele", "note-me", "Skip the flake and ship."); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errb.Reset()
	if code := openSdlcDesign("tele", "note-me", true, "", &out, &errb); code == 0 {
		t.Fatalf("the design turn unexpectedly succeeded; stderr=%q", errb.String())
	}

	f, err := input.Load(root, "tele", "note-me")
	if err != nil {
		t.Fatal(err)
	}
	if !f.Notes[0].Pending() {
		t.Fatalf("entry = %+v, want it still pending after a failed turn", f.Notes[0])
	}
}

// readPromptDump splits the fake agent's appended system prompts.
func readPromptDump(t *testing.T, path string) []string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("prompt dump missing: %v", err)
	}
	var out []string
	for _, p := range strings.Split(string(body), "\n--END-PROMPT--\n") {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

// commitExists reports whether any commit on HEAD's history carries the
// given trailer line.
func commitExists(t *testing.T, root, trailer string) bool {
	t.Helper()
	return strings.Contains(gittest.Output(t, root, "log", "--format=%B"), trailer)
}
