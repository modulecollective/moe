package push

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/sandbox/sandboxtest"
)

func TestGHRepoSpecRefusesStoredRelativeRemote(t *testing.T) {
	// A relative path can also match the owner/repo parser's SSH pattern.
	pj := &project.Metadata{ID: "repo", Remote: "../git@host:owner/repo.git"}
	if repo, err := GHRepoSpec(pj); repo != "" || err == nil ||
		!strings.Contains(err.Error(), "update the remote in projects/repo/project.json") {
		t.Fatalf("GHRepoSpec = %q, %v; want a refusal naming the saved remote setting", repo, err)
	}
}

// TestCheckCleanWorkTreeIgnoresMoeDir locks in the loop the original
// incident exposed: harness-private artifacts dropped into
// `<clone>/.moe/` (the dev-env cache being the first one) must not
// gate the push pre-flight. EnsureAt adds `.moe/` to the clone's
// `.git/info/exclude`, so `git status` doesn't even report the file,
// and CheckCleanWorkTree sees a clean tree.
func TestCheckCleanWorkTreeIgnoresMoeDir(t *testing.T) {
	gittest.SetupEnv(t)
	root := t.TempDir()
	src := filepath.Join(root, "projects", "thing", "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, src, "init", "-b", "main")
	gittest.Run(t, src, "commit", "--allow-empty", "-m", "init")

	clone, err := sandbox.EnsureRetained(root, "thing", "req-a")
	if err != nil {
		t.Fatalf("sandbox.EnsureRetained: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(clone, ".moe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clone, ".moe", "dev-env.env"), []byte("FOO=bar\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := CheckCleanWorkTree(clone, "moe sdlc build thing/req-a"); err != nil {
		t.Fatalf("CheckCleanWorkTree: %v", err)
	}
}

// TestCheckCleanWorkTreePrintsRerun: the dirty-tree refusal offers
// exactly the command it was handed, and with none only the manual
// commit — this package never composes a stage name itself.
func TestCheckCleanWorkTreePrintsRerun(t *testing.T) {
	dir := gittest.Init(t)
	gittest.Commit(t, dir, "base")
	gittest.WriteFile(t, filepath.Join(dir, "loose.txt"), "x\n")

	err := CheckCleanWorkTree(dir, "moe sdlc build p/r")
	if err == nil {
		t.Fatal("got nil, want error for an uncommitted file")
	}
	for _, want := range []string{"1 uncommitted file(s)", "re-run `moe sdlc build p/r` and ask the agent to commit, or commit manually in the sandbox"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q lacks %q", err, want)
		}
	}
	err = CheckCleanWorkTree(dir, "")
	if err == nil || strings.Contains(err.Error(), "re-run") || !strings.HasSuffix(err.Error(), "commit manually in the sandbox") {
		t.Fatalf("empty rerun: got %v, want only the manual clause", err)
	}
}

// TestCheckCleanWorkTreeIgnoresSandboxMountTargets: a committed clone
// whose only dirt is the full set a Claude Code sandbox plants, read
// from outside the sandbox (0-byte 0444 regular files) in a repo with
// no ignore rules covering them, is clean. This is the stalled-io-
// fixture refusal: the branch was committed and push said otherwise.
func TestCheckCleanWorkTreeIgnoresSandboxMountTargets(t *testing.T) {
	dir := gittest.Init(t)
	// No ignore rules at all: the host's ~/.config/git/ignore can list
	// some planted names, which would hide them from git status.
	gittest.Run(t, dir, "config", "core.excludesFile", os.DevNull)
	gittest.Commit(t, dir, "base")
	planted := sandboxtest.PlantMountTargets(t, dir)
	entries, err := git.Status(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(planted) {
		t.Fatalf("git status reports %d entries, want the %d planted ones: %v", len(entries), len(planted), entries)
	}

	if err := CheckCleanWorkTree(dir, "moe sdlc build p/r"); err != nil {
		t.Fatalf("CheckCleanWorkTree: %v", err)
	}
}

// TestCheckCleanWorkTreeNamesRealEditBesideMountTargets: one real
// untracked file among the planted set refuses, counts only that file,
// and names it — and none of the planted ones.
func TestCheckCleanWorkTreeNamesRealEditBesideMountTargets(t *testing.T) {
	dir := gittest.Init(t)
	gittest.Run(t, dir, "config", "core.excludesFile", os.DevNull)
	gittest.Commit(t, dir, "base")
	planted := sandboxtest.PlantMountTargets(t, dir)
	gittest.WriteFile(t, filepath.Join(dir, "loose.go"), "package x\n")

	err := CheckCleanWorkTree(dir, "moe sdlc build p/r")
	if err == nil {
		t.Fatal("got nil, want a refusal for loose.go")
	}
	msg := err.Error()
	for _, want := range []string{"has 1 uncommitted file(s)", "?? loose.go\n"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q lacks %q", msg, want)
		}
	}
	for _, p := range planted {
		if strings.Contains(msg, p) {
			t.Fatalf("error names planted %s:\n%s", p, msg)
		}
	}
}

// TestCheckCleanWorkTreeCapsListedPaths: the refusal lists ten paths
// and folds the rest into one "and N more" line.
func TestCheckCleanWorkTreeCapsListedPaths(t *testing.T) {
	dir := gittest.Init(t)
	gittest.Commit(t, dir, "base")
	for i := range 12 {
		gittest.WriteFile(t, filepath.Join(dir, fmt.Sprintf("f%02d.txt", i)), "x\n")
	}
	msg := fmt.Sprint(CheckCleanWorkTree(dir, ""))
	if !strings.Contains(msg, "has 12 uncommitted file(s)") ||
		!strings.Contains(msg, "?? f09.txt\n") || strings.Contains(msg, "f10.txt") ||
		!strings.Contains(msg, "… and 2 more\n") {
		t.Fatalf("refusal does not list ten paths then \"and 2 more\":\n%s", msg)
	}
}

// TestDefaultAdvanced pins the ff-retry probe against a fixture pair of
// repos: a bare origin and a clone carrying a run branch one commit
// ahead of main. When origin/main moves past the branch tip (a
// concurrent merge landing during the checks window) the probe reports
// true — retryable; when origin/main is still an ancestor of the branch
// (at or behind its tip) it reports false — the ff-push rejection had
// another cause and a retry can't fix it.
func TestDefaultAdvanced(t *testing.T) {
	gittest.SetupEnv(t)

	origin := gittest.InitBare(t)
	seed := t.TempDir()
	gittest.InitAt(t, seed)
	gittest.WriteAndCommit(t, seed, "README.md", "seed\n", "seed")
	gittest.Run(t, seed, "remote", "add", "origin", origin)
	gittest.Run(t, seed, "push", "origin", "main")

	// Clone and put the run branch one commit ahead of main.
	clone := t.TempDir()
	gittest.Run(t, "", "clone", "-b", "main", origin, clone)
	branch := "moe/run"
	gittest.Run(t, clone, "checkout", "-b", branch)
	gittest.WriteAndCommit(t, clone, "feature.txt", "hello\n", "add feature")

	// origin/main is still the seed (an ancestor of the branch) → not
	// advanced.
	if advanced, err := (RemoteGit{}).DefaultAdvanced(clone, branch, "main"); err != nil || advanced {
		t.Fatalf("DefaultAdvanced with origin at seed: got (%v, %v), want (false, nil)", advanced, err)
	}

	// A concurrent worker advances origin/main past the branch's base.
	work := t.TempDir()
	gittest.Run(t, "", "clone", "-b", "main", origin, work)
	gittest.WriteAndCommit(t, work, "other.txt", "other\n", "divergent")
	gittest.Run(t, work, "push", "origin", "main")

	// Now origin/main carries a commit the branch doesn't → advanced.
	if advanced, err := (RemoteGit{}).DefaultAdvanced(clone, branch, "main"); err != nil || !advanced {
		t.Fatalf("DefaultAdvanced after origin advanced: got (%v, %v), want (true, nil)", advanced, err)
	}
}

// TestTrailerValueAnchorsAndScopesRun is the branch-deleting site's
// regression: TrailerValue must return only the value scoped to the
// exact (project, run) asked for, never a prefix-extending sibling's
// (`auth` vs `auth-2`), a same-slug run in another project's, or one a
// commit merely quotes in its body. reconcileOnePushedRun reads MoE-PR
// and MoE-Merged through here; a wrong read flips a still-open run to
// merged and deletes its remote branch.
func TestTrailerValueAnchorsAndScopesRun(t *testing.T) {
	gittest.SetupEnv(t)
	root := gittest.Init(t)
	commit := func(subject, body string) {
		gittest.Run(t, root, "commit", "--allow-empty", "-m", subject+"\n\n"+body)
	}
	// Prefix-extending sibling in the same project: auth vs auth-2.
	commit("push: auth", "MoE-Run: auth\nMoE-Project: alpha\nMoE-PR: https://example.com/pr/auth")
	commit("push: auth-2", "MoE-Run: auth-2\nMoE-Project: alpha\nMoE-PR: https://example.com/pr/auth-2")
	// Same slug in a different project.
	commit("push: auth (beta)", "MoE-Run: auth\nMoE-Project: beta\nMoE-PR: https://example.com/pr/beta-auth")
	// A commit for another run that merely quotes auth's trailer at line
	// start further down its body — the grep matches, the exact re-check
	// rejects it (first MoE-Run is `noise`, not `auth`).
	commit("push: noise quotes auth", "MoE-Run: noise\nMoE-Project: alpha\nMoE-PR: https://example.com/pr/noise\nMoE-Run: auth")

	cases := []struct {
		project, run, want string
	}{
		{"alpha", "auth", "https://example.com/pr/auth"},
		{"alpha", "auth-2", "https://example.com/pr/auth-2"},
		{"beta", "auth", "https://example.com/pr/beta-auth"},
		{"alpha", "ghost", ""}, // no such run
	}
	for _, tc := range cases {
		if got := TrailerValue(root, tc.project, tc.run, "MoE-PR"); got != tc.want {
			t.Errorf("TrailerValue(%s, %s) = %q, want %q", tc.project, tc.run, got, tc.want)
		}
	}
}

// TestCheckBranchHasCommits exercises the guard's four outcomes. The
// load-bearing one is unresolvable-base: AheadOf returns an error, the
// guard steps aside (nil), and the push proceeds — the fix for the
// wrong "no commits ahead" refusal in detached-submodule sandboxes.
func TestCheckBranchHasCommits(t *testing.T) {
	t.Run("missing branch is an error", func(t *testing.T) {
		dir := gittest.Init(t)
		gittest.Commit(t, dir, "base")

		err := CheckBranchHasCommits(dir, "feat", "main", "moe sdlc build p/r")
		if err == nil {
			t.Fatal("got nil, want error for a branch that doesn't exist")
		}
		if want := "re-run `moe sdlc build p/r` and ask the agent to commit"; !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q lacks %q", err, want)
		}
		err = CheckBranchHasCommits(dir, "feat", "main", "")
		if err == nil || strings.Contains(err.Error(), "re-run") || !strings.Contains(err.Error(), "commit to it manually") {
			t.Fatalf("empty rerun: got %v, want only the manual clause", err)
		}
	})

	t.Run("zero commits ahead of a resolvable base is an error", func(t *testing.T) {
		dir := gittest.Init(t)
		gittest.Commit(t, dir, "base")
		gittest.Run(t, dir, "checkout", "-b", "feat")
		// feat points at the same commit as main: nothing ahead.

		if err := CheckBranchHasCommits(dir, "feat", "main", "moe sdlc build p/r"); err == nil {
			t.Fatal("got nil, want error for zero commits ahead")
		}
	})

	t.Run("commits ahead of a resolvable base is allowed", func(t *testing.T) {
		dir := gittest.Init(t)
		gittest.Commit(t, dir, "base")
		gittest.Run(t, dir, "checkout", "-b", "feat")
		gittest.Commit(t, dir, "work")

		if err := CheckBranchHasCommits(dir, "feat", "main", "moe sdlc build p/r"); err != nil {
			t.Fatalf("got %v, want nil for a branch with commits ahead", err)
		}
	})

	t.Run("unresolvable base skips the guard", func(t *testing.T) {
		dir := gittest.Init(t)
		gittest.Commit(t, dir, "base")
		gittest.Run(t, dir, "checkout", "-b", "feat")
		gittest.Commit(t, dir, "work")

		// The branch exists and has real commits, but the base ref
		// doesn't resolve (the detached-submodule sandbox has no local
		// `main`). AheadOf errors, so the guard must step aside.
		if err := CheckBranchHasCommits(dir, "feat", "does-not-exist", "moe sdlc build p/r"); err != nil {
			t.Fatalf("got %v, want nil skip when base is unresolvable", err)
		}
	})
}

// TestEnsureOriginClearsSandboxConfigLock: the agent sandbox leaves a
// 0-byte `.git/config.lock` in the clone (it is the bind-mount target
// for the sandbox's config mask), and git reads it as a live lock.
// EnsureOrigin is push's first config write, so it clears the leftover
// before `remote set-url` — and only the empty, writer-less kind.
func TestEnsureOriginClearsSandboxConfigLock(t *testing.T) {
	gittest.SetupEnv(t)

	t.Run("empty lock is removed and set-url proceeds", func(t *testing.T) {
		clone := gittest.Init(t)
		gittest.Commit(t, clone, "base")
		gittest.Run(t, clone, "remote", "add", "origin", "/old/path")
		lock := filepath.Join(clone, ".git", "config.lock")
		if err := os.WriteFile(lock, nil, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := EnsureOrigin(clone, "https://example.invalid/owner/repo.git"); err != nil {
			t.Fatalf("EnsureOrigin: %v", err)
		}
		if _, err := os.Stat(lock); !os.IsNotExist(err) {
			t.Fatalf("stale config.lock should be gone, stat err=%v", err)
		}
		if got := strings.TrimSpace(gittest.Output(t, clone, "remote", "get-url", "origin")); got != "https://example.invalid/owner/repo.git" {
			t.Fatalf("origin = %q", got)
		}
	})

	t.Run("a lock with content is somebody's write and stays", func(t *testing.T) {
		clone := gittest.Init(t)
		gittest.Commit(t, clone, "base")
		gittest.Run(t, clone, "remote", "add", "origin", "/old/path")
		lock := filepath.Join(clone, ".git", "config.lock")
		if err := os.WriteFile(lock, []byte("[core]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := EnsureOrigin(clone, "https://example.invalid/owner/repo.git")
		if err == nil {
			t.Fatal("expected set-url to fail on a live lock")
		}
		if !strings.Contains(err.Error(), "File exists") {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, statErr := os.Stat(lock); statErr != nil {
			t.Fatalf("non-empty lock must be left alone: %v", statErr)
		}
	})
}
