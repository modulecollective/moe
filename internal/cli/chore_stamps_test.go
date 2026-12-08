package cli

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/git/gittest"
)

func addTriggerChore(t *testing.T, root, projectID, name, trigger string) {
	t.Helper()
	rel := chore.Dir(projectID, name)
	gittest.WriteFile(t, filepath.Join(root, rel, "chore.json"), fmt.Sprintf("{\"trigger\":%q}\n", trigger))
	gittest.WriteFile(t, filepath.Join(root, rel, "prompt.md"), "# Chore\n")
	gittest.Run(t, root, "add", "--", rel)
	gittest.Run(t, root, "commit", "-m", "Define "+name)
}

// commitIgnoredChoreGitlink records a submodule at its first commit and
// returns the parent commit and the submodule's next commit.
func commitIgnoredChoreGitlink(t *testing.T, dir string) (base, nextPointer string) {
	t.Helper()
	lib := t.TempDir()
	gittest.Run(t, lib, "init", "-b", "main")
	first := gittest.WriteAndCommit(t, lib, "lib.txt", "first\n", "First library commit")
	nextPointer = gittest.WriteAndCommit(t, lib, "lib.txt", "second\n", "Second library commit")

	gittest.Run(t, dir, "update-index", "--add", "--cacheinfo", "160000", first, "deps/lib")
	modules := fmt.Sprintf("[submodule \"deps/lib\"]\n\tpath = deps/lib\n\turl = %s\n\tignore = all\n", lib)
	base = gittest.WriteAndCommit(t, dir, ".gitmodules", modules, "Add ignored library submodule")
	return base, nextPointer
}

func TestPushMergeStampsLiteralChorePaths(t *testing.T) {
	f := newPushFixture(t)
	for _, definition := range []struct{ name, path string }{
		{"gitlink", "deps/lib"},
		{"newline", "line\nbreak.txt"},
		{"padded", " padded.txt "},
		{"trimmed", "padded.txt"},
		{"unicode", "résumé.txt"},
	} {
		addTriggerChore(t, f.root, f.projectID, definition.name, definition.path)
	}

	writer := t.TempDir()
	gittest.Run(t, "", "clone", f.origin, writer)
	_, nextPointer := commitIgnoredChoreGitlink(t, writer)
	gittest.Run(t, writer, "push", "origin", "main")
	gittest.Run(t, f.clonePath, "fetch", f.origin, "main")
	gittest.Run(t, f.clonePath, "rebase", "FETCH_HEAD")
	gittest.Run(t, f.clonePath, "config", "core.quotePath", "true")
	gittest.Run(t, f.clonePath, "update-index", "--cacheinfo", "160000", nextPointer, "deps/lib")
	paths := []string{"résumé.txt", " padded.txt ", "line\nbreak.txt"}
	for _, path := range paths {
		gittest.WriteFile(t, filepath.Join(f.clonePath, path), "changed\n")
	}
	gittest.Run(t, f.clonePath, append([]string{"add", "--"}, paths...)...)
	gittest.Run(t, f.clonePath, "commit", "-m", "Change literal paths and the library pointer")
	tip := gittest.HeadSHA(t, f.clonePath)

	stdout, stderr, code := f.runInRoot("sdlc", "push", "--merge", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if got := f.originHead(); got != tip {
		t.Fatalf("origin/main = %s, want %s", got, tip)
	}
	touches := gittest.Output(t, f.root, "log", "-1", "--grep=^MoE-Merged: "+tip+"$",
		"--format=%(trailers:key=MoE-Chore-Touched,valueonly)")
	got := strings.Split(touches, "\n")
	want := []string{f.projectID + "/gitlink", f.projectID + "/newline", f.projectID + "/padded", f.projectID + "/unicode"}
	if !slices.Equal(got, want) {
		t.Fatalf("chore touches = %q, want %q", got, want)
	}
	t.Logf("merge record for %s has chore touches %q", tip, got)
}
