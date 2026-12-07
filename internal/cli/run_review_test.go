package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/rundiff"
)

// TestRunReviewFindsAShippedRunsDiffs: a code comment made through the CLI
// pins its head without a warning; after a merge-route push drops the
// clone, `moe run review` names the comment's diff, what build ended with
// and what shipped, each as commits in the canonical repository with its
// refs, page and files, and says the tree is gone; the shared operation
// is in the catalog as read_review.
func TestRunReviewFindsAShippedRunsDiffs(t *testing.T) {
	f := newPushFixture(t)
	base := gittest.Output(t, f.clonePath, "rev-parse", f.tipSHA+"^")
	stdout, stderr, code := f.runInRoot("input", "add", "tele/fix-it", "--at", "code:feature.txt:1", "Why hello?")
	if code != 0 || strings.Contains(stdout+stderr, "not pinned") {
		t.Fatalf("comment: exit %d\n%s%s", code, stdout, stderr)
	}
	if _, stderr, code := f.runInRoot("sdlc", "push", "tele/fix-it"); code != 0 {
		t.Fatalf("push: exit %d\n%s", code, stderr)
	}
	stdout, stderr, code = f.runInRoot("run", "review", "--project", "tele", "--run", "fix-it")
	if code != 0 {
		t.Fatalf("run review: exit %d\n%s", code, stderr)
	}
	var rec reviewRecord
	if err := json.Unmarshal([]byte(stdout), &rec); err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	if rec.Tree != nil || len(rec.Missing) != 1 || !strings.HasPrefix(rec.Missing[0], "tree:") {
		t.Fatalf("tree %+v, missing %v", rec.Tree, rec.Missing)
	}
	want := reviewRange{Repository: "projects/tele/src", Base: base, Head: f.tipSHA, Pinned: true,
		Files: []reviewFile{{Path: "feature.txt", Status: "A", Added: 1}}}
	check := func(name string, got *reviewRange, page string) {
		t.Helper()
		if got == nil || got.Repository != want.Repository || got.Base != want.Base || got.Head != want.Head ||
			!got.Pinned || got.Page != page || len(got.Files) != 1 || got.Files[0] != want.Files[0] {
			t.Fatalf("%s = %+v", name, got)
		}
	}
	check("final", rec.Final, "/run/tele/fix-it/canvas/build/diff")
	if rec.Final.HeadRef != rundiff.ReviewRef("fix-it", rundiff.FinalPin) || rec.Final.BaseRef != rundiff.ReviewRef("fix-it", rundiff.BasePin) {
		t.Fatalf("final refs = %s %s", rec.Final.BaseRef, rec.Final.HeadRef)
	}
	check("shipped", rec.Shipped, "/run/tele/fix-it/canvas/push/diff")
	if len(rec.Reviewed) != 1 || rec.Reviewed[0].Comments[0] != 1 || rec.Reviewed[0].HeadRef != rundiff.ReviewRef("fix-it", f.tipSHA) {
		t.Fatalf("reviewed = %+v", rec.Reviewed)
	}
	check("reviewed", &rec.Reviewed[0].reviewRange, "/run/tele/fix-it/canvas/build/diff?at="+f.tipSHA)

	found := false
	for _, tool := range mustCommandCatalog(f.root) {
		found = found || tool.Definition.Name == "read_review"
	}
	if !found {
		t.Fatal("read_review is not in the shared catalog")
	}
}
