package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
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
