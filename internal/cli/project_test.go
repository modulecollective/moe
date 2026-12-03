package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
)

// writeProjectMetadata lays a populated project.json at projects/<id>/
// without going through project.Register (which needs a real remote).
// `seedProject` in idea_test.go writes a minimal `{"id":"..."}` shape
// that's enough for the registered-project gate but doesn't carry the
// columns `moe project list` prints — this helper covers that gap.
func writeProjectMetadata(t *testing.T, root string, md *project.Metadata) {
	t.Helper()
	dir := filepath.Join(root, "projects", md.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "project.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestProjectAddRemotePaths(t *testing.T) {
	root := newMoeHome(t)
	t.Chdir(root)
	gittest.Commit(t, root, "Initialize bureaucracy")
	gittest.Run(t, root, "config", "--global", "protocol.file.allow", "always")

	origin := filepath.Join(filepath.Dir(root), "tele.git")
	upstream := t.TempDir()
	gittest.Run(t, root, "init", "--bare", "-b", "main", origin)
	gittest.Run(t, root, "clone", origin, upstream)
	seed := gittest.Commit(t, upstream, "Seed registered main")
	gittest.Run(t, upstream, "push", "origin", "main")
	gittest.Run(t, root, "clone", "--bare", origin, "dot.git")
	gittest.Run(t, root, "clone", "--bare", origin, "bare.git")
	journal := gittest.HeadSHA(t, root)
	configPath := filepath.Join(root, ".git", "config")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, remote := range []string{"../tele.git", "./dot.git", "bare.git"} {
		t.Run(remote, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Run([]string{"project", "add", remote}, &stdout, &stderr)
			t.Logf("moe project add %s exit %d\n%s%s", remote, code, &stdout, &stderr)
			if code != 1 || !strings.Contains(stderr.String(), "relative local repository path "+strconv.Quote(remote)) ||
				!strings.Contains(stderr.String(), "Use an absolute local path or Git remote URL") {
				t.Fatal("expected an actionable relative path refusal")
			}
			if gittest.HeadSHA(t, root) != journal ||
				gittest.Output(t, root, "ls-files", "--stage", "--", ".gitmodules", "projects") != "" {
				t.Fatal("refusal wrote a commit or added project paths to the index")
			}
			for _, path := range []string{".gitmodules", "projects", ".git/modules"} {
				if _, err := os.Stat(filepath.Join(root, path)); !os.IsNotExist(err) {
					t.Fatalf("registration left %s on disk, stat: %v", path, err)
				}
			}
			if after, err := os.ReadFile(configPath); err != nil || !bytes.Equal(after, config) {
				t.Fatalf("registration changed the local Git config, read: %v", err)
			}
		})
	}

	for id, remote := range map[string]string{
		"tele":  origin,
		"ssh":   "git@example.invalid:owner/ssh.git",
		"https": "https://example.invalid/owner/https.git",
	} {
		t.Run(id, func(t *testing.T) {
			if remote != origin {
				addInsteadOfRewrite(t, remote, origin)
			}
			var stdout, stderr bytes.Buffer
			code := Run([]string{"project", "add", remote}, &stdout, &stderr)
			t.Logf("moe project add %s exit %d\n%s%s", remote, code, &stdout, &stderr)
			if code != 0 || gittest.Output(t, root, "log", "-1", "--format=%s") != "Register project "+id {
				t.Fatal("expected a registration commit")
			}
			pj, err := project.Load(root, id)
			if err != nil || pj.Remote != remote || pj.DefaultBranch != "main" {
				t.Fatalf("expected the supplied remote and discovered main, got %+v (%v)", pj, err)
			}
			if url := gittest.Output(t, root, "config", "-f", ".gitmodules", "--get", "submodule."+pj.Submodule+".url"); url != remote {
				t.Fatalf("submodule URL = %q, want %q", url, remote)
			}
			wantEntry := "160000 commit " + seed + "\t" + pj.Submodule
			if got := gittest.Output(t, root, "ls-tree", "HEAD", pj.Submodule); got != wantEntry {
				t.Fatalf("gitlink = %q, want %q", got, wantEntry)
			}
		})
	}
}

func TestProjectRegistered(t *testing.T) {
	cmd, ok := commands["project"]
	if !ok {
		t.Fatal(`expected top-level command "project" to be registered`)
	}
	var out, errb bytes.Buffer
	if code := cmd.Run(nil, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	for _, want := range []string{"add", "list", "remove"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("project usage missing subcommand %q: %q", want, out.String())
		}
	}
}

func TestProjectListEmpty(t *testing.T) {
	newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"project", "list"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "(no projects registered)") {
		t.Fatalf("expected empty marker, got: %q", out.String())
	}
}

func TestProjectListPrintsRows(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	writeProjectMetadata(t, root, &project.Metadata{
		ID:            "beta",
		Submodule:     "projects/beta/src",
		Remote:        "https://example.com/beta.git",
		DefaultBranch: "main",
	})
	writeProjectMetadata(t, root, &project.Metadata{
		ID:            "alpha",
		Submodule:     "projects/alpha/src",
		Remote:        "git@example.com:org/alpha.git",
		DefaultBranch: "trunk",
	})

	var out, errb bytes.Buffer
	code := Run([]string{"project", "list"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	want := "alpha\tauto\tpr\ttrunk\tgit@example.com:org/alpha.git\n" +
		"beta\tauto\tpr\tmain\thttps://example.com/beta.git\n"
	if out.String() != want {
		t.Fatalf("output mismatch:\nwant:\n%q\ngot:\n%q", want, out.String())
	}
}

func TestProjectListWarnsAndContinues(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	writeProjectMetadata(t, root, &project.Metadata{
		ID:            "good",
		Submodule:     "projects/good/src",
		Remote:        "https://example.com/good.git",
		DefaultBranch: "main",
	})
	badDir := filepath.Join(root, "projects", "broken")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "project.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	code := Run([]string{"project", "list"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "good\tauto\tpr\tmain\thttps://example.com/good.git\n") {
		t.Fatalf("good project missing from stdout: %q", out.String())
	}
	if strings.Contains(out.String(), "broken") {
		t.Fatalf("broken project should not appear on stdout: %q", out.String())
	}
	if !strings.Contains(errb.String(), "project list: skipping broken") {
		t.Fatalf("expected skip warning on stderr, got: %q", errb.String())
	}
}

func TestProjectListRejectsArgs(t *testing.T) {
	newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"project", "list", "stray-arg"}, &out, &errb)
	if code != 2 {
		t.Fatalf("expected exit=2 on stray arg, got %d (stderr=%q)", code, errb.String())
	}
}
