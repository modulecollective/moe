package journal

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/refusal"
)

// The condition matrix of the design: each numbered test below is one row of
// "Conditions it must hold under".

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git.Output(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func newRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	gitT(t, root, "init", "-q", "-b", "main")
	gitT(t, root, "config", "user.name", "t")
	gitT(t, root, "config", "user.email", "t@example.com")
	write(t, root, "a.md", "alpha\n", 0o644)
	write(t, root, "dir/b.md", "bravo\n", 0o600)
	write(t, root, "dir/x.sh", "#!/bin/sh\n", 0o755)
	write(t, root, "other.md", "other\n", 0o644)
	gitT(t, root, "add", ".")
	gitT(t, root, "commit", "-q", "-m", "init")
	return root
}

func write(t *testing.T, root, rel, body string, perm os.FileMode) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, perm); err != nil {
		t.Fatal(err)
	}
}

// snapshot captures HEAD, the main index (with flags) and the checkout bytes
// and modes, so "nothing changed" is one comparison.
func snapshot(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(gitT(t, root, "rev-parse", "HEAD"))
	b.WriteString(gitT(t, root, "ls-files", "-s", "-v"))
	filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		// .moe/ is moe's private state: the intent's directory may remain.
		if rel == ".git" || rel == ".moe" {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		b.WriteString(rel + " " + info.Mode().String())
		if info.Mode().IsRegular() {
			body, _ := os.ReadFile(p)
			b.WriteString(" " + string(body))
		}
		b.WriteString("\n")
		return nil
	})
	return b.String()
}

func requireRefusal(t *testing.T, err error) {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) {
		t.Fatalf("want *Refusal, got %v", err)
	}
}

func requireNoIntent(t *testing.T, root string) {
	t.Helper()
	if _, err := os.Lstat(intentPathFor(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("intent left behind: %v", err)
	}
}

func requireClean(t *testing.T, root string) {
	t.Helper()
	if out := gitT(t, root, "status", "--porcelain"); out != "" {
		t.Fatalf("status not clean:\n%s", out)
	}
	if out := gitT(t, root, "diff-files", "--name-only"); out != "" {
		t.Fatalf("diff-files not clean:\n%s", out)
	}
}

func TestCommitReplaceAndNoOp(t *testing.T) {
	root := newRepo(t)
	res, err := Commit(root, Change{Message: "edit\n\nMoE-Run: r", Files: map[string][]byte{"a.md": []byte("alpha2\n"), "new/c.md": []byte("c\n")}})
	if err != nil || !res.Changed || res.Commit != strings.TrimSpace(gitT(t, root, "rev-parse", "HEAD")) {
		t.Fatalf("Commit = %+v, %v", res, err)
	}
	requireClean(t, root)
	requireNoIntent(t, root)
	if got := gitT(t, root, "show", "-s", "--format=%B", "HEAD"); got != "edit\n\nMoE-Run: r\n\n" {
		t.Fatalf("message %q", got)
	}
	before := snapshot(t, root)
	res, err = Commit(root, Change{Message: "again", Files: map[string][]byte{"a.md": []byte("alpha2\n")}})
	if err != nil || res.Changed || res.Commit != "" {
		t.Fatalf("no-op Commit = %+v, %v", res, err)
	}
	if snapshot(t, root) != before {
		t.Fatal("no-op changed state")
	}
	body, exists, err := Read(root, "new/c.md")
	if err != nil || !exists || string(body) != "c\n" {
		t.Fatalf("Read = %q %v %v", body, exists, err)
	}
	if _, exists, err := Read(root, "absent.md"); err != nil || exists {
		t.Fatalf("Read absent = %v %v", exists, err)
	}
}

// A message line that starts with "#" is content (a close reason such as
// "#412 merged"), and the landed commit must still be recognised.
func TestCommitMessageHashLineIsContent(t *testing.T) {
	root := newRepo(t)
	gitT(t, root, "config", "commit.cleanup", "strip")
	msg := "Close idea p/r\n\n#412 merged  \n\n\nMoE-Run: r\n"
	res, err := Commit(root, Change{Message: msg, Files: map[string][]byte{"a.md": []byte("alpha2\n")}})
	if err != nil || !res.Changed {
		t.Fatalf("Commit = %+v, %v", res, err)
	}
	requireClean(t, root)
	requireNoIntent(t, root)
	if got := gitT(t, root, "show", "-s", "--format=%B", "HEAD"); got != "Close idea p/r\n\n#412 merged\n\nMoE-Run: r\n\n" {
		t.Fatalf("message %q", got)
	}
}

func TestDeletePrunesEmptiedDirectories(t *testing.T) {
	root := newRepo(t)
	write(t, root, "deep/one/f.md", "f\n", 0o644)
	write(t, root, "deep/keep.md", "k\n", 0o644)
	gitT(t, root, "add", ".")
	gitT(t, root, "commit", "-q", "-m", "deep")
	if _, err := Commit(root, Change{Message: "rm", Files: map[string][]byte{"deep/one/f.md": nil}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "deep/one")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("emptied dir kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "deep/keep.md")); err != nil {
		t.Fatal(err)
	}
	requireClean(t, root)
}

// Condition 1.
func TestCondition1RejectedCommitChangesNothing(t *testing.T) {
	root := newRepo(t)
	hooks := t.TempDir()
	write(t, hooks, "pre-commit", "#!/bin/sh\nexit 1\n", 0o755)
	gitT(t, root, "config", "core.hooksPath", hooks)
	before := snapshot(t, root)
	_, err := Commit(root, Change{Message: "m", Files: map[string][]byte{"a.md": []byte("x\n"), "dir/b.md": nil, "n.md": []byte("n\n")}, Moves: map[string]string{"moved/x.sh": "dir/x.sh"}})
	if err == nil || errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("want plain failure, got %v", err)
	}
	if snapshot(t, root) != before {
		t.Fatal("rejected commit changed state")
	}
	requireNoIntent(t, root)
}

// gitWrapper puts a git on PATH that runs the real one and then reports
// failure for `git commit`.
func gitWrapper(t *testing.T) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	write(t, bin, "git", "#!/bin/sh\n\""+real+"\" \"$@\"\nrc=$?\n[ \"$1\" = commit ] && exit 1\nexit $rc\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// Condition 2.
func TestCondition2LandedCommitReportedFailedIsCommitted(t *testing.T) {
	root := newRepo(t)
	gitWrapper(t)
	res, err := Commit(root, Change{Message: "m", Files: map[string][]byte{"a.md": []byte("x\n")}})
	if err != nil || !res.Changed {
		t.Fatalf("Commit = %+v, %v", res, err)
	}
	if head := strings.TrimSpace(gitT(t, root, "rev-parse", "HEAD")); head != res.Commit {
		t.Fatalf("commit %s, HEAD %s", res.Commit, head)
	}
	requireClean(t, root)
	requireNoIntent(t, root)
}

// handCommit lands c's tree as a child of HEAD the way step 6 would, and
// returns the intent step 5 would have written. advance=false stops short of
// moving HEAD (a death between steps 5 and 6).
func handCommit(t *testing.T, root string, c Change, advance bool) intent {
	t.Helper()
	head := strings.TrimSpace(gitT(t, root, "rev-parse", "HEAD"))
	state, err := settle(root, changePaths(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	in := intent{Version: intentVersion, Head: head}
	idx := filepath.Join(t.TempDir(), "index")
	run := func(args ...string) string {
		out, err := git.WithIndex(root, idx, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	run("read-tree", head)
	for _, p := range changePaths(c) {
		after, perm, body, err := desired(root, head, c, state, p)
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			if _, err := git.OutputInput(root, body, "hash-object", "-w", "--no-filters", "--stdin"); err != nil {
				t.Fatal(err)
			}
		}
		if after.Mode == "" {
			run("update-index", "--force-remove", "--", p)
		} else {
			run("update-index", "--add", "--cacheinfo", after.Mode+","+after.OID+","+p)
		}
		in.Paths = append(in.Paths, intentPath{Path: p, Before: state[p].entry, After: after, Perm: perm})
	}
	in.Tree = run("write-tree")
	msg, _ := git.OutputInput(root, []byte(c.Message), "stripspace")
	in.Message = digest(msg)
	if err := writeIntent(root, in); err != nil {
		t.Fatal(err)
	}
	if advance {
		commit := run("commit-tree", in.Tree, "-p", head, "-m", c.Message)
		run("update-ref", "HEAD", commit)
	}
	return in
}

// Condition 3.
func TestCondition3DeathBeforeCommitRecoversToNothing(t *testing.T) {
	root := newRepo(t)
	before := snapshot(t, root)
	handCommit(t, root, Change{Message: "m", Files: map[string][]byte{"a.md": []byte("x\n")}}, false)
	if err := Guard(root); err == nil {
		t.Fatal("Guard passed with an intent present")
	}
	if err := Recover(root); err != nil {
		t.Fatal(err)
	}
	requireNoIntent(t, root)
	if snapshot(t, root) != before {
		t.Fatal("recovery changed state")
	}
}

// Condition 4.
func TestCondition4DeathAfterCommitRecoversByPublishing(t *testing.T) {
	root := newRepo(t)
	handCommit(t, root, Change{
		Message: "m",
		Files:   map[string][]byte{"a.md": []byte("x\n"), "dir/b.md": []byte("b2\n"), "n/new.md": []byte("n\n"), "other.md": nil},
		Moves:   map[string]string{"moved/x.sh": "dir/x.sh"},
	}, true)
	// Half a publish: one path already written before the death.
	write(t, root, "a.md", "x\n", 0o644)
	if err := Recover(root); err != nil {
		t.Fatal(err)
	}
	requireNoIntent(t, root)
	requireClean(t, root)
	requireMode(t, root, "dir/b.md", 0o600)
	requireMode(t, root, "moved/x.sh", 0o755)
	if _, err := os.Lstat(filepath.Join(root, "other.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("deleted file survived recovery")
	}
}

func TestRecoveryRefusesWhenTargetChangedAfterCommit(t *testing.T) {
	root := newRepo(t)
	handCommit(t, root, Change{Message: "m", Files: map[string][]byte{"a.md": []byte("x\n")}}, true)
	write(t, root, "a.md", "operator\n", 0o644)
	requireRefusal(t, Recover(root))
	if _, err := os.Lstat(intentPathFor(root)); err != nil {
		t.Fatal("intent removed after a refused recovery")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "a.md")); string(b) != "operator\n" {
		t.Fatal("recovery overwrote the operator's bytes")
	}
}

func TestRecoveryRefusesRewrittenHistory(t *testing.T) {
	root := newRepo(t)
	handCommit(t, root, Change{Message: "m", Files: map[string][]byte{"a.md": []byte("x\n")}}, true)
	gitT(t, root, "commit", "-q", "--allow-empty", "-m", "later")
	if err := Recover(root); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("want ErrOutcomeUnknown, got %v", err)
	}
}

func TestVersion1IntentRefusedByName(t *testing.T) {
	root := newRepo(t)
	write(t, root, ".moe/conversation/effect.json", `{"Version":1,"Head":"x"}`, 0o600)
	err := Recover(root)
	if err == nil || !strings.Contains(err.Error(), intentPathFor(root)) {
		t.Fatalf("want refusal naming the file, got %v", err)
	}
	if _, err := Commit(root, Change{Message: "m", Files: map[string][]byte{"a.md": []byte("x\n")}}); err == nil {
		t.Fatal("Commit ran past an unrecovered intent")
	}
}

// Condition 5.
func TestCondition5UnsettledTargetsRefused(t *testing.T) {
	cases := map[string]struct {
		path  string
		plant func(t *testing.T, root string)
	}{
		"unstaged edit": {"a.md", func(t *testing.T, root string) { write(t, root, "a.md", "edited\n", 0o644) }},
		"staged edit": {"a.md", func(t *testing.T, root string) {
			write(t, root, "a.md", "edited\n", 0o644)
			gitT(t, root, "add", "a.md")
		}},
		"assume-unchanged": {"a.md", func(t *testing.T, root string) {
			gitT(t, root, "update-index", "--assume-unchanged", "a.md")
			write(t, root, "a.md", "edited\n", 0o644)
		}},
		"skip-worktree": {"a.md", func(t *testing.T, root string) { gitT(t, root, "update-index", "--skip-worktree", "a.md") }},
		"unmerged": {"a.md", func(t *testing.T, root string) {
			gitT(t, root, "checkout", "-q", "-b", "side")
			write(t, root, "a.md", "side\n", 0o644)
			gitT(t, root, "commit", "-qam", "side")
			gitT(t, root, "checkout", "-q", "main")
			write(t, root, "a.md", "main\n", 0o644)
			gitT(t, root, "commit", "-qam", "main")
			_ = git.Run(root, "merge", "side") // conflicts by design
		}},
		"untracked where HEAD has none": {"u.md", func(t *testing.T, root string) { write(t, root, "u.md", "edited\n", 0o644) }},
		"missing where HEAD has one":    {"a.md", func(t *testing.T, root string) { os.Remove(filepath.Join(root, "a.md")) }},
		"staged add": {"u.md", func(t *testing.T, root string) {
			write(t, root, "u.md", "edited\n", 0o644)
			gitT(t, root, "add", "u.md")
		}},
		"chmod only": {"a.md", func(t *testing.T, root string) { os.Chmod(filepath.Join(root, "a.md"), 0o755) }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			root := newRepo(t)
			tc.plant(t, root)
			before := snapshot(t, root)
			// The request equals the checkout bytes: still refused.
			body, _ := os.ReadFile(filepath.Join(root, tc.path))
			if body == nil {
				body = []byte("edited\n")
			}
			_, err := Commit(root, Change{Message: "m", Files: map[string][]byte{tc.path: body}})
			requireRefusal(t, err)
			_, _, err = Read(root, tc.path)
			requireRefusal(t, err)
			if snapshot(t, root) != before {
				t.Fatal("refusal changed state")
			}
			requireNoIntent(t, root)
		})
	}
}

// Condition 6.
func TestCondition6NonRegularTargetsRefusedWithoutBlocking(t *testing.T) {
	cases := map[string]func(t *testing.T, root string) string{
		"fifo": func(t *testing.T, root string) string {
			if err := syscall.Mkfifo(filepath.Join(root, "f.md"), 0o644); err != nil {
				t.Skip(err)
			}
			return "f.md"
		},
		"symlink": func(t *testing.T, root string) string {
			os.Symlink("a.md", filepath.Join(root, "l.md"))
			return "l.md"
		},
		"directory": func(t *testing.T, root string) string {
			os.Mkdir(filepath.Join(root, "d.md"), 0o755)
			return "d.md"
		},
		"symlinked ancestor": func(t *testing.T, root string) string {
			os.Symlink("dir", filepath.Join(root, "ln"))
			return "ln/b.md"
		},
		"committed symlink": func(t *testing.T, root string) string {
			os.Symlink("a.md", filepath.Join(root, "cl.md"))
			gitT(t, root, "add", "cl.md")
			gitT(t, root, "commit", "-qm", "link")
			return "cl.md"
		},
	}
	for name, plant := range cases {
		t.Run(name, func(t *testing.T) {
			root := newRepo(t)
			path := plant(t, root)
			before := snapshot(t, root)
			done := make(chan error, 1)
			go func() {
				_, err := Commit(root, Change{Message: "m", Files: map[string][]byte{path: []byte("x\n")}})
				done <- err
			}()
			select {
			case err := <-done:
				requireRefusal(t, err)
			case <-time.After(10 * time.Second):
				t.Fatal("Commit blocked on a non-regular target")
			}
			if snapshot(t, root) != before {
				t.Fatal("refusal changed state")
			}
		})
	}
}

// Condition 7.
func TestCondition7ConversionRefused(t *testing.T) {
	cases := map[string]func(t *testing.T, root string){
		"core.autocrlf": func(t *testing.T, root string) { gitT(t, root, "config", "core.autocrlf", "true") },
		"tracked attributes": func(t *testing.T, root string) {
			gitT(t, root, "config", "filter.up.clean", "tr a-z A-Z")
			write(t, root, ".gitattributes", "*.md filter=up\n", 0o644)
			gitT(t, root, "add", ".gitattributes")
			gitT(t, root, "commit", "-qm", "attrs")
		},
		"staged attributes": func(t *testing.T, root string) {
			gitT(t, root, "config", "filter.up.clean", "tr a-z A-Z")
			write(t, root, ".gitattributes", "*.md filter=up\n", 0o644)
			gitT(t, root, "add", ".gitattributes")
		},
		"untracked attributes": func(t *testing.T, root string) {
			gitT(t, root, "config", "filter.up.clean", "tr a-z A-Z")
			write(t, root, ".gitattributes", "*.md filter=up\n", 0o644)
		},
	}
	for name, plant := range cases {
		t.Run(name, func(t *testing.T) {
			root := newRepo(t)
			plant(t, root)
			before := snapshot(t, root)
			_, err := Commit(root, Change{Message: "m", Files: map[string][]byte{"new.md": []byte("crlf\r\nbody\r\n")}})
			requireRefusal(t, err)
			if snapshot(t, root) != before {
				t.Fatal("refusal changed state")
			}
		})
	}
}

func requireMode(t *testing.T, root, rel string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != want {
		t.Fatalf("%s mode %v, want %v", rel, info.Mode(), want)
	}
}

// Condition 8.
func TestCondition8ModesSurviveReplaceAndMove(t *testing.T) {
	root := newRepo(t)
	if err := os.Symlink("../a.md", filepath.Join(root, "dir/link")); err != nil {
		t.Fatal(err)
	}
	gitT(t, root, "add", "dir/link")
	gitT(t, root, "commit", "-qm", "link")
	_, err := Commit(root, Change{Message: "replace", Files: map[string][]byte{"dir/b.md": []byte("b2\n"), "dir/x.sh": []byte("#!/bin/sh\necho\n")}})
	if err != nil {
		t.Fatal(err)
	}
	requireMode(t, root, "dir/b.md", 0o600)
	requireMode(t, root, "dir/x.sh", 0o755)
	if got := gitT(t, root, "ls-tree", "HEAD", "dir/x.sh", "dir/b.md"); !strings.Contains(got, "100755 blob") || !strings.Contains(got, "100644 blob") {
		t.Fatalf("tree modes:\n%s", got)
	}
	_, err = Commit(root, Change{Message: "move", Moves: map[string]string{"to/b.md": "dir/b.md", "to/x.sh": "dir/x.sh", "to/link": "dir/link"}})
	if err != nil {
		t.Fatal(err)
	}
	requireMode(t, root, "to/b.md", 0o600)
	requireMode(t, root, "to/x.sh", 0o755)
	if target, err := os.Readlink(filepath.Join(root, "to/link")); err != nil || target != "../a.md" {
		t.Fatalf("symlink %q %v", target, err)
	}
	if got := gitT(t, root, "ls-tree", "HEAD", "to/"); !strings.Contains(got, "120000 blob") || !strings.Contains(got, "100755 blob") {
		t.Fatalf("tree modes:\n%s", got)
	}
	if _, err := os.Lstat(filepath.Join(root, "dir")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("emptied move source directory kept")
	}
	requireClean(t, root)
	// A new file is 0644 under the umask.
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	if _, err := Commit(root, Change{Message: "new", Files: map[string][]byte{"fresh.md": []byte("f\n")}}); err != nil {
		t.Fatal(err)
	}
	requireMode(t, root, "fresh.md", 0o600)
}

// Condition 9.
func TestCondition9UnrelatedWorkUntouched(t *testing.T) {
	root := newRepo(t)
	write(t, root, "other.md", "staged\n", 0o644)
	gitT(t, root, "add", "other.md")
	write(t, root, "other.md", "unstaged on top\n", 0o644)
	write(t, root, "dir/b.md", "unstaged\n", 0o600)
	write(t, root, "untracked.md", "u\n", 0o644)
	_, err := Commit(root, Change{Message: "m", Files: map[string][]byte{"a.md": []byte("x\n")}})
	if err != nil {
		t.Fatal(err)
	}
	if got := gitT(t, root, "show", "--name-only", "--format=", "HEAD"); got != "a.md\n" {
		t.Fatalf("commit touched %q", got)
	}
	if got := gitT(t, root, "status", "--porcelain"); got != " M dir/b.md\nMM other.md\n?? untracked.md\n" {
		t.Fatalf("status:\n%s", got)
	}
	if got := gitT(t, root, "diff", "--cached", "other.md"); !strings.Contains(got, "+staged") {
		t.Fatalf("staged work lost:\n%s", got)
	}
}

// The commit must not hash the checkout. Its alternate index is seeded from
// the main one, so git commit's index refresh finds every entry clean; an
// unseeded read-tree index makes it hash every tracked file, which took
// 12-25 s per write on the real bureaucracy. An unrelated unmerged entry in
// the main index (a paused merge) must not stop the seeding.
func TestCommitDoesNotRehashCheckout(t *testing.T) {
	root := newRepo(t)
	for i := range 20 {
		write(t, root, fmt.Sprintf("bulk/%02d.md", i), "bulk\n", 0o644)
	}
	gitT(t, root, "add", ".")
	gitT(t, root, "commit", "-q", "-m", "bulk")
	// A file modified in the same second as the index is racily clean and
	// is hashed whatever the index says, so age the checkout first.
	old := time.Now().Add(-time.Hour)
	tracked := strings.Fields(gitT(t, root, "ls-files"))
	for _, rel := range tracked {
		if err := os.Chtimes(filepath.Join(root, rel), old, old); err != nil {
			t.Fatal(err)
		}
	}
	gitT(t, root, "update-index", "-q", "--refresh")
	// Conflict stages for other.md, planted directly: a real paused merge
	// would also leave MERGE_HEAD, which this test is not about.
	blob := strings.TrimSpace(gitT(t, root, "rev-parse", "HEAD:other.md"))
	stages := "0 " + strings.Repeat("0", len(blob)) + "\tother.md\n"
	for _, n := range []string{"1", "2", "3"} {
		stages += "100644 " + blob + " " + n + "\tother.md\n"
	}
	if _, err := git.OutputInput(root, []byte(stages), "update-index", "--index-info"); err != nil {
		t.Fatal(err)
	}
	if got := gitT(t, root, "ls-files", "-u"); got == "" {
		t.Fatal("fixture has no unmerged entry")
	}

	trace := filepath.Join(t.TempDir(), "trace.json")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	if _, err := Commit(root, Change{Message: "m", Files: map[string][]byte{"a.md": []byte("x\n")}}); err != nil {
		t.Fatal(err)
	}
	if got := gitT(t, root, "show", "--name-only", "--format=", "HEAD"); got != "a.md\n" {
		t.Fatalf("commit touched %q", got)
	}

	body, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	commits := map[string]bool{}
	var scans []string
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		var ev struct {
			Event, Sid, Name, Key string
			Value                 json.RawMessage
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("trace line %q: %v", line, err)
		}
		switch {
		case ev.Event == "cmd_name" && ev.Name == "commit":
			commits[ev.Sid] = true
		case ev.Event == "data" && ev.Key == "refresh/sum_scan" && commits[ev.Sid]:
			scans = append(scans, string(ev.Value))
		}
	}
	if len(commits) != 1 || len(scans) == 0 {
		t.Fatalf("trace saw %d commit processes and refresh scans %v", len(commits), scans)
	}
	// Only entries with no stat data to keep are hashed: a.md, which this
	// commit writes, and other.md, unmerged in the main index. Unseeded, all
	// of the tracked files are.
	for _, raw := range scans {
		n, err := strconv.Unquote(raw)
		if err != nil {
			t.Fatal(err)
		}
		if n != "0" && n != "1" && n != "2" {
			t.Fatalf("git commit hashed %s of %d checkout files; want at most 2", n, len(tracked))
		}
	}
}

// pausedRepo leaves op paused on a conflict in other.md, made with the real
// command so the state is what Git writes. The side branch and main disagree
// on other.md.
func pausedRepo(t *testing.T, op []string) string {
	t.Helper()
	root := newRepo(t)
	gitT(t, root, "checkout", "-q", "-b", "side")
	write(t, root, "other.md", "side\n", 0o644)
	gitT(t, root, "commit", "-q", "-am", "side")
	gitT(t, root, "checkout", "-q", "main")
	write(t, root, "other.md", "main\n", 0o644)
	gitT(t, root, "commit", "-q", "-am", "main")
	if op[0] == "rebase" {
		gitT(t, root, "checkout", "-q", "side")
	}
	if _, err := git.Output(root, op...); err == nil {
		t.Fatalf("git %v did not stop on a conflict", op)
	}
	return root
}

// While a merge, cherry-pick, revert or rebase is paused, porcelain git
// commit would join it, so Commit refuses before writing anything and works
// again once the operation is aborted.
func TestCommitRefusedDuringPausedOperation(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		op          []string
	}{
		{"merge", "MERGE_HEAD", []string{"merge", "side"}},
		{"cherry-pick", "CHERRY_PICK_HEAD", []string{"cherry-pick", "side"}},
		{"revert", "REVERT_HEAD", []string{"revert", "--no-edit", "side"}},
		{"rebase", "rebase-merge", []string{"rebase", "main"}},
		{"rebase-apply", "rebase-apply", []string{"rebase", "--apply", "main"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := pausedRepo(t, tc.op)
			state := filepath.Join(root, ".git", tc.state)
			if _, err := os.Lstat(state); err != nil {
				t.Fatalf("fixture: %v", err)
			}
			before := snapshot(t, root)
			c := Change{Message: "m", Files: map[string][]byte{"a.md": []byte("x\n")}}
			_, err := Commit(root, c)
			requireRefusal(t, err)
			if !refusal.Is(err) {
				t.Fatalf("refusal not marked: %v", err)
			}
			var r *Refusal
			errors.As(err, &r)
			if r.Path != tc.state || !strings.Contains(r.Reason, "git "+tc.op[0]+" --continue or --abort") {
				t.Fatalf("refusal = %v", err)
			}
			if snapshot(t, root) != before {
				t.Fatal("refusal changed state")
			}
			requireNoIntent(t, root)
			if _, err := os.Lstat(state); err != nil {
				t.Fatalf("paused operation concluded: %v", err)
			}
			gitT(t, root, tc.op[0], "--abort")
			res, err := Commit(root, c)
			if err != nil || !res.Changed {
				t.Fatalf("Commit after abort = %+v, %v", res, err)
			}
			requireNoIntent(t, root)
		})
	}
}

// A change HEAD already holds is still a no-op during a pause: a replayed
// operation whose commit landed is not turned into a refusal.
func TestNoOpCommitDuringPausedMerge(t *testing.T) {
	root := pausedRepo(t, []string{"merge", "side"})
	res, err := Commit(root, Change{Message: "m", Files: map[string][]byte{"a.md": []byte("alpha\n")}})
	if err != nil || res != (result{}) {
		t.Fatalf("Commit = %+v, %v", res, err)
	}
}

// In a linked worktree the state lives under .git/worktrees/<id>/, and a
// pause there must not leak to the main checkout.
func TestCommitRefusedDuringPausedMergeInLinkedWorktree(t *testing.T) {
	main := pausedRepo(t, []string{"merge", "side"})
	gitT(t, main, "merge", "--abort")
	wt := filepath.Join(t.TempDir(), "wt")
	gitT(t, main, "worktree", "add", "-q", "-b", "wt", wt, "main")
	if _, err := git.Output(wt, "merge", "side"); err == nil {
		t.Fatal("merge did not stop on a conflict")
	}
	c := Change{Message: "m", Files: map[string][]byte{"a.md": []byte("x\n")}}
	_, err := Commit(wt, c)
	requireRefusal(t, err)
	if !refusal.Is(err) {
		t.Fatalf("refusal not marked: %v", err)
	}
	if res, err := Commit(main, c); err != nil || !res.Changed {
		t.Fatalf("main checkout Commit = %+v, %v", res, err)
	}
}
