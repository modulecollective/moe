package project

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
)

func TestProjectSettingsPreserveUnrelatedStaging(t *testing.T) {
	for _, tc := range []struct {
		field string
		value string
		set   func(root, id string) error
	}{
		{"mode", "paused", func(root, id string) error { return SetMode(root, id, ModePaused) }},
		{"ship", "merge", func(root, id string) error { return SetShip(root, id, ShipMerge) }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			root := seedProject(t, bareProjectJSON)
			const unrelated = "unrelated.md"
			path := filepath.Join(root, unrelated)
			if err := os.WriteFile(path, []byte("staged draft\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "add", "--", unrelated)
			stagedBlob := gittest.Output(t, root, "rev-parse", ":"+unrelated)
			const later = "later working copy\n"
			if err := os.WriteFile(path, []byte(later), 0o644); err != nil {
				t.Fatal(err)
			}

			if err := tc.set(root, "alpha"); err != nil {
				t.Fatal(err)
			}

			const projectPath = "projects/alpha/project.json"
			if got := gittest.Output(t, root, "diff", "--name-only", "HEAD^", "HEAD"); got != projectPath {
				t.Errorf("paths in setting commit = %q, want %q", got, projectPath)
			}
			var committed map[string]any
			raw := gittest.Output(t, root, "show", "HEAD:"+projectPath)
			if err := json.Unmarshal([]byte(raw), &committed); err != nil {
				t.Fatal(err)
			}
			if got := committed[tc.field]; got != tc.value {
				t.Errorf("committed %s = %v, want %q", tc.field, got, tc.value)
			}

			if got := gittest.Output(t, root, "diff", "--cached", "--name-only"); got != unrelated {
				t.Errorf("staged paths = %q, want %q", got, unrelated)
			}
			if got := gittest.Output(t, root, "rev-parse", ":"+unrelated); got != stagedBlob {
				t.Errorf("staged blob = %q, want %q", got, stagedBlob)
			}
			worktree, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(worktree); got != later {
				t.Errorf("working copy = %q, want %q", got, later)
			}
		})
	}
}
