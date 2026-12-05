package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

func installCreateFailureHook(t *testing.T, root, body string) {
	t.Helper()
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
}

// The harvester commits checked-line progress after the second writer
// fails. That commit must not accidentally record the rejected idea.
func TestHarvestFailedCreationDoesNotContaminateProgress(t *testing.T) {
	root, md := controlFixture(t)
	writeFollowups(t, root, "moe", md.ID, "- [ ] `first-fix` — First fix\n  First body.\n- [ ] `second-fix` — Second fix\n  Second body.\n")
	before := gittest.Output(t, root, "rev-parse", "HEAD")
	installCreateFailureHook(t, root, `if [ "$(head -n 1 "$1")" = "Open run moe/second-fix" ]; then
  echo reject-second >&2
  exit 1
fi
`)
	harvest := func() error {
		return repolock.With(root, repolock.Options{Purpose: "test-harvest"}, func() error {
			return harvestFollowups(root, "moe", md.ID, md.Workflow, new(bool))
		})
	}
	if err := harvest(); err == nil || !strings.Contains(err.Error(), "reject-second") {
		t.Fatalf("harvest = %v", err)
	}
	if got := readFollowups(t, root, "moe", md.ID); !strings.Contains(got, "- [x] `first-fix`") || !strings.Contains(got, "- [ ] `second-fix`") {
		t.Fatalf("partial progress = %q", got)
	}
	if _, err := run.Load(root, "moe", "first-fix"); err != nil {
		t.Fatalf("first idea lost: %v", err)
	}
	rel := run.Dir("moe", "second-fix")
	for _, args := range [][]string{{"ls-tree", "-r", "--name-only", "HEAD", "--", rel}, {"ls-files", "--stage", "--", rel}} {
		if got := gittest.Output(t, root, args...); got != "" {
			t.Fatalf("failed idea in index/progress commit: %s", got)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, rel)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed idea survived: %v", err)
	}
	if got := gittest.Output(t, root, "log", "-1", "--format=%s"); !strings.HasPrefix(got, "Harvest follow-ups for ") {
		t.Fatalf("progress commit missing: %s", got)
	}
	if got := gittest.Output(t, root, "log", "-1", "--format=%B"); !strings.Contains(got, "MoE-Kind: bookkeeping") {
		t.Fatalf("progress commit is not marked bookkeeping: %s", got)
	}
	gittest.Run(t, root, "config", "--unset", "core.hooksPath")
	if err := harvest(); err != nil {
		t.Fatalf("retry harvest: %v", err)
	}
	if got := readFollowups(t, root, "moe", md.ID); !strings.Contains(got, "- [x] `first-fix`") || !strings.Contains(got, "- [x] `second-fix`") {
		t.Fatalf("retry progress = %q", got)
	}
	for _, id := range []string{"first-fix", "second-fix"} {
		if _, err := run.Load(root, "moe", id); err != nil {
			t.Fatal(err)
		}
		log := gittest.Output(t, root, "log", before+"..HEAD", "--format=%s")
		if strings.Count(log, "Open run moe/"+id) != 1 {
			t.Fatalf("idea not opened exactly once: %s", log)
		}
	}
}

// A rejected capture commit touches nothing, so the failure is definite
// and a retry lands. Driven through runopen.Open with a seeded canvas, the
// create the web capture forms and the CLI share.
func TestCaptureCreationFailureIsDefinite(t *testing.T) {
	for _, workflow := range []string{"idea", "intent"} {
		t.Run(workflow, func(t *testing.T) {
			root, _ := controlFixture(t)
			installCreateFailureHook(t, root, "echo reject-capture >&2\nexit 1\n")
			const slug, text = "retry-me", "# Mine\n"
			open := func() error {
				_, err := runopen.Open(root, "moe", run.Options{ID: slug, Workflow: workflow, SeedDocs: map[string]string{workflow: text}})
				return err
			}
			if err := open(); err == nil || !strings.Contains(err.Error(), "reject-capture") {
				t.Fatalf("create = %v", err)
			}
			if _, err := os.Lstat(filepath.Join(root, run.Dir("moe", slug))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("failed capture survived: %v", err)
			}
			if got := gittest.Output(t, root, "ls-files", "--stage", "--", run.Dir("moe", slug)); got != "" {
				t.Fatalf("capture index survived: %s", got)
			}
			gittest.Run(t, root, "config", "--unset", "core.hooksPath")
			if err := open(); err != nil {
				t.Fatalf("retry = %v", err)
			}
			if b, err := os.ReadFile(filepath.Join(root, run.ContentPath("moe", slug, workflow))); err != nil || string(b) != text {
				t.Fatalf("retried capture = %q, %v", b, err)
			}
		})
	}
}
