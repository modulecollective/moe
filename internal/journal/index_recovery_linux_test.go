//go:build linux

package journal

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
)

func TestRecoverChecksWorktreeIndexBeforePublishing(t *testing.T) {
	for _, landed := range []bool{false, true} {
		name := "unlanded"
		if landed {
			name = "landed"
		}
		t.Run(name, func(t *testing.T) {
			root := newRepo(t)
			handCommit(t, root, Change{Message: "journal update", Files: map[string][]byte{"a.md": []byte("new bytes\n")}}, landed)
			head := gittest.HeadSHA(t, root)
			index := gittest.Output(t, root, "rev-parse", "--path-format=absolute", "--git-path", "index")
			if err := os.Rename(index, index+".saved"); err != nil {
				t.Fatal(err)
			}
			trace := t.TempDir() + "/git.trace"
			t.Setenv("GIT_TRACE", trace)
			stopWatch := gittest.WatchIndexFIFO(t, index)
			err := Recover(root)
			stopWatch()
			if calls, err := os.ReadFile(trace); err != nil || strings.Contains(string(calls), "built-in: git ls-files ") {
				t.Fatalf("Git read the index during recovery: %v\n%s", err, calls)
			}
			if landed {
				if !git.IsIndexSettlementError(err) || !strings.Contains(err.Error(), index) {
					t.Fatalf("publishing with invalid index: %v", err)
				}
				if _, err := os.Stat(intentPathFor(root)); err != nil {
					t.Fatalf("intent lost on refusal: %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				requireNoIntent(t, root)
			}
			if data, err := os.ReadFile(root + "/a.md"); err != nil || string(data) != "alpha\n" {
				t.Fatalf("checkout changed before recovery: %q, %v", data, err)
			}
			if _, err := os.Lstat(index + ".lock"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a lock was created: %v", err)
			}
			if err := os.Rename(index+".saved", index); err != nil {
				t.Fatal(err)
			}
			if err := Recover(root); err != nil {
				t.Fatal(err)
			}
			requireNoIntent(t, root)
			requireClean(t, root)
			if gittest.HeadSHA(t, root) != head {
				t.Fatal("recovery changed HEAD")
			}
			if landed {
				if data, err := os.ReadFile(root + "/a.md"); err != nil || string(data) != "new bytes\n" {
					t.Fatalf("retry did not publish the journal write: %q, %v", data, err)
				}
			}
		})
	}
}
