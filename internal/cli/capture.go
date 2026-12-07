package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

// captureKind is the intent workflow's verbs — new, edit, list, the
// edit --chat session, scan and load — kept as one value so the
// operator-facing words sit beside the workflow and document they name.
type captureKind struct {
	workflow string
	docID    string
	noun     string // "intent": usage lines, errors, list hints
	captured string // past tense `new` prints: "parked intent p/s"
	refine   string // the --chat flag's verb: "refine in an interactive …"
	refined  string // past tense `edit` prints: "sharpened intent p/s"
	kickoff  string // first user message of an edit --chat session
}

var intentKind = captureKind{
	workflow: dash.IntentWorkflow,
	docID:    dash.IntentDocID,
	noun:     "intent",
	captured: "parked",
	refine:   "sharpen",
	refined:  "sharpened",
	// The kickoff guards against authorship: the agent asks, then types
	// what it heard.
	kickoff: "The operator just opened this intent to sharpen it. Read " +
		"the canvas first, then ask what they want to change — one question, and wait for " +
		"their answer before you edit. The direction is theirs: write what they say, ask " +
		"the question that tightens the bet, never invent direction the conversation " +
		"didn't state. An intent is a few lines, not an essay.",
}

// runNew is `moe <kind> new`: pop $EDITOR on a stub, then open the
// run with the edited body as its canvas. Capture never launches an agent.
func (k captureKind) runNew(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(k.noun+" new", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		moePrintf(stderr, "usage: moe %s new <project>/<slug>\n", k.noun)
		fs.PrintDefaults()
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	projectID, slug, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "%s new: %v\n", k.noun, err)
		return 2
	}
	if canonical := run.Slugify(slug); canonical != slug {
		moePrintf(stderr, "%s new: slug must match [a-z0-9-]+ (lowercase kebab), got %q\n", k.noun, slug)
		return 2
	}

	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	if err := requireProject(root, projectID); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if err := requireCleanTree(root); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if os.Getenv("VISUAL") == "" && os.Getenv("EDITOR") == "" {
		moePrintf(stderr, "%s: set $EDITOR or $VISUAL — %s new needs an editor\n", k.noun, k.noun)
		return 1
	}

	// Pre-flight the slug before the editor pop. run.New checks again
	// inside the lock and is the authority on collisions; this gate
	// just refuses the obvious case before the operator types into a
	// tempfile we'd otherwise have to throw away (the original
	// late-bail bug). Match run.New's wording so the operator sees the
	// same error regardless of which gate caught it.
	if taken, err := run.SlugTaken(root, projectID, slug); err != nil {
		moePrintf(stderr, "%s new: %v\n", k.noun, err)
		return 1
	} else if taken {
		suggestion, serr := run.NextFreeID(root, projectID, slug)
		if serr != nil {
			moePrintf(stderr, "%s new: %v\n", k.noun, serr)
			return 1
		}
		moePrintf(stderr,
			"%s new: slug %q in project %s is already used (existing run or prior history); try %q or pick a different name\n",
			k.noun, slug, projectID, suggestion)
		return 1
	}

	// Pop $EDITOR on a stub written outside the bureaucracy tree, then
	// pass the edited body into run.New as seed content — run.New writes
	// the canvas at its canonical location and commits run.json + canvas
	// atomically. captureEditorBody returns tmpPath when there is edited
	// text worth preserving (the editor ran); the deferred cleanup below
	// removes it on success and keepTmp guards the post-editor failure
	// window.
	body, tmpPath, code := captureEditorBody("moe-"+k.noun+"-new-", fmt.Sprintf("# %s\n", slug), stderr)
	if code != 0 {
		if tmpPath != "" {
			moePrintf(stderr, "%s: your edited canvas is preserved at %s\n", k.noun, tmpPath)
		}
		return code
	}
	// Default-clean: cleanup happens unless a post-editor failure flips
	// keepTmp. The editor session is a multi-minute window, so anything
	// that fails after the operator may have written content keeps the
	// tempfile and names its absolute path on stderr — the pre-flight
	// above closes the common collision case, this is the safety net for
	// whatever races slip through (a concurrent open, late-arriving
	// error from run.New).
	keepTmp := false
	defer func() {
		if !keepTmp {
			os.RemoveAll(filepath.Dir(tmpPath))
		}
	}()

	md, err := runopen.Open(root, projectID, k.captureOpenOptions(slug, body))
	if err != nil {
		keepTmp = true
		moePrintf(stderr, "%s: %v\n", k.noun, err)
		moePrintf(stderr, "%s: your edited canvas is preserved at %s\n", k.noun, tmpPath)
		return 1
	}
	moePrintf(stdout, "%s %s %s/%s\n", k.captured, k.noun, md.Project, md.ID)
	return 0
}

// runEdit edits a copy in $EDITOR and saves against the observed revision,
// or opens an agent session on the document with --chat.
func (k captureKind) runEdit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(k.noun+" edit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	chat := fs.Bool("chat", false, k.refine+" in an interactive agent session instead of $EDITOR")
	agentOverride := fs.String("agent", "", "with --chat, override the agent for this turn (claude/codex); does not persist")
	fs.Usage = func() {
		moePrintf(stderr, "usage: moe %s edit [--chat [--agent <name>]] <project>/<slug>\n", k.noun)
		fs.PrintDefaults()
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	if code := checkChatAgentFlags(k.noun+" edit", *chat, *agentOverride, stderr); code != 0 {
		return code
	}
	projectID, slug, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "%s edit: %v\n", k.noun, err)
		return 2
	}

	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	if err := requireProject(root, projectID); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if err := requireCleanTree(root); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}

	if _, err := k.loadRun(root, projectID, slug); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if *chat {
		return k.openChat(projectID, slug, *agentOverride, stdout, stderr)
	}
	if os.Getenv("VISUAL") == "" && os.Getenv("EDITOR") == "" {
		moePrintf(stderr, "%s: set $EDITOR or $VISUAL (or pass --chat) — %s edit needs an editor\n", k.noun, k.noun)
		return 1
	}

	previous, err := atomicfile.ReadRegularAt(root, run.ContentPath(projectID, slug, k.docID))
	if err != nil {
		moePrintf(stderr, "%s: canvas missing: %v\n", k.noun, err)
		return 1
	}
	body, temp, code := captureEditorBody("moe-"+k.noun+"-edit-", string(previous), stderr)
	if code != 0 {
		if temp != "" {
			moePrintf(stderr, "%s: your edited canvas is preserved at %s\n", k.noun, temp)
		}
		return code
	}
	err = runopen.EditCanvas(root, projectID, slug, runopen.Edit{Workflow: k.workflow, Revision: documentRevision(previous), Body: body})
	if err == nil || errors.Is(err, run.ErrNothingToCommit) {
		os.RemoveAll(filepath.Dir(temp))
	}
	switch {
	case errors.Is(err, run.ErrNothingToCommit):
		moePrintf(stdout, "%s %s/%s unchanged\n", k.noun, projectID, slug)
	case err != nil:
		moePrintf(stderr, "%s: commit: %v\n", k.noun, err)
		moePrintf(stderr, "%s: your edited canvas is preserved at %s\n", k.noun, temp)
		return 1
	default:
		moePrintf(stdout, "%s %s %s/%s\n", k.refined, k.noun, projectID, slug)
	}
	return 0
}

// openChat is the Go-level seam behind `moe intent edit --chat`: an
// ordinary interactive stage session on the capture's own document.
// Riding runStageSession is the whole point — the session id lands in
// run.json's `documents.<doc>.session` and resumes on the next `--chat`,
// which is what gives `moe intent log` a transcript to render.
//
// Two knobs beyond the defaults:
//
//   - NeedsSandbox stays false. An intent is a few lines of direction;
//     sharpening it doesn't verify claims about code.
//   - SkipNextStage is always on. It is a single-stage workflow with
//     no successor, so the only post-turn prompt available is the close
//     nudge — wrong for an entry the operator is still deciding about.
//     Session exit drops them back to the shell.
//
// The agent is the pen, not the author: the fragment and the kickoff
// both cast it as scribe (see intent.go's package comment).
//
// Interactive-only: there is no headless parameter and no oneshot.md
// fragment, because nothing cascades into a capture.
func (k captureKind) openChat(projectID, slug, agentOverride string, stdout, stderr io.Writer) int {
	return runStageSession(projectID, slug, k.docID,
		stageSessionOpts{
			ValidateEntry: inProgressSessionEntry(k.workflow),
			InitialPrompt: k.kickoff,
			SkipNextStage: true,
			Agent:         agentOverride,
		}, stdout, stderr)
}

func (k captureKind) runList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(k.noun+" list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	projectID := fs.String("project", "", "list only this project's open "+k.noun+"s")
	fs.Usage = func() {
		moePrintf(stderr, "usage: moe %s list [--project <id>]\n", k.noun)
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}

	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	if *projectID != "" {
		if err := requireProject(root, *projectID); err != nil {
			moePrintf(stderr, "%v\n", err)
			return 1
		}
	}

	entries, err := k.scanOpen(root, *projectID)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	for _, key := range entries {
		fmt.Fprintln(stdout, key)
	}
	return 0
}

// scanOpen returns the in-progress runs of this kind as sorted
// <project>/<slug> keys — the argument form every other verb takes —
// narrowed to projectID unless it is empty. (The dash gatherers don't
// come through here — they project the caller's existing scan instead.)
func (k captureKind) scanOpen(root, projectID string) ([]string, error) {
	mds, err := run.Scan(root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, md := range mds {
		if md.Workflow == k.workflow && md.Status == run.StatusInProgress && (projectID == "" || md.Project == projectID) {
			out = append(out, md.Project+"/"+md.ID)
		}
	}
	sort.Strings(out)
	return out, nil
}

// loadRun loads a run and verifies it is of this kind, producing a
// recognisable error when the slug names a different workflow's run.
func (k captureKind) loadRun(root, projectID, slug string) (*run.Metadata, error) {
	md, err := run.Load(root, projectID, slug)
	if err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			return nil, refusal.Mark(fmt.Errorf("%s %s/%s does not exist; run `moe %s list --project %s` to see open %ss", k.noun, projectID, slug, k.noun, projectID, k.noun))
		}
		return nil, err
	}
	if md.Workflow != k.workflow {
		return nil, refusal.Mark(fmt.Errorf("run %s/%s is a %s run, not an %s", projectID, slug, md.Workflow, k.noun))
	}
	return md, nil
}

// checkChatAgentFlags validates intent edit's `--chat` / `--agent` pair.
// `--agent` without `--chat` is a usage error rather than a silent
// no-op: the editor path spawns no agent, so accepting the flag would
// be a dead flag.
// verb names the caller for the error prefix. Returns 0 to proceed.
func checkChatAgentFlags(verb string, chat bool, agentOverride string, stderr io.Writer) int {
	if agentOverride == "" {
		return 0
	}
	if !chat {
		moePrintf(stderr, "%s: --agent needs --chat; the $EDITOR path launches no agent\n", verb)
		return 2
	}
	if _, err := agent.Get(agentOverride); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 2
	}
	return 0
}

// requireProject errors if projectID has no project.json on disk.
func requireProject(root, projectID string) error {
	if !project.ValidID(projectID) {
		return refusal.Mark(fmt.Errorf("%q is not a project id", projectID))
	}
	rel := filepath.Join("projects", projectID, "project.json")
	if _, err := os.Stat(filepath.Join(root, rel)); errors.Is(err, os.ErrNotExist) {
		return refusal.Mark(fmt.Errorf("project %s not registered (%s missing)", projectID, rel))
	} else if err != nil {
		return fmt.Errorf("inspect project %s: %w", projectID, err)
	}
	return nil
}

// requireCleanTree errors if the working tree has uncommitted changes.
func requireCleanTree(root string) error {
	dirty, err := run.WorkingTreeDirty(root)
	if err != nil {
		return err
	}
	if dirty {
		return refusal.Mark(run.ErrDirtyWorkingTree)
	}
	return nil
}

// captureEditorBody seeds a fresh tempfile (content.md under a
// prefix-named tempdir outside the bureaucracy tree) with stub, launches
// $EDITOR/$VISUAL on it, and returns the edited body. Callers gate on an
// editor being configured before invoking.
//
// tmpPath is returned non-empty only when the editor actually ran, i.e.
// when there may be operator-typed text worth preserving: a failure
// before the editor pops (tempdir/stub write) cleans up its own scratch
// dir and returns an empty path, while an editor-launch or read failure
// returns the live path so the caller can preserve it. code is 0 on
// success. On success the caller owns tmpPath — it should delete
// filepath.Dir(tmpPath) once the body is committed, and keep it (naming
// the path on stderr) if the commit fails, since the multi-minute editor
// window makes the typed body the recoverable asset.
func captureEditorBody(prefix, stub string, stderr io.Writer) (body, tmpPath string, code int) {
	tmpDir, err := os.MkdirTemp("", prefix)
	if err != nil {
		moePrintf(stderr, "tempdir: %v\n", err)
		return "", "", 1
	}
	path := filepath.Join(tmpDir, "content.md")
	if err := os.WriteFile(path, []byte(stub), 0o644); err != nil {
		// Nothing typed yet — drop the scratch dir and return no path so
		// the caller never advertises a "preserved" file holding only the
		// stub.
		os.RemoveAll(tmpDir)
		moePrintf(stderr, "write stub: %v\n", err)
		return "", "", 1
	}
	// Past this point the operator may type into the file, so failures
	// hand the path back for the caller to preserve.
	if c := launchEditor(path, stderr); c != 0 {
		return "", path, c
	}
	b, err := os.ReadFile(path)
	if err != nil {
		moePrintf(stderr, "read edited canvas: %v\n", err)
		return "", path, 1
	}
	return string(b), path, 0
}

// launchEditor opens path in $VISUAL or $EDITOR with stdio wired to
// the terminal, so the operator drops straight into editing the file.
// Callers are expected to have gated on an editor being available —
// running with neither var set is a programmer error.
func launchEditor(path string, stderr io.Writer) int {
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	// $1 (not string interp) keeps paths with spaces/quotes/`;` shell-safe — don't collapse.
	cmd := exec.Command("sh", "-c", editor+` "$1"`, "sh", path)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		moePrintf(stderr, "editor exited: %v\n", err)
		return 1
	}
	return 0
}
