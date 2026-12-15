//go:build linux

package conversation

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/conversation/checkpoint"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/repolock"
)

func TestCheckpointRecoveryChecksWorktreeIndexBeforeReading(t *testing.T) {
	store := fixture(t)
	root := store.Root
	turn := accept(t, store, "request")
	rel := turn.Reference.Path()
	path := filepath.Join(root, rel)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	after := []byte("interrupted checkpoint bytes\n")
	head := gittest.HeadSHA(t, root)
	entry := gittest.Output(t, root, "ls-files", "-s", "--", rel) + "\n"
	pending := checkpoint.Receipt{Version: checkpoint.Version, ID: "interrupted", Before: head,
		Files: []checkpoint.File{{Path: rel, Before: before, Existed: true, Index: entry, After: after}}}
	if err := checkpoint.Begin(root, pending); err != nil {
		t.Fatal(err)
	}
	gittest.WriteFile(t, path, string(after))
	gittest.Run(t, root, "add", "--", rel)
	index := gittest.Output(t, root, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err := os.Rename(index, index+".saved"); err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(t.TempDir(), "git.trace")
	t.Setenv("GIT_TRACE", trace)
	called := false
	writer := func() error { called = true; return nil }
	stopWatch := gittest.WatchIndexFIFO(t, index)
	err = repolock.With(root, repolock.Options{Purpose: "checkpoint-recovery-test"}, writer)
	stopWatch()
	if called || !git.IsIndexSettlementError(err) || !strings.Contains(err.Error(), index) {
		t.Fatalf("checkpoint recovery called writer=%t, error=%v", called, err)
	}
	if calls, err := os.ReadFile(trace); err != nil || strings.Contains(string(calls), "built-in: git ls-files ") {
		t.Fatalf("Git read the invalid index: %v\n%s", err, calls)
	}
	for _, stopped := range []string{index + ".lock", filepath.Join(root, ".moe", "lock")} {
		if _, err := os.Lstat(stopped); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("lock left at %s: %v", stopped, err)
		}
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, after) {
		t.Fatalf("refusal changed checkpoint bytes: %q, %v", got, err)
	}
	if _, err := os.Stat(checkpoint.Path(root)); err != nil {
		t.Fatalf("receipt missing after refusal: %v", err)
	}
	if err := os.Rename(index+".saved", index); err != nil {
		t.Fatal(err)
	}
	if err := repolock.With(root, repolock.Options{Purpose: "checkpoint-recovery-retry"}, writer); err != nil || !called {
		t.Fatalf("checkpoint did not recover before retry writer: %v", err)
	}
	if _, err := os.Stat(checkpoint.Path(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovered receipt remains: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("recovery did not restore checkout bytes: %q, %v", got, err)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("checkpoint recovery changed HEAD")
	}
	clean(t, store)
}
