package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

func TestIdeaMoveMetadata(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      os.FileMode
		indexMode string
	}{
		{"private", 0600, "100644"},
		{"executable", 0700, "100755"},
		{"separate modes", 0600, "100755"},
	} {
		for _, caller := range []string{"cli", "registered"} {
			outcomes := []string{"success", "rejected"}
			if caller == "cli" && tc.name == "private" {
				outcomes = append(outcomes, "lost reply", "ambiguous")
			}
			for _, outcome := range outcomes {
				t.Run(tc.name+"/"+caller+"/"+outcome, func(t *testing.T) {
					testMoveMetadata(t, caller, outcome, tc.mode, tc.indexMode)
				})
			}
		}
	}
}

func testMoveMetadata(t *testing.T, caller, outcome string, mode os.FileMode, tracked string) {
	t.Helper()
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	trailerstest.SeedProject(t, root, "beta")
	if _, err := runopen.Open(root, "tele", run.Options{ID: "portable", Workflow: "idea", SeedDocs: map[string]string{"idea": "# Portable\n"}}); err != nil {
		t.Fatal(err)
	}
	source := run.Dir("tele", "portable")
	destination := run.Dir("beta", "portable")
	rel := filepath.Join(source, "run.json")
	original, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	if tracked == "100755" {
		gittest.Run(t, root, "update-index", "--chmod=+x", "--", rel)
		gittest.Run(t, root, "commit", "-m", "Track executable metadata")
	}
	if mode == 0600 && tracked == "100755" {
		gittest.Run(t, root, "config", "core.filemode", "false")
	}
	if err := os.Chmod(filepath.Join(root, rel), mode); err != nil {
		t.Fatal(err)
	}
	const subject = "Move idea tele/portable to beta"
	wantCount, wantCode, diagnostic := "1", 0, ""
	switch outcome {
	case "rejected":
		wantCount, wantCode, diagnostic = "0", 1, "test commit rejected by hook"
		rejectParityCommit(t, root, subject)
	case "ambiguous":
		wantCount, wantCode, diagnostic = "2", 1, journal.ErrOutcomeUnknown.Error()
		advanceAfterCommit(t, root)
		fallthrough
	case "lost reply":
		gittest.LoseCommitAcknowledgment(t, subject)
	}
	before := gittest.HeadSHA(t, root)
	if caller == "cli" {
		var out, stderr bytes.Buffer
		code := Run([]string{"idea", "move", "tele/portable", "beta"}, &out, &stderr)
		if code != wantCode || !strings.Contains(stderr.String(), diagnostic) ||
			(code == 0 && !strings.Contains(out.String(), "moved idea tele/portable to beta/portable")) {
			t.Fatalf("CLI move: %d %s %s", code, &out, &stderr)
		}
		if count := gittest.Output(t, root, "rev-list", "--count", before+"..HEAD"); count != wantCount {
			t.Fatalf("move added %s commits, want %s", count, wantCount)
		}
	} else {
		client, generation, message := openRegisteredToolTurn(t, root, "Move tele/portable to beta.")
		a := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
			ID: "move", Kind: "idea_move", Target: "tele/portable", MessageID: message, Arguments: contextRequest(t, ideaMoveRequest{"tele", "portable", "beta"}),
		}}
		var result conversation.ActionResult
		err := client.Call(t.Context(), "action", a, &result)
		if outcome == "rejected" {
			if err == nil || !strings.Contains(err.Error(), "test commit rejected by hook") {
				t.Fatalf("registered rejection: %+v %v", result, err)
			}
		} else if err != nil || result.State != "moved" || result.Reference != "beta/portable" {
			t.Fatalf("registered move: %+v %v", result, err)
		}
	}
	location, absent := destination, source
	want := strings.Replace(string(original), `"project": "tele"`, `"project": "beta"`, 1)
	if outcome == "ambiguous" {
		// Outcome unknown: HEAD moved past the commit, so the checkout and
		// index are preserved at the source until the operator reconciles.
		assertGitFile(t, root, "HEAD:"+filepath.Join(destination, "run.json"), want)
		assertGitFile(t, root, ":"+rel, string(original))
		if body, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(body) != string(original) {
			t.Fatalf("preserved metadata: %q %v", body, err)
		}
		return
	}
	if outcome == "rejected" {
		location, absent = source, destination
		want = string(original)
	}
	rel = filepath.Join(location, "run.json")
	if body, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(body) != want {
		t.Fatalf("working metadata: %q %v, want %q", body, err, want)
	}
	assertGitFile(t, root, "HEAD:"+rel, want)
	assertGitFile(t, root, ":"+rel, want)
	assertEditorModes(t, root, rel, mode, tracked)
	if _, err := os.Lstat(filepath.Join(root, absent)); !os.IsNotExist(err) {
		t.Fatalf("unexpected directory %s: %v", absent, err)
	}
	if staged := gittest.Output(t, root, "ls-files", "--", absent); staged != "" {
		t.Fatalf("unexpected index entries: %s", staged)
	}
	if tree := gittest.Output(t, root, "ls-tree", "-r", "HEAD", "--", absent); tree != "" {
		t.Fatalf("unexpected tree entries: %s", tree)
	}
}
