package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/workspace"
)

const synthesisPR = "https://github.com/owner/repo/pull/99"

type pinnedPushFixture struct {
	*pushFixture
	pin, agents, gh, body string
}

func newPinnedPushFixture(t *testing.T) *pinnedPushFixture {
	t.Helper()
	f := newPushFixtureWithRealSynthesis(t)
	const remote = "https://github.com/owner/repo.git"
	addInsteadOfRewrite(t, remote, f.origin)
	gittest.WriteAndCommit(t, f.root, "projects/tele/project.json",
		`{"id":"tele","submodule":"projects/tele/src","remote":"`+remote+`","default_branch":"main"}`+"\n",
		"Use GitHub-shaped remote")
	dir := t.TempDir()
	p := &pinnedPushFixture{
		pushFixture: f,
		pin:         pushSynthesisPath(f.root, f.reloadRun()),
		agents:      filepath.Join(dir, "agents"),
		gh:          filepath.Join(dir, "gh"),
		body:        filepath.Join(dir, "body"),
	}
	t.Setenv("MOE_FORCE_AGENT", "claude")
	t.Setenv("MOE_TEST_SYNTHESIS_PIN", p.pin)
	t.Setenv("MOE_TEST_SYNTHESIS_AGENTS", p.agents)
	t.Setenv("MOE_TEST_SYNTHESIS_GH", p.gh)
	t.Setenv("MOE_TEST_SYNTHESIS_BODY", p.body)
	t.Setenv("MOE_TEST_SYNTHESIS_ORIGIN", f.origin)
	t.Setenv("MOE_TEST_SYNTHESIS_REF", "refs/heads/"+f.branch)
	t.Setenv("MOE_TEST_SYNTHESIS_EXISTING", "")
	t.Setenv("MOE_TEST_SYNTHESIS_GH_OFFLINE", "")
	t.Setenv("MOE_TEST_SYNTHESIS_PR_HEAD_FILE", "")
	agenttest.FakeOnPath(t, "gh", `#!/bin/sh
set -eu
printf '%s\n' "$1 $2" >> "$MOE_TEST_SYNTHESIS_GH"
case "$1 $2" in
  'pr list')
    if [ -n "$MOE_TEST_SYNTHESIS_EXISTING" ]; then
      printf '[{"url":"%s"}]\n' '`+synthesisPR+`'
    else
      printf '[]\n'
    fi ;;
  'pr view')
    test "$3" = '`+synthesisPR+`'
    if [ "$MOE_TEST_SYNTHESIS_GH_OFFLINE" = 1 ]; then
      echo 'GitHub is unavailable' >&2
      exit 9
    fi
    head=$(git -C "$MOE_TEST_SYNTHESIS_ORIGIN" rev-parse "$MOE_TEST_SYNTHESIS_REF")
    if [ -f "$MOE_TEST_SYNTHESIS_PR_HEAD_FILE" ]; then
      head=$(cat "$MOE_TEST_SYNTHESIS_PR_HEAD_FILE")
    fi
    printf '{"state":"OPEN","url":"%s","headRefOid":"%s"}\n' '`+synthesisPR+`' "$head" ;;
  'pr create')
    while [ "$#" -gt 0 ]; do
      if [ "$1" = --body-file ]; then cp "$2" "$MOE_TEST_SYNTHESIS_BODY"; break; fi
      shift
    done
    printf '%s\n' '`+synthesisPR+`' ;;
  *) exit 9 ;;
esac
`)
	return p
}

func (f *pinnedPushFixture) agent(extra string, before ...string) {
	f.t.Helper()
	agenttest.FakeOnPath(f.t, "claude", `#!/bin/sh
set -eu
prompt=
next=0
for arg in "$@"; do
  if [ "$next" = 1 ]; then prompt=$arg; next=0; fi
  case "$arg" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
`+strings.Join(before, "\n")+`
printf 'turn\n' >> "$MOE_TEST_SYNTHESIS_AGENTS"
tree=$(printf '%s' "$prompt" | awk '/Your project.s source tree is exposed read-only as an additional/ {getline; getline; gsub(/^ +| +$/, ""); print; exit}')
test -n "$tree"
test "$(git -C "$tree" symbolic-ref HEAD)" = "$MOE_TEST_SYNTHESIS_REF"
pin=$(cat "$MOE_TEST_SYNTHESIS_PIN")
test "$(git -C "$MOE_TEST_SYNTHESIS_ORIGIN" rev-parse "$MOE_TEST_SYNTHESIS_REF")" = "$pin"
test "$(git -C "$tree" rev-parse HEAD)" = "$pin"
test "$(cat "$tree/feature.txt")" = hello
printf '# Push\n\n## PR body\n\nRead published source at %s.\n' "$pin" > "$canvas"
`+extra+"\n")
}

func (f *pinnedPushFixture) pushPR(wantCode int, want ...string) {
	f.t.Helper()
	f.invoke(wantCode, []string{"--pr"}, want...)
}

func (f *pinnedPushFixture) invoke(wantCode int, flags []string, want ...string) {
	f.t.Helper()
	f.assertPush(wantCode, append([]string{"--no-cooldown", "sdlc", "push"}, flags...), want...)
}

func (f *pinnedPushFixture) assertPush(wantCode int, args []string, want ...string) {
	f.t.Helper()
	out, errs, code := f.runInRoot(append(args, f.projectID+"/"+f.runID)...)
	if code != wantCode {
		f.t.Fatalf("%v = %d, want %d\n%s%s", args, code, wantCode, out, errs)
	}
	for _, want := range want {
		if !strings.Contains(out+errs, want) {
			f.t.Fatalf("%v missing %q\n%s%s", args, want, out, errs)
		}
	}
}

func (f *pinnedPushFixture) assertState(remote, recorded, status string) {
	f.t.Helper()
	if got := gittest.Output(f.t, f.origin, "rev-parse", "refs/heads/"+f.branch); got != remote {
		f.t.Fatalf("published ref = %s, want %s", got, remote)
	}
	idx, err := run.BuildJournalIndex(f.root)
	if err != nil {
		f.t.Fatal(err)
	}
	key := f.projectID + "/" + f.runID
	if idx.PRHead[key] != recorded || (recorded != "" && idx.PRURL[key] != synthesisPR) {
		f.t.Fatalf("PR journal = %s at %s, want head %s", idx.PRURL[key], idx.PRHead[key], recorded)
	}
	if got := f.reloadRun().Status; got != status {
		f.t.Fatalf("run status = %s, want %s", got, status)
	}
}

func (f *pinnedPushFixture) assertCanvas(head string) {
	f.t.Helper()
	path := run.ContentPath(f.projectID, f.runID, "push")
	got := gittest.Output(f.t, f.root, "show", "HEAD:"+path)
	if !strings.Contains(got, "Read published source at "+head+".") {
		f.t.Fatalf("committed canvas = %q", got)
	}
}

func readSynthesisTestFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func assertSynthesisTestAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s must be absent: %v", path, err)
	}
}

func (f *pinnedPushFixture) hooksCanary() string {
	f.t.Helper()
	hook := filepath.Join(f.t.TempDir(), "hook")
	f.t.Setenv("MOE_TEST_SYNTHESIS_HOOK", hook)
	writeHookScript(f.t, f.root, f.projectID, "pre-push", "10-canary", "#!/bin/sh\nprintf 'hook\n' >> \"$MOE_TEST_SYNTHESIS_HOOK\"\n")
	return hook
}

func TestPushSynthesisPublishedCheckoutAndBody(t *testing.T) {
	f := newPinnedPushFixture(t)
	base := f.originHead()
	f.agent(`printf 'scratch\n' > "$tree/scratch.txt"`)
	f.pushPR(0, "opened PR: "+synthesisPR)
	f.assertState(f.tipSHA, f.tipSHA, run.StatusPushed)
	f.assertCanvas(f.tipSHA)
	f.assertReviewPins(base, f.tipSHA)
	assertSynthesisTestAbsent(t, f.pin)
	if got := readSynthesisTestFile(t, f.body); strings.TrimSpace(got) != "Read published source at "+f.tipSHA+"." {
		t.Fatalf("new PR body = %q", got)
	}
	if got := readSynthesisTestFile(t, filepath.Join(f.clonePath, "scratch.txt")); got != "scratch\n" {
		t.Fatalf("scratch content = %q", got)
	}
	f.pushPR(1, "1 uncommitted file(s)")
	if got := readSynthesisTestFile(t, f.agents); got != "turn\n" {
		t.Fatalf("ordinary dirty preflight failed to stop a new turn: %q", got)
	}
}

func addBoundaryTestSubmodule(t *testing.T, clone string) (dir, head string) {
	t.Helper()
	source := gittest.InitSeededUsingEnv(t)
	head = gittest.WriteAndCommit(t, source, "tracked.txt", "original\n", "add tracked file")
	gittest.Run(t, clone, "-c", "protocol.file.allow=always", "submodule", "add", source, "lib")
	gittest.Run(t, clone, "commit", "-m", "add project dependency")
	return filepath.Join(clone, "lib"), head
}

func TestPushSynthesisSubmoduleBoundary(t *testing.T) {
	t.Run("scratch at entry and settlement", func(t *testing.T) {
		f := newPinnedPushFixture(t)
		lib, _ := addBoundaryTestSubmodule(t, f.clonePath)
		f.tipSHA = gittest.HeadSHA(t, f.clonePath)
		t.Setenv("MOE_TEST_SYNTHESIS_LIB", lib)
		hook := filepath.Join(f.origin, "hooks", "post-receive")
		gittest.WriteFile(t, hook, "#!/bin/sh\nprintf 'entry scratch\\n' > \"$MOE_TEST_SYNTHESIS_LIB/entry.txt\"\n")
		if err := os.Chmod(hook, 0o755); err != nil {
			t.Fatal(err)
		}
		f.agent(`test "$(cat "$tree/lib/entry.txt")" = 'entry scratch'
printf 'turn scratch\n' > "$tree/lib/scratch.txt"`)
		f.pushPR(0, "opened PR: "+synthesisPR)
		f.assertState(f.tipSHA, f.tipSHA, run.StatusPushed)
		f.assertCanvas(f.tipSHA)
		assertSynthesisTestAbsent(t, f.pin)
		if got := readSynthesisTestFile(t, filepath.Join(lib, "scratch.txt")); got != "turn scratch\n" {
			t.Fatalf("submodule scratch = %q", got)
		}
	})

	for _, tc := range []struct{ name, change, status string }{
		{"tracked edit", `printf 'modified\n' > "$tree/lib/tracked.txt"`, "M tracked.txt"},
		{"different commit", `git -C "$tree/lib" commit --allow-empty -m 'unreviewed dependency commit'`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPinnedPushFixture(t)
			lib, original := addBoundaryTestSubmodule(t, f.clonePath)
			f.tipSHA = gittest.HeadSHA(t, f.clonePath)
			hook := f.hooksCanary()
			f.agent(tc.change + "\n" + `printf 'scratch\n' > "$tree/lib/scratch.txt"`)
			f.pushPR(1, "uncommitted tracked-file changes", " M lib", f.tipSHA)
			f.assertState(f.tipSHA, "", run.StatusInProgress)
			f.assertCanvas(f.tipSHA)
			assertSynthesisTestAbsent(t, f.gh)
			if got := readSynthesisTestFile(t, f.pin); got != f.tipSHA+"\n" {
				t.Fatalf("pin = %q, want %s", got, f.tipSHA)
			}
			if got := gittest.Output(t, lib, "status", "--porcelain", "--untracked-files=no"); got != tc.status {
				t.Fatalf("submodule tracked status = %q, want %q", got, tc.status)
			}
			if got := gittest.HeadSHA(t, lib); (got == original) != (tc.status != "") {
				t.Fatalf("unexpected submodule commit %s, originally %s", got, original)
			}
			f.pushPR(1, "uncommitted tracked-file changes", " M lib", f.pin)
			if got := readSynthesisTestFile(t, hook); got != "hook\n" {
				t.Fatalf("pending pin did not stop retry before hooks: %q", got)
			}

			gittest.Run(t, lib, "reset", "--hard", original)
			f.pushPR(1, "1 uncommitted file(s)")
			assertSynthesisTestAbsent(t, f.pin)
			assertSynthesisTestAbsent(t, f.gh)
			if err := os.Remove(filepath.Join(lib, "scratch.txt")); err != nil {
				t.Fatal(err)
			}
			f.agent(`printf '\nRetried after restoring the dependency.\n' >> "$canvas"`)
			f.pushPR(0, "opened PR: "+synthesisPR)
			f.assertState(f.tipSHA, f.tipSHA, run.StatusPushed)
			assertSynthesisTestAbsent(t, f.pin)
		})
	}
}

func TestPushSynthesisPinnedAgainstDefaultFastForward(t *testing.T) {
	f := newPinnedPushFixture(t)
	// Seed the newer commit at a hidden ref so the bare repository has its
	// objects, but advance main and its tracking ref only after publishing.
	newer := gittest.Output(t, f.clonePath, "commit-tree", "HEAD^{tree}", "-p", f.tipSHA, "-m", "default contains shipment")
	gittest.Run(t, f.clonePath, "push", f.origin, newer+":refs/moe/test/default-advance")
	f.t.Setenv("MOE_TEST_SYNTHESIS_NEW_DEFAULT", newer)
	f.t.Setenv("MOE_TEST_SYNTHESIS_TREE", f.clonePath)
	hook := filepath.Join(f.origin, "hooks", "post-receive")
	gittest.WriteFile(t, hook, `#!/bin/sh
set -eu
git update-ref refs/heads/main "$MOE_TEST_SYNTHESIS_NEW_DEFAULT"
unset GIT_DIR
git -C "$MOE_TEST_SYNTHESIS_TREE" update-ref refs/remotes/origin/main "$MOE_TEST_SYNTHESIS_NEW_DEFAULT"
`)
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	f.agent(`test "$(git -C "$tree" rev-parse refs/remotes/origin/main)" = "$MOE_TEST_SYNTHESIS_NEW_DEFAULT"`)
	f.pushPR(0)
	f.assertState(f.tipSHA, f.tipSHA, run.StatusPushed)
	if got := f.originHead(); got != newer {
		t.Fatalf("origin main = %s, want advanced default %s", got, newer)
	}
	if got := gittest.HeadSHA(t, f.clonePath); got != f.tipSHA {
		t.Fatalf("synthesis freshened checkout to %s, want %s", got, f.tipSHA)
	}
}

func TestPushSynthesisRetainsDriftAndRetries(t *testing.T) {
	for _, tc := range []struct {
		name, command, diagnostic string
		exit                      int
	}{
		{"commit", `git -C "$tree" commit --allow-empty -m 'unreviewed synthesis commit'`, "HEAD advanced", 1},
		{"staged", `printf 'staged edit\n' >> "$tree/feature.txt"; git -C "$tree" add feature.txt`, "M  feature.txt", 1},
		{"unstaged", `printf 'unstaged edit\n' >> "$tree/feature.txt"`, " M feature.txt", 1},
		{"failed with drift", `git -C "$tree" commit --allow-empty -m 'failed synthesis commit'; exit 42`, "exit status 42", 42},
		{"interrupted with drift", `git -C "$tree" commit --allow-empty -m 'interrupted synthesis commit'; kill -INT "$PPID"; exec sleep 5`, "interrupted", exitInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPinnedPushFixture(t)
			hook := f.hooksCanary()
			main := f.originHead()
			f.agent(tc.command)
			f.pushPR(tc.exit, tc.diagnostic, f.pin, f.clonePath, f.tipSHA, "already published")
			f.assertState(f.tipSHA, "", run.StatusInProgress)
			f.assertCanvas(f.tipSHA)
			assertSynthesisTestAbsent(t, f.gh)
			if got := readSynthesisTestFile(t, f.pin); got != f.tipSHA+"\n" {
				t.Fatalf("pin = %q, want %s", got, f.tipSHA)
			}

			status := gittest.Output(t, f.clonePath, "status", "--porcelain")
			if tc.name != "staged" && tc.name != "unstaged" {
				head := gittest.HeadSHA(t, f.clonePath)
				if head == f.tipSHA || status != "" {
					t.Fatalf("local commit did not survive cleanly: head %s, status %q", head, status)
				}
				f.pushPR(1, f.tipSHA, head)
				f.invoke(1, []string{"--force", "--merge"}, f.tipSHA, head)
			} else {
				if !strings.Contains(status, "feature.txt") {
					t.Fatalf("tracked change lost: %q", status)
				}
				f.pushPR(1, "feature.txt", f.tipSHA)
			}
			f.assertState(f.tipSHA, "", run.StatusInProgress)
			assertSynthesisTestAbsent(t, f.gh)
			if f.originHead() != main || readSynthesisTestFile(t, hook) != "hook\n" || readSynthesisTestFile(t, f.agents) != "turn\n" {
				t.Fatal("a refused retry entered hooks, synthesis or merge")
			}

			gittest.Run(t, f.clonePath, "reset", "--hard", f.tipSHA)
			f.agent(`printf '\nRetried after restoration.\n' >> "$canvas"`)
			f.pushPR(0, "opened PR: "+synthesisPR)
			f.assertState(f.tipSHA, f.tipSHA, run.StatusPushed)
			assertSynthesisTestAbsent(t, f.pin)
			if got := readSynthesisTestFile(t, f.body); !strings.Contains(got, "Retried after restoration.") {
				t.Fatalf("retry did not supply the new body: %q", got)
			}
		})
	}
}

func TestPushSynthesisRepushPreservesExistingPR(t *testing.T) {
	f := newPinnedPushFixture(t)
	f.agent("")
	f.pushPR(0)
	priorBody := readSynthesisTestFile(t, f.body)
	t.Setenv("MOE_TEST_SYNTHESIS_EXISTING", "1")
	reviewed := gittest.WriteAndCommit(t, f.clonePath, "reviewed.txt", "reviewed update\n", "later reviewed update")
	f.agent(`git -C "$tree" commit --allow-empty -m 'unreviewed repush synthesis'`)
	f.pushPR(1, "HEAD advanced", reviewed)
	f.assertState(reviewed, f.tipSHA, run.StatusPushed)
	f.assertCanvas(reviewed)
	if got := readSynthesisTestFile(t, f.gh); got != "pr list\npr create\n" {
		t.Fatalf("refused re-push called GitHub: %q", got)
	}
	gittest.Run(t, f.clonePath, "reset", "--hard", reviewed)
	f.agent(`printf '\nUpdated evidence.\n' >> "$canvas"`)
	f.pushPR(0, "existing PR: "+synthesisPR)
	f.assertState(reviewed, reviewed, run.StatusPushed)
	assertSynthesisTestAbsent(t, f.pin)
	if got := readSynthesisTestFile(t, f.gh); got != "pr list\npr create\npr list\n" {
		t.Fatalf("existing PR should only be looked up: %q", got)
	}
	if got := readSynthesisTestFile(t, f.body); got != priorBody {
		t.Fatalf("existing PR body changed: %q", got)
	}
	if got := gittest.Output(t, f.root, "show", "HEAD:"+run.ContentPath(f.projectID, f.runID, "push")); !strings.Contains(got, "Updated evidence.") {
		t.Fatalf("existing PR did not receive a refreshed canvas: %q", got)
	}
}

func TestPushSynthesisCascadeRepushAdmission(t *testing.T) {
	f := newPinnedPushFixture(t)
	f.agent("")
	f.pushPR(0)
	body := readSynthesisTestFile(t, f.body)
	out, errs, code := f.runInRoot("project", "ship", f.projectID, "merge")
	if code != 0 {
		t.Fatalf("set project ship route = %d\n%s%s", code, out, errs)
	}

	base := f.originHead()
	reviewed := gittest.WriteAndCommit(t, f.clonePath, "reviewed.txt", "reviewed update\n", "later reviewed update")
	f.agent(`git -C "$tree" commit --allow-empty -m 'unreviewed repush synthesis'`)
	f.pushPR(1, "HEAD advanced", reviewed)
	drift := gittest.HeadSHA(t, f.clonePath)
	hook := f.hooksCanary()
	f.agent(`printf '\nUpdated cascade evidence.\n' >> "$canvas"`, `
case "$canvas" in
  */documents/review/content.md)
    printf '%s' "$MOE_TEST_SYNTHESIS_REVIEW" > "$canvas"
    exit ;;
esac
`)
	const ghBefore = "pr list\npr create\n"
	for _, offline := range []string{"0", "1"} {
		t.Setenv("MOE_TEST_SYNTHESIS_GH_OFFLINE", offline)
		t.Setenv("MOE_TEST_SYNTHESIS_REVIEW", readyPushReview+"\nReviewed cascade retry with outage flag "+offline+".\n")
		f.assertPush(1, []string{"--no-cooldown", "sdlc", "review", "--ship"},
			"review failed", "HEAD advanced", f.clonePath, "refs/heads/"+f.branch, reviewed, drift)
		if got := readSynthesisTestFile(t, f.gh); got != ghBefore {
			t.Fatalf("review --ship with GitHub offline=%s called GitHub: %q", offline, got)
		}
		f.assertBangPush(1, "HEAD advanced", f.clonePath, "refs/heads/"+f.branch, reviewed, drift)
		if got := readSynthesisTestFile(t, f.gh); got != ghBefore {
			t.Fatalf("!! at push with GitHub offline=%s called GitHub: %q", offline, got)
		}
		if got := readSynthesisTestFile(t, f.pin); got != reviewed+"\n" {
			t.Fatalf("pending pin = %q, want %s", got, reviewed)
		}
		if got := gittest.HeadSHA(t, f.clonePath); got != drift {
			t.Fatalf("local checkout = %s, want %s", got, drift)
		}
		f.assertState(reviewed, f.tipSHA, run.StatusPushed)
		assertSynthesisTestAbsent(t, hook)
	}
	if got := readSynthesisTestFile(t, f.agents); got != "turn\nturn\n" {
		t.Fatalf("refused cascade retries started synthesis: %q", got)
	}

	gittest.Run(t, f.clonePath, "reset", "--hard", reviewed)
	t.Setenv("MOE_TEST_SYNTHESIS_GH_OFFLINE", "0")
	t.Setenv("MOE_TEST_SYNTHESIS_REVIEW", readyPushReview+"\nReviewed restored checkout.\n")
	f.assertPush(0, []string{"--no-cooldown", "sdlc", "review", "--ship"}, "existing PR: "+synthesisPR)
	f.assertState(reviewed, reviewed, run.StatusPushed)
	assertSynthesisTestAbsent(t, f.pin)
	if got := f.originHead(); got != base {
		t.Fatalf("cascade moved the default branch from %s to %s", base, got)
	}
	if got := readSynthesisTestFile(t, f.gh); got != ghBefore+"pr view\npr view\npr view\n" {
		t.Fatalf("restored cascade should observe, recheck and reuse the existing PR: %q", got)
	}
	if got := readSynthesisTestFile(t, f.body); got != body {
		t.Fatalf("existing PR body changed: %q", got)
	}
	if got := gittest.Output(t, f.root, "show", "HEAD:"+run.ContentPath(f.projectID, f.runID, "push")); !strings.Contains(got, "Updated cascade evidence.") {
		t.Fatalf("cascade did not refresh the synthesis canvas: %q", got)
	}
}

// A ship continuation must not attach (switch, check out or freshen) the
// pinned checkout before it proves the synthesis left it untouched.
func TestPushSynthesisCascadeStopsBeforeWorkspaceAttach(t *testing.T) {
	type tc struct {
		name, workspace string
		drift           string // agent snippet run after the canvas is authored
		walk            []string
		finish          string // drive finishWalk from this stage instead of a verb
	}
	const detachCommit = `git -C "$tree" checkout -q --detach
printf 'stray\n' > "$tree/stray.txt"
git -C "$tree" add stray.txt
git -C "$tree" commit -q -m 'stray detached synthesis commit'`
	const otherBranch = `git -C "$tree" checkout -q -b other`
	for _, c := range []tc{
		{name: "build ship detached commit", drift: detachCommit, walk: []string{"build", "--ship"}},
		{name: "review ship detached commit in named workspace", workspace: "bench", drift: detachCommit, walk: []string{"review", "--ship"}},
		{name: "review ship other branch", drift: otherBranch, walk: []string{"review", "--ship"}},
		{name: "design ship detached commit", drift: detachCommit, walk: []string{"design", "--ship"}},
		{name: "finish from review detached commit", drift: detachCommit, finish: "review"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPinnedPushFixture(t)
			gittest.WriteAndCommit(t, f.root, run.ContentPath(f.projectID, f.runID, "design"),
				"# Design\n\n## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n\nShip the feature.\n", "Design the run")
			tree := f.clonePath
			if c.workspace != "" {
				md := f.reloadRun()
				md.Workspace = c.workspace
				if err := run.Save(f.root, md); err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, f.root, "add", run.Dir(f.projectID, f.runID)+"/run.json")
				gittest.Run(t, f.root, "commit", "-m", "Bind named workspace")
				var err error
				tree, err = workspace.Acquire(f.root, f.projectID, md.Workspace, f.projectID+"/"+f.runID)
				if err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, tree, "fetch", f.clonePath, f.branch)
				gittest.Run(t, tree, "checkout", "-b", f.branch, "FETCH_HEAD")
			}
			f.agent("")
			f.pushPR(0, "opened PR: "+synthesisPR)
			first := f.tipSHA

			reviewed := gittest.WriteAndCommit(t, tree, "reviewed.txt", "reviewed update\n", "later reviewed update")
			f.agent(c.drift)
			f.pushPR(1, tree, reviewed)
			drift := gittest.HeadSHA(t, tree)
			ref, _ := git.Output(tree, "symbolic-ref", "-q", "HEAD")
			ref = strings.TrimSpace(ref)
			if drift == reviewed && ref == "refs/heads/"+f.branch {
				t.Fatalf("synthesis left no drift to protect")
			}
			const ghBefore = "pr list\npr create\n"
			assertHeld := func() {
				t.Helper()
				if got := gittest.HeadSHA(t, tree); got != drift {
					t.Fatalf("checkout moved from %s to %s", drift, got)
				}
				got, _ := git.Output(tree, "symbolic-ref", "-q", "HEAD")
				if got = strings.TrimSpace(got); got != ref {
					t.Fatalf("HEAD attachment changed from %q to %q", ref, got)
				}
				if c.drift == detachCommit {
					if got := readSynthesisTestFile(t, filepath.Join(tree, "stray.txt")); got != "stray\n" {
						t.Fatalf("detached commit's file = %q", got)
					}
				}
				if got := readSynthesisTestFile(t, f.pin); got != reviewed+"\n" {
					t.Fatalf("pending pin = %q, want %s", got, reviewed)
				}
				f.assertState(reviewed, first, run.StatusPushed)
				if got := readSynthesisTestFile(t, f.gh); got != ghBefore {
					t.Fatalf("refused continuation called GitHub: %q", got)
				}
				if got := readSynthesisTestFile(t, f.agents); got != "turn\nturn\n" {
					t.Fatalf("refused continuation started an agent: %q", got)
				}
			}
			assertHeld()

			hook := f.hooksCanary()
			t.Setenv("MOE_TEST_SYNTHESIS_REVIEW", readyPushReview+"\nReviewed the restored checkout.\n")
			f.agent(`printf '\nRestored evidence.\n' >> "$canvas"`, `
case "$canvas" in
  */documents/review/content.md)
    printf '%s' "$MOE_TEST_SYNTHESIS_REVIEW" > "$canvas"
    exit ;;
  */documents/design/content.md)
    printf '# Design\n\n## Gate\n\n%sjson\n{"status":"ready"}\n%s\n\nRedesigned after restore.\n' '`+"\x60\x60\x60"+`' '`+"\x60\x60\x60"+`' > "$canvas"
    exit ;;
esac
`+fakeBuildCanvasesSnippet("Rebuilt after restoring the pinned checkout.")+`
if [ -n "$build_canvas" ]; then exit; fi
`)
			walk := func(want int, words ...string) {
				t.Helper()
				if c.finish == "" {
					f.assertPush(want, append([]string{"--no-cooldown", "sdlc"}, c.walk...), words...)
					return
				}
				defer cooldownSkipped.Store(cooldownSkipped.Swap(true))
				t.Setenv("MOE_HOME", f.root)
				t.Setenv("NO_COLOR", "1")
				var stdout, stderr bytes.Buffer
				if got := finishWalk(f.root, f.reloadRun(), c.finish, &stdout, &stderr)(); got != want {
					t.Fatalf("finish from %s = %d, want %d\n%s%s", c.finish, got, want, &stdout, &stderr)
				}
				for _, w := range words {
					if !strings.Contains(stdout.String()+stderr.String(), w) {
						t.Fatalf("finish from %s missing %q\n%s%s", c.finish, w, &stdout, &stderr)
					}
				}
			}
			walk(1, "push synthesis: workspace "+tree, f.pin, reviewed, "rerun `moe sdlc push --pr")
			assertHeld()
			assertSynthesisTestAbsent(t, hook)

			// The operator saves the stray work and restores the pinned checkout.
			if c.drift == detachCommit {
				gittest.Run(t, tree, "branch", "saved-synthesis", drift)
			}
			gittest.Run(t, tree, "checkout", "-q", f.branch)
			walk(0, "existing PR: "+synthesisPR)
			f.assertState(reviewed, reviewed, run.StatusPushed)
			assertSynthesisTestAbsent(t, f.pin)
			if got := readSynthesisTestFile(t, hook); got != "hook\n" {
				t.Fatalf("restored continuation hook log = %q", got)
			}
			if got := readSynthesisTestFile(t, f.agents); got != "turn\nturn\nturn\n" {
				t.Fatalf("restored continuation synthesis log = %q", got)
			}
			if got := readSynthesisTestFile(t, f.gh); !strings.HasPrefix(got, ghBefore) || strings.Count(got, "pr create") != 1 {
				t.Fatalf("restored continuation GitHub log = %q", got)
			}
		})
	}
}

func (f *pinnedPushFixture) assertBangPush(wantCode int, want ...string) {
	f.t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		f.t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "!!\n"); err != nil {
		w.Close()
		f.t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = oldStdin }()
	defer cooldownSkipped.Store(cooldownSkipped.Swap(true))

	var stdout, stderr bytes.Buffer
	if code := promptPushNextStage(&command{Name: "push"}, nil, nil, f.root, f.reloadRun(),
		"moe sdlc push "+f.projectID+"/"+f.runID, &stdout, &stderr); code != wantCode {
		f.t.Fatalf("!! at push = %d, want %d\n%s%s", code, wantCode, &stdout, &stderr)
	}
	for _, word := range want {
		if !strings.Contains(stdout.String()+stderr.String(), word) {
			f.t.Fatalf("!! at push missing %q\n%s%s", word, &stdout, &stderr)
		}
	}
}

func TestPushSynthesisCascadeKeepsPRHeadThroughHookRecovery(t *testing.T) {
	f := newPinnedPushFixture(t)
	f.agent("")
	f.pushPR(0)
	gittest.WriteAndCommit(t, f.clonePath, "reviewed.txt", "reviewed update\n", "later reviewed update")
	observed := filepath.Join(t.TempDir(), "pr-head")
	t.Setenv("MOE_TEST_SYNTHESIS_PR_HEAD_FILE", observed)
	writeHookScript(t, f.root, f.projectID, "pre-push", "10-once", `#!/bin/sh
test -f "$MOE_TEST_SYNTHESIS_PR_HEAD_FILE"
`)
	f.agent("", fakeBuildCanvasesSnippet("Repaired the failing hook.")+`
if [ -n "$build_canvas" ]; then
  git -C "$MOE_TEST_SYNTHESIS_ORIGIN" rev-parse main > "$MOE_TEST_SYNTHESIS_PR_HEAD_FILE"
  exit
fi
`)

	f.assertBangPush(1, "push deferred to recovery (pre-push hook)", "moved or is unavailable/closed; refusing ship")
	f.assertState(f.tipSHA, f.tipSHA, run.StatusPushed)
	assertSynthesisTestAbsent(t, f.pin)
	if got := readSynthesisTestFile(t, f.gh); got != "pr list\npr create\npr view\npr view\n" {
		t.Fatalf("recovery retry should recheck the first observation: %q", got)
	}
	if got := readSynthesisTestFile(t, f.agents); got != "turn\n" {
		t.Fatalf("refused recovery retry started synthesis: %q", got)
	}
}

func TestPushSynthesisPendingAdmission(t *testing.T) {
	for _, name := range []string{"detached", "other branch", "malformed", "unavailable", "named workspace"} {
		t.Run(name, func(t *testing.T) {
			f := newPinnedPushFixture(t)
			path := f.clonePath
			if name == "named workspace" || name == "unavailable" {
				md := f.reloadRun()
				md.Workspace = "bench"
				if err := run.Save(f.root, md); err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, f.root, "add", run.Dir(f.projectID, f.runID)+"/run.json")
				gittest.Run(t, f.root, "commit", "-m", "Bind named workspace")
				var err error
				path, err = workspace.Acquire(f.root, f.projectID, md.Workspace, f.projectID+"/"+f.runID)
				if err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, path, "fetch", f.clonePath, f.branch)
				gittest.Run(t, path, "checkout", "-b", f.branch, "FETCH_HEAD")
			}
			gittest.Run(t, f.clonePath, "push", f.origin, f.branch)
			gittest.WriteFile(t, f.pin, f.tipSHA+"\n")
			hook := f.hooksCanary()
			f.agent("")
			want := []string{f.pin}
			switch name {
			case "detached":
				gittest.Run(t, path, "checkout", "--detach", f.tipSHA)
				want = append(want, path, "not a symbolic ref", f.tipSHA)
			case "other branch":
				gittest.Run(t, path, "checkout", "-b", "other")
				want = append(want, "refs/heads/other", f.tipSHA)
			case "malformed":
				gittest.WriteFile(t, f.pin, f.tipSHA+"\nextra\n")
				f.writeTestGate(noShipGate)
				want = append(want, "one full Git object ID")
			case "unavailable":
				if err := os.Rename(path, path+".unavailable"); err != nil {
					t.Fatal(err)
				}
				want = append(want, filepath.Join(path, ".git"), "no such file")
			case "named workspace":
				gittest.Run(t, path, "commit", "--allow-empty", "-m", "unreviewed named workspace change")
				want = append(want, path, gittest.HeadSHA(t, path))
			}
			f.pushPR(1, want...)
			f.assertState(f.tipSHA, "", run.StatusInProgress)
			for _, file := range []string{hook, f.agents, f.gh} {
				assertSynthesisTestAbsent(t, file)
			}
			if name == "named workspace" {
				gittest.Run(t, path, "reset", "--hard", f.tipSHA)
				f.pushPR(0, "opened PR: "+synthesisPR)
				f.assertState(f.tipSHA, f.tipSHA, run.StatusPushed)
				assertSynthesisTestAbsent(t, f.pin)
			}
		})
	}
}

func TestPushSynthesisPinFileFailures(t *testing.T) {
	t.Run("write after publication", func(t *testing.T) {
		f := newPinnedPushFixture(t)
		hook := filepath.Join(f.origin, "hooks", "post-receive")
		gittest.WriteFile(t, hook, "#!/bin/sh\nmkdir -p \"$MOE_TEST_SYNTHESIS_PIN\"\n")
		if err := os.Chmod(hook, 0o755); err != nil {
			t.Fatal(err)
		}
		f.agent("")
		f.pushPR(1, "save pin", f.pin, f.tipSHA)
		f.assertState(f.tipSHA, "", run.StatusInProgress)
		assertSynthesisTestAbsent(t, f.agents)
		assertSynthesisTestAbsent(t, f.gh)
	})
	t.Run("remove after synthesis", func(t *testing.T) {
		f := newPinnedPushFixture(t)
		f.agent(`mv "$MOE_TEST_SYNTHESIS_PIN" "$MOE_TEST_SYNTHESIS_PIN.saved"
mkdir "$MOE_TEST_SYNTHESIS_PIN"
cp "$MOE_TEST_SYNTHESIS_PIN.saved" "$MOE_TEST_SYNTHESIS_PIN/keep"`)
		f.pushPR(1, "clear pin", f.pin)
		f.assertState(f.tipSHA, "", run.StatusInProgress)
		f.assertCanvas(f.tipSHA)
		assertSynthesisTestAbsent(t, f.gh)
	})
}

func TestPushSynthesisCleanFailureAllowsRetry(t *testing.T) {
	f := newPinnedPushFixture(t)
	f.agent("exit 42")
	f.pushPR(42, "exit status 42")
	f.assertState(f.tipSHA, "", run.StatusInProgress)
	f.assertCanvas(f.tipSHA)
	assertSynthesisTestAbsent(t, f.pin)
	assertSynthesisTestAbsent(t, f.gh)
	f.agent(`printf '\nSuccessful retry.\n' >> "$canvas"`)
	f.pushPR(0, "opened PR: "+synthesisPR)
	f.assertState(f.tipSHA, f.tipSHA, run.StatusPushed)
}

func TestPushSynthesisAgentExitSeparateFromQuota(t *testing.T) {
	f := newPinnedPushFixture(t)
	f.agent("exit " + strconv.Itoa(exitNotStarted))
	f.pushPR(exitNotStarted, "claude exited: exit status 75")
	f.assertState(f.tipSHA, "", run.StatusInProgress)
	assertSynthesisTestAbsent(t, f.pin)

	// The same numeric code from the agent is a ship failure for the ride.
	t.Setenv("MOE_HOME", f.root)
	previous := cooldownSkipped.Swap(true)
	t.Cleanup(func() { cooldownSkipped.Store(previous) })
	f.agent(`printf '\nFailed during cascade.\n' >> "$canvas"
exit ` + strconv.Itoa(exitNotStarted))
	var out bytes.Buffer
	steps, shipped, code := cascadeShipStep("sdlc", f.reloadRun(), &out, &out)
	if shipped || code != 1 || len(steps) != 1 || steps[0].code != 1 ||
		!strings.Contains(out.String(), "claude exited: exit status 75") {
		t.Fatalf("cascade = (%+v, shipped %t, exit %d)\n%s", steps, shipped, code, &out)
	}
	f.assertState(f.tipSHA, "", run.StatusInProgress)
	assertSynthesisTestAbsent(t, f.pin)
	assertSynthesisTestAbsent(t, f.gh)
}

func TestPushSynthesisQuotaRefresh(t *testing.T) {
	for _, name := range []string{"keep published checkout", "refuse drift after wait"} {
		t.Run(name, func(t *testing.T) {
			f := newPinnedPushFixture(t)
			newer := gittest.Output(t, f.clonePath, "commit-tree", "HEAD^{tree}", "-p", f.tipSHA, "-m", "default contains shipment")
			oldFactory, oldRead := newCooldownGate, readStageQuota
			t.Cleanup(func() { newCooldownGate, readStageQuota = oldFactory, oldRead })
			now := time.Now()
			reads := 0
			readStageQuota = func(context.Context, string, string, []string) (agent.Quota, error) {
				reads++
				if reads == 1 {
					return quota(99, now.Add(time.Second)), nil
				}
				return quota(10, time.Time{}), nil
			}
			newCooldownGate = func(resume string, w io.Writer) *cooldownGate {
				g := oldFactory(resume, w)
				g.start = now
				g.now = func() time.Time { return now }
				g.after = func(d time.Duration) <-chan time.Time {
					now = now.Add(d)
					gittest.Run(t, f.clonePath, "update-ref", "refs/remotes/origin/main", newer)
					if name == "refuse drift after wait" {
						gittest.Run(t, f.clonePath, "update-ref", "refs/heads/"+f.branch, newer)
					}
					tick := make(chan time.Time, 1)
					tick <- now
					return tick
				}
				return g
			}
			f.agent("")
			args := []string{"sdlc", "push", "--pr"}
			if name == "refuse drift after wait" {
				f.assertPush(exitNotStarted, args, "quota recovered", "already published", f.tipSHA, newer)
				f.assertState(f.tipSHA, "", run.StatusInProgress)
				assertSynthesisTestAbsent(t, f.agents)
				assertSynthesisTestAbsent(t, f.gh)
				if got := readSynthesisTestFile(t, f.pin); got != f.tipSHA+"\n" {
					t.Fatalf("quota refresh lost the original pin: %q", got)
				}
			} else {
				f.assertPush(0, args, "quota recovered", "opened PR")
				f.assertState(f.tipSHA, f.tipSHA, run.StatusPushed)
				assertSynthesisTestAbsent(t, f.pin)
			}
			if reads != 2 {
				t.Fatalf("quota reads = %d, want two", reads)
			}
		})
	}
}

func TestPushSynthesisPreservesPinAcrossAdditionalTurns(t *testing.T) {
	const fixCanvas = "Indexed the knowledge topic."
	const inputCanvas = "Received fresh operator input."
	for _, tc := range []struct {
		name, diagnostic, canvas string
		agent                    func(*pinnedPushFixture)
	}{
		{"project document fix", "project-doc hygiene (headless fix turn)", fixCanvas, func(f *pinnedPushFixture) {
			seedKnowledgeIndex(f.t, f.root)
			f.agent(`root=${canvas%%/projects/*}
if [ -f "$root/projects/tele/knowledge/topics/orphan.md" ]; then
  ` + indexOrphan + `
  printf '\n` + fixCanvas + `\n' >> "$canvas"
  exit "$MOE_TEST_SYNTHESIS_EXIT"
else
  ` + orphanTurn + `
fi`)
		}},
		{"input re-entry", "entering push again", inputCanvas, func(f *pinnedPushFixture) {
			bin, err := os.Executable()
			if err != nil {
				f.t.Fatal(err)
			}
			f.t.Setenv("MOE_TEST_SYNTHESIS_TEST_BIN", bin)
			f.t.Setenv("MOE_TEST_SYNTHESIS_INPUT_ROOT", f.root)
			f.agent(`if [ "$(wc -l < "$MOE_TEST_SYNTHESIS_AGENTS")" -eq 1 ]; then
  "$MOE_TEST_SYNTHESIS_TEST_BIN" -test.run '^TestPushSynthesisAddInputChild$'
else
  printf '%s' "$prompt" | grep -q 'Check the published evidence again.'
  printf '\n` + inputCanvas + `\n' >> "$canvas"
  exit "$MOE_TEST_SYNTHESIS_EXIT"
fi`)
		}},
	} {
		for _, code := range []int{0, 42} {
			t.Run(tc.name+"/exit "+strconv.Itoa(code), func(t *testing.T) {
				f := newPinnedPushFixture(t)
				t.Setenv("MOE_TEST_SYNTHESIS_EXIT", strconv.Itoa(code))
				tc.agent(f)
				if code == 0 {
					f.pushPR(0, tc.diagnostic, "opened PR")
					f.assertState(f.tipSHA, f.tipSHA, run.StatusPushed)
					if got := readSynthesisTestFile(t, f.body); !strings.Contains(got, tc.canvas) {
						t.Fatalf("second turn body missing: %q", got)
					}
				} else {
					f.pushPR(code, tc.diagnostic, "exit status 42")
					f.assertState(f.tipSHA, "", run.StatusInProgress)
					assertSynthesisTestAbsent(t, f.gh)
					path := run.ContentPath(f.projectID, f.runID, "push")
					if got := gittest.Output(t, f.root, "show", "HEAD:"+path); !strings.Contains(got, tc.canvas) {
						t.Fatalf("failed second turn canvas missing: %q", got)
					}
				}
				if got := readSynthesisTestFile(t, f.agents); got != "turn\nturn\n" {
					t.Fatalf("synthesis turns = %q, want two", got)
				}
				assertSynthesisTestAbsent(t, f.pin)
			})
		}
	}
}

func TestPushSynthesisAddInputChild(t *testing.T) {
	root := os.Getenv("MOE_TEST_SYNTHESIS_INPUT_ROOT")
	if root == "" {
		t.Skip("subprocess helper for synthesis input re-entry")
	}
	if _, err := input.Add(root, "tele", "fix-it", "Check the published evidence again."); err != nil {
		t.Fatal(err)
	}
}

// TestPushSynthesisRefusesSeededPRBody: a synthesis turn that exits 0
// with `## PR body` still on the seeded skeleton text — silently, or
// after editing only a later section — must not open a PR with the
// template as its description. The published branch, the committed
// canvas and the in-progress status stay for a retry with no cleanup.
func TestPushSynthesisRefusesSeededPRBody(t *testing.T) {
	seed := extractMarkdownSection(pushCanvasSkeleton, "PR body")
	for _, tc := range []struct {
		name, before string
		canvas       func(string) bool
	}{
		{"silent", "exit 0", func(got string) bool { return got == pushCanvasSkeleton }},
		{"later section only", `printf '\nReady: review found nothing.\n' >> "$canvas"
exit 0`, func(got string) bool {
			return got != pushCanvasSkeleton && strings.HasSuffix(got, "\nReady: review found nothing.\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPinnedPushFixture(t)
			main := f.originHead()
			f.agent("", tc.before)
			canvasPath := filepath.Join(f.root, run.ContentPath(f.projectID, f.runID, "push"))
			f.pushPR(1, canvasPath, "## PR body", "still holds the seeded template",
				"already published", "no PR was opened", "moe sdlc push --pr "+f.projectID+"/"+f.runID)
			committed := gittest.Output(t, f.root, "show", "HEAD:"+run.ContentPath(f.projectID, f.runID, "push"))
			// The file bytes stand for the commit: the status check below
			// proves the canvas has no uncommitted change.
			if !strings.Contains(committed, seed) || !tc.canvas(readSynthesisTestFile(t, canvasPath)) {
				t.Fatalf("committed canvas = %q", committed)
			}
			if got := gittest.Output(t, f.root, "status", "--porcelain", "--", run.ContentPath(f.projectID, f.runID, "push")); got != "" {
				t.Fatalf("push canvas not committed: %q", got)
			}
			if got := readSynthesisTestFile(t, f.gh); got != "pr list\n" {
				t.Fatalf("seeded body reached GitHub: %q", got)
			}
			assertSynthesisTestAbsent(t, f.body)
			f.assertState(f.tipSHA, "", run.StatusInProgress)
			if f.originHead() != main {
				t.Fatal("refused PR route moved the default branch")
			}
			assertSynthesisTestAbsent(t, f.pin)
			assertSynthesisTestAbsent(t, prRecordPendingPath(f.root, f.reloadRun()))
			idx, err := run.BuildJournalIndex(f.root)
			if err != nil {
				t.Fatal(err)
			}
			if key := f.projectID + "/" + f.runID; idx.PRURL[key] != "" || idx.PRHead[key] != "" {
				t.Fatalf("refusal recorded a PR: %q at %q", idx.PRURL[key], idx.PRHead[key])
			}

			// Retry on the same run with a real body and no manual cleanup.
			f.agent("")
			f.pushPR(0, "opened PR: "+synthesisPR)
			if got := readSynthesisTestFile(t, f.gh); got != "pr list\npr list\npr create\n" {
				t.Fatalf("retry GitHub calls = %q", got)
			}
			if got, want := readSynthesisTestFile(t, f.body), "Read published source at "+f.tipSHA+"."; got != want {
				t.Fatalf("retry body = %q, want %q", got, want)
			}
			f.assertState(f.tipSHA, f.tipSHA, run.StatusPushed)
			assertSynthesisTestAbsent(t, f.pin)
		})
	}
}

// TestPushSynthesisExistingPRIgnoresSeededBody: the refusal guards only
// the body a new PR would publish. A re-push to an open PR whose
// refreshed canvas carries the seeded `## PR body` still refreshes the
// canvas and records the new head, and the PR keeps its description.
func TestPushSynthesisExistingPRIgnoresSeededBody(t *testing.T) {
	f := newPinnedPushFixture(t)
	f.agent("")
	f.pushPR(0, "opened PR: "+synthesisPR)
	priorBody := readSynthesisTestFile(t, f.body)
	t.Setenv("MOE_TEST_SYNTHESIS_EXISTING", "1")
	reviewed := gittest.WriteAndCommit(t, f.clonePath, "reviewed.txt", "reviewed update\n", "later reviewed update")
	f.agent("", `cat > "$canvas" <<'SKELETON'
`+pushCanvasSkeleton+`
Refreshed for the re-push.
SKELETON
exit 0`)
	f.pushPR(0, "existing PR: "+synthesisPR)
	if got := readSynthesisTestFile(t, f.gh); got != "pr list\npr create\npr list\n" {
		t.Fatalf("existing PR should only be looked up: %q", got)
	}
	if got := readSynthesisTestFile(t, f.body); got != priorBody {
		t.Fatalf("existing PR body changed: %q", got)
	}
	f.assertState(reviewed, reviewed, run.StatusPushed)
	got := gittest.Output(t, f.root, "show", "HEAD:"+run.ContentPath(f.projectID, f.runID, "push"))
	if !strings.Contains(got, "Refreshed for the re-push.") || extractMarkdownSection(got, "PR body") != extractMarkdownSection(pushCanvasSkeleton, "PR body") {
		t.Fatalf("existing PR canvas not refreshed with the seed: %q", got)
	}
}
