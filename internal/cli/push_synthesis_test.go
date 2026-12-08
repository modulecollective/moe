package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/agent/agenttest"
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

func (f *pinnedPushFixture) agent(extra string) {
	f.t.Helper()
	agenttest.FakeOnPath(f.t, "claude", `#!/bin/sh
set -eu
prompt=
next=0
for arg in "$@"; do
  if [ "$next" = 1 ]; then prompt=$arg; next=0; fi
  case "$arg" in --append-system-prompt) next=1 ;; esac
done
printf 'turn\n' >> "$MOE_TEST_SYNTHESIS_AGENTS"
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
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
		{"failed with drift", `git -C "$tree" commit --allow-empty -m 'failed synthesis commit'; exit 42`, "exit status 42", 1},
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
	f.pushPR(1, "exit status 42")
	f.assertState(f.tipSHA, "", run.StatusInProgress)
	f.assertCanvas(f.tipSHA)
	assertSynthesisTestAbsent(t, f.pin)
	assertSynthesisTestAbsent(t, f.gh)
	f.agent(`printf '\nSuccessful retry.\n' >> "$canvas"`)
	f.pushPR(0, "opened PR: "+synthesisPR)
	f.assertState(f.tipSHA, f.tipSHA, run.StatusPushed)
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
	t.Run("project document fix", func(t *testing.T) {
		f := newPinnedPushFixture(t)
		seedKnowledgeIndex(t, f.root)
		f.agent(`root=${canvas%%/projects/*}
if [ -f "$root/projects/tele/knowledge/topics/orphan.md" ]; then
  ` + indexOrphan + `
  printf '\nIndexed the knowledge topic.\n' >> "$canvas"
else
  ` + orphanTurn + `
fi`)
		f.pushPR(0, "project-doc hygiene (headless fix turn)", "opened PR")
		if got := readSynthesisTestFile(t, f.body); !strings.Contains(got, "Indexed the knowledge topic.") {
			t.Fatalf("fix turn body missing: %q", got)
		}
		if got := readSynthesisTestFile(t, f.agents); got != "turn\nturn\n" {
			t.Fatalf("synthesis turns = %q, want two", got)
		}
		assertSynthesisTestAbsent(t, f.pin)
	})
	t.Run("input re-entry", func(t *testing.T) {
		f := newPinnedPushFixture(t)
		bin, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("MOE_TEST_SYNTHESIS_TEST_BIN", bin)
		t.Setenv("MOE_TEST_SYNTHESIS_INPUT_ROOT", f.root)
		f.agent(`if [ "$(wc -l < "$MOE_TEST_SYNTHESIS_AGENTS")" -eq 1 ]; then
  "$MOE_TEST_SYNTHESIS_TEST_BIN" -test.run '^TestPushSynthesisAddInputChild$'
else
  printf '%s' "$prompt" | grep -q 'Check the published evidence again.'
  printf '\nReceived fresh operator input.\n' >> "$canvas"
fi`)
		f.pushPR(0, "entering push again", "opened PR")
		if got := readSynthesisTestFile(t, f.body); !strings.Contains(got, "Received fresh operator input.") {
			t.Fatalf("input turn body missing: %q", got)
		}
		if got := readSynthesisTestFile(t, f.agents); got != "turn\nturn\n" {
			t.Fatalf("synthesis turns = %q, want two", got)
		}
		assertSynthesisTestAbsent(t, f.pin)
	})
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
