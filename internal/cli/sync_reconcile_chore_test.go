package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sandbox"
)

func (f *reconcileFixture) addChore(name, trigger string) {
	f.t.Helper()
	addTriggerChore(f.t, f.root, f.projectID, name, trigger)
}

func mergedPRState(base, head, landing string) string {
	return fmt.Sprintf(`{"state":"MERGED","baseRefOid":%q,"headRefOid":%q,"mergeCommit":{"oid":%q}}`, base, head, landing)
}

func prFileReply(total int, paths ...string) string {
	type file struct {
		Path string `json:"path"`
	}
	files := make([]file, 0, len(paths))
	for _, path := range paths {
		files = append(files, file{path})
	}
	body, _ := json.Marshal(struct {
		Files        []file `json:"files"`
		ChangedFiles int    `json:"changedFiles"`
	}{files, total})
	return string(body)
}

// reconcile runs one sweep over the fixture's project and returns how
// many runs transitioned and what went to stderr.
func (f *reconcileFixture) reconcile() (int, string) {
	f.t.Helper()
	var stdout, stderr bytes.Buffer
	if err := reconcilePushedRuns(f.root, f.projectID, reconcileVia{}, &stdout, &stderr); err != nil {
		f.t.Fatalf("reconcile: %v\nstdout: %s\nstderr: %s", err, &stdout, &stderr)
	}
	return reconciledRuns(stdout.String()), stderr.String()
}

// reconciledRuns counts the runs a reconcile sweep transitioned:
// reconcileOnePushedRun prints its `<id>: pushed -> merged|closed` line
// if and only if the terminal transition committed.
func reconciledRuns(stdout string) int {
	return strings.Count(stdout, ": pushed -> ")
}

func (f *reconcileFixture) assertPRMerge(landing string, chores ...string) {
	f.t.Helper()
	if md := f.reload(); md.Status != run.StatusMerged {
		f.t.Fatalf("status = %s, want merged", md.Status)
	}
	body := lastCommitMessage(f.t, f.root)
	if !slices.Contains(strings.Split(body, "\n"), "MoE-Merged: "+landing) {
		f.t.Fatalf("missing merge SHA %s in:\n%s", landing, body)
	}
	var got []string
	for line := range strings.SplitSeq(body, "\n") {
		if key, ok := strings.CutPrefix(line, "MoE-Chore-Touched: "); ok {
			got = append(got, key)
		}
	}
	var want []string
	for _, name := range chores {
		want = append(want, f.projectID+"/"+name)
	}
	if !slices.Equal(got, want) {
		f.t.Fatalf("chore touches = %v, want %v", got, want)
	}
}

func TestReconcileStampsWholeRebasedPR(t *testing.T) {
	f := newReconcileFixture(t, run.StatusPushed)
	f.addChore("deps", "go.mod")
	f.addChore("base", "base-only")
	f.addChore("reverted", "reverted")

	src := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
	gittest.Run(t, src, "switch", "-c", "topic")
	gittest.WriteFile(t, filepath.Join(src, "go.mod"), "module example.com/rebased\n")
	gittest.WriteFile(t, filepath.Join(src, "reverted"), "temporary\n")
	gittest.Commit(t, src, "Change dependencies")
	gittest.Run(t, src, "rm", "reverted")
	head := gittest.WriteAndCommit(t, src, "README.md", "new README\n", "Update README")
	gittest.Run(t, src, "switch", "main")
	base := gittest.WriteAndCommit(t, src, "base-only", "base update\n", "Concurrent base change")
	gittest.Run(t, src, "switch", "topic")
	gittest.Run(t, src, "rebase", "main")
	landing := gittest.HeadSHA(t, src)
	if landing == head || gittest.Output(t, src, "diff", "--name-only", "HEAD^", "HEAD") != "README.md\nreverted" {
		t.Fatal("fixture must rewrite the PR head and put go.mod in an earlier commit")
	}

	spy := fakeGh(t, map[string]string{f.prURL: mergedPRState(base, head, landing)})
	spy.setPRFiles(t, f.prURL, prFileReply(2, "README.md", "go.mod"))
	if moved, warning := f.reconcile(); moved != 1 || warning != "" {
		t.Fatalf("reconcile = %d, warning %q, want one clean transition", moved, warning)
	}
	f.assertPRMerge(landing, "deps")
	mds, err := run.Scan(f.root)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := run.BuildJournalIndex(f.root)
	if err != nil {
		t.Fatal(err)
	}
	defs, err := chore.LoadProject(f.root, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range defs {
		state := chore.Evaluate(d, mds, idx, time.Now())
		if got := slices.Contains(state.Reasons, "changed paths"); got != (d.Name == "deps") {
			t.Errorf("%s reasons = %v", d.Name, state.Reasons)
		}
	}
	before := gittest.HeadSHA(t, f.root)
	if moved, warning := f.reconcile(); moved != 0 || warning != "" ||
		gittest.HeadSHA(t, f.root) != before || len(spy.Lines()) != 1 {
		t.Fatalf("repeat reconcile = %d, %q, deletes %v", moved, warning, spy.Lines())
	}
}

func TestReconcilePRFilesAtLimit(t *testing.T) {
	var paths []string
	for i := 1; i <= 100; i++ {
		paths = append(paths, fmt.Sprintf("file-%03d", i))
	}
	t.Run("complete", func(t *testing.T) {
		f := newReconcileFixture(t, run.StatusPushed)
		f.addChore("last", paths[99])
		// There are no comparison OIDs to fetch or diff in this response.
		spy := fakeGh(t, map[string]string{f.prURL: mergedPRState("", "", "landing")})
		spy.setPRFiles(t, f.prURL, prFileReply(100, paths...))
		if moved, warning := f.reconcile(); moved != 1 || warning != "" {
			t.Fatalf("reconcile = %d, warning %q", moved, warning)
		}
		f.assertPRMerge("landing", "last")
	})
	t.Run("overflow", func(t *testing.T) {
		f := newReconcileFixture(t, run.StatusPushed)
		f.addChore("overflow", "file-101")
		f.addChore("later", "later")
		f.addChore("base", "base-only")
		src := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
		gittest.Run(t, src, "switch", "-c", "topic")
		for _, path := range paths {
			gittest.WriteFile(t, filepath.Join(src, path), "added by the PR\n")
		}
		gittest.WriteFile(t, filepath.Join(src, "reverted"), "temporary\n")
		gittest.Commit(t, src, "Add first 100 paths")
		gittest.Run(t, src, "rm", "reverted")
		head := gittest.WriteAndCommit(t, src, "file-101", "overflow\n", "Add last path")
		gittest.Run(t, src, "switch", "main")
		base := gittest.WriteAndCommit(t, src, "base-only", "base update\n", "Concurrent base change")
		gittest.Run(t, src, "switch", "topic")
		gittest.Run(t, src, "rebase", "main")
		landing := gittest.HeadSHA(t, src)
		gittest.Run(t, src, "switch", "main")
		gittest.Run(t, src, "merge", "--ff-only", "topic")
		gittest.Run(t, src, "branch", "-d", "topic")
		gittest.WriteAndCommit(t, src, "later", "after the PR\n", "Advance default branch")
		gittest.Run(t, src, "push", "origin", "main")
		// The original PR head is local but was never pushed to this origin.
		spy := fakeGh(t, map[string]string{f.prURL: mergedPRState(base, head, landing)})
		spy.setPRFiles(t, f.prURL, prFileReply(101, paths...))
		if moved, warning := f.reconcile(); moved != 1 || warning != "" {
			t.Fatalf("reconcile = %d, warning %q", moved, warning)
		}
		f.assertPRMerge(landing, "overflow")
	})
}

func TestReconcilePRFilesFetchesOriginalHead(t *testing.T) {
	f := newReconcileFixture(t, run.StatusPushed)
	const path = " leading\nspace "
	f.addChore("literal", path)
	src := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
	base := gittest.HeadSHA(t, src)
	origin := gittest.Output(t, src, "remote", "get-url", "origin")
	writer := t.TempDir()
	gittest.Run(t, "", "clone", origin, writer)
	head := gittest.WriteAndCommit(t, writer, path, "only in the original PR\n", "Change literal path")
	gittest.Run(t, writer, "push", "origin", "HEAD:refs/heads/topic")
	gittest.Run(t, writer, "push", "origin", "--delete", "topic")
	gittest.RunFails(t, src, "cat-file", "-e", head)
	fakeGh(t, map[string]string{f.prURL: mergedPRState(base, head, "landing")})
	if moved, warning := f.reconcile(); moved != 1 || warning != "" {
		t.Fatalf("reconcile = %d, warning %q", moved, warning)
	}
	f.assertPRMerge("landing", "literal")
	gittest.Run(t, src, "cat-file", "-e", head)
}

func TestReconcilePRFilesIncludesIgnoredGitlink(t *testing.T) {
	f := newReconcileFixture(t, run.StatusPushed)
	f.addChore("gitlink", "deps/lib")
	f.addChore("unicode", "résumé.txt")

	src := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
	base, nextPointer := commitIgnoredChoreGitlink(t, src)
	gittest.Run(t, src, "update-index", "--cacheinfo", "160000", nextPointer, "deps/lib")
	head := gittest.WriteAndCommit(t, src, "résumé.txt", "PR update\n", "Change two paths")

	spy := fakeGh(t, map[string]string{f.prURL: mergedPRState(base, head, head)})
	spy.setPRFiles(t, f.prURL, prFileReply(2, "résumé.txt"))
	if moved, warning := f.reconcile(); moved != 1 || warning != "" {
		t.Fatalf("reconcile = %d, warning %q, want one clean transition", moved, warning)
	}
	f.assertPRMerge(head, "gitlink", "unicode")
}

func TestExplicitSyncRetainsAskpassForPRComparison(t *testing.T) {
	gittest.RequireHTTPSTransport(t)
	f := newReconcileFixture(t, run.StatusPushed)
	f.addChore("deps", "go.mod")
	src := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
	base := gittest.HeadSHA(t, src)

	// Serve a real private Git origin. The ordinary fetch is restricted to
	// main, so the comparison must fetch the original PR head separately.
	origin := filepath.Join(t.TempDir(), "project.git")
	gittest.Run(t, "", "clone", "--bare", src, origin)
	writer := gittest.InitSeeded(t)
	gittest.Run(t, writer, "fetch", origin, "main")
	gittest.Run(t, writer, "switch", "--detach", "FETCH_HEAD")
	head := gittest.WriteAndCommit(t, writer, "go.mod", "module example.com/pr\n", "PR change")
	gittest.Run(t, writer, "push", origin, "HEAD:refs/heads/topic")
	gittest.Run(t, origin, "update-server-info")
	files := http.FileServer(http.Dir(origin))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, token, ok := r.BasicAuth()
		if !ok || user != "fixture" || token != "fixture" {
			w.Header().Set("WWW-Authenticate", "Basic realm=project")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		files.ServeHTTP(w, r)
	}))
	defer server.Close()

	askpass := filepath.Join(t.TempDir(), "askpass")
	called := filepath.Join(t.TempDir(), "prompts")
	if err := os.WriteFile(askpass, []byte(`#!/bin/sh
printf '%s\n' "$1" >>"$MOE_SYNC_ASKPASS_LOG"
printf 'fixture\n'
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOE_SYNC_ASKPASS_LOG", called)
	t.Setenv("GIT_ASKPASS", askpass)
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	gittest.Run(t, src, "config", "credential.helper", "")
	gittest.Run(t, src, "remote", "set-url", "origin", server.URL)
	gittest.Run(t, src, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
	gittest.RunFails(t, src, "cat-file", "-e", head)

	bureaucOrigin := filepath.Join(t.TempDir(), "bureaucracy.git")
	gittest.Run(t, "", "init", "--bare", "-b", "main", bureaucOrigin)
	gittest.Run(t, f.root, "remote", "add", "origin", bureaucOrigin)
	gittest.Run(t, f.root, "push", "-u", "origin", "HEAD:refs/heads/main")
	fakeGh(t, map[string]string{f.prURL: mergedPRState(base, head, base)})

	t.Setenv("MOE_HOME", f.root)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"sync"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), f.runID+": pushed -> merged") {
		t.Fatalf("explicit moe sync: exit %d\nstdout: %s\nstderr: %s", code, &stdout, &stderr)
	}
	f.assertPRMerge(base, "deps")
	gittest.Run(t, src, "cat-file", "-e", head)
	if prompts, err := os.ReadFile(called); err != nil || strings.Count(string(prompts), "Username") < 2 {
		t.Fatalf("ordinary and comparison fetches did not both use askpass: %q, %v", prompts, err)
	}
	t.Log(stdout.String())
}

func TestReconcilePRFilesEmpty(t *testing.T) {
	for _, scenario := range []string{"explicit empty list", "empty Git diff", "wildcard only"} {
		t.Run(scenario, func(t *testing.T) {
			f := newReconcileFixture(t, run.StatusPushed)
			f.addChore("all", "*")
			base, head := "", ""
			if scenario != "wildcard only" {
				f.addChore("deps", "go.mod")
			}
			if scenario == "empty Git diff" {
				src := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
				base = gittest.HeadSHA(t, src)
				head = gittest.Commit(t, src, "Empty commit")
			}
			spy := fakeGh(t, map[string]string{f.prURL: mergedPRState(base, head, "landing")})
			if scenario == "explicit empty list" {
				spy.setPRFiles(t, f.prURL, prFileReply(0))
			}
			probeLockDuringGh(t, f.root)
			if moved, warning := f.reconcile(); moved != 1 || warning != "" {
				t.Fatalf("reconcile = %d, warning %q", moved, warning)
			}
			f.assertPRMerge("landing", "all")
			wantCalls := 3
			if scenario == "wildcard only" {
				wantCalls = 2
			}
			if got := spy.LockProbes(); len(got) != wantCalls {
				t.Errorf("GitHub calls = %v, want %d calls", got, wantCalls)
			}
		})
	}
}

func TestReconcilePRFilesDefersUntilVerified(t *testing.T) {
	for _, tc := range []struct {
		name, files, warning string
	}{
		{"missing objects", `{}`, "git fetch origin"},
		{"count mismatch", prFileReply(2), "GitHub reported 2"},
		{"prefix mismatch", prFileReply(2, "elsewhere"), `missing path "elsewhere"`},
		{"count absent", `{"files":[{"path":"elsewhere"}]}`, `missing path "elsewhere"`},
		{"count malformed", `{"changedFiles":"two","files":[{"path":"elsewhere"}]}`, `missing path "elsewhere"`},
		{"files malformed", `{"changedFiles":3,"files":{}}`, "GitHub reported 3"},
		{"duplicate path", prFileReply(2, "elsewhere", "elsewhere"), `missing path "elsewhere"`},
		{"empty path", prFileReply(2, "elsewhere", ""), `missing path "elsewhere"`},
		{"broken definition", prFileReply(1, "go.mod"), "parse chore.json"},
		{"missing merge SHA", prFileReply(1, "go.mod"), "no mergeCommit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReconcileFixture(t, run.StatusPushed)
			f.addChore("deps", "go.mod")
			src := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
			base := gittest.HeadSHA(t, src)
			gittest.WriteFile(t, filepath.Join(src, "README.md"), "another changed path\n")
			gittest.WriteFile(t, filepath.Join(src, "go.mod"), "module example.com/wait\n")
			head := gittest.Commit(t, src, "Change dependencies")
			landing := head
			switch tc.name {
			case "missing objects":
				head = strings.Repeat("1", 40)
			case "count mismatch":
				head = gittest.WriteAndCommit(t, src, "third", "changed too\n", "Add third path")
			case "broken definition":
				gittest.WriteFile(t, filepath.Join(f.root, chore.Dir(f.projectID, "deps"), "chore.json"), "{")
			case "missing merge SHA":
				landing = ""
			}
			spy := fakeGh(t, map[string]string{f.prURL: mergedPRState(base, head, landing)})
			spy.setPRFiles(t, f.prURL, tc.files)
			before := gittest.HeadSHA(t, f.root)
			if moved, warning := f.reconcile(); moved != 0 ||
				!strings.Contains(warning, f.projectID+"/"+f.runID) ||
				!strings.Contains(warning, tc.warning) {
				t.Fatalf("reconcile = %d, warning %q, want warning containing %q", moved, warning, tc.warning)
			}
			if f.reload().Status != run.StatusPushed || len(spy.Lines()) != 0 ||
				gittest.HeadSHA(t, f.root) != before || !sandbox.Exists(f.root, f.projectID, f.runID) {
				t.Fatal("deferred reconciliation must preserve the pushed run, branch, journal and clone")
			}

			landing = gittest.HeadSHA(t, src)
			gittest.WriteFile(t, filepath.Join(spy.stateDir, urlKey(f.prURL)), mergedPRState(base, head, landing))
			gittest.WriteFile(t, filepath.Join(f.root, chore.Dir(f.projectID, "deps"), "chore.json"), "{\"trigger\":\"go.mod\"}\n")
			spy.setPRFiles(t, f.prURL, prFileReply(2, "README.md", "go.mod"))
			if moved, warning := f.reconcile(); moved != 1 || warning != "" {
				t.Fatalf("retry = %d, warning %q, want one clean transition", moved, warning)
			}
			f.assertPRMerge(landing, "deps")
			if len(spy.Lines()) != 1 || gittest.Output(t, f.root, "rev-parse", "HEAD^") != before {
				t.Fatal("retry must delete once and add exactly one terminal commit")
			}
		})
	}
}
