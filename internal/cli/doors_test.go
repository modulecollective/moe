package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/trailers"
)

// assertParkedDoor checks what every creation door leaves: an in-progress
// sdlc run with a non-empty design seed, no clone directory, no session
// ref, design unsettled, and an open commit carrying each wanted trailer.
func assertParkedDoor(t *testing.T, root, projectID, slug string, wantTrailers ...string) {
	t.Helper()
	md := mustLoad(t, root, projectID, slug)
	if md.Workflow != sdlcWorkflow || md.Status != run.StatusInProgress {
		t.Fatalf("%s/%s is %s:%s, want an in-progress sdlc run", projectID, slug, md.Workflow, md.Status)
	}
	if b, err := os.ReadFile(filepath.Join(root, run.ContentPath(projectID, slug, "design"))); err != nil || strings.TrimSpace(string(b)) == "" {
		t.Fatalf("design seed = %q, %v", b, err)
	}
	if _, err := os.Lstat(sandbox.Path(root, projectID, slug)); !os.IsNotExist(err) {
		t.Fatalf("a door made a clone directory: %v", err)
	}
	if refs := gittest.Output(t, root, "for-each-ref", "--format=%(refname)", "refs/heads/session/"+projectID+"/"+slug+"/"); refs != "" {
		t.Fatalf("a door reserved a session: %s", refs)
	}
	if settled, turned := rootDesignSettled(root, md, nil); settled || turned {
		t.Fatalf("a fresh door left design settled=%v turn=%v", settled, turned)
	}
	open := gittest.Output(t, root, "log", "--diff-filter=A", "--format=%B", "--", filepath.Join(run.Dir(projectID, slug), "run.json"))
	for _, want := range append([]string{"MoE-Run: " + slug, "MoE-Project: " + projectID}, wantTrailers...) {
		if !strings.Contains(open, want+"\n") && !strings.HasSuffix(open, want) {
			t.Fatalf("open commit lacks %q:\n%s", want, open)
		}
	}
	if strings.Contains(open, "MoE-Workflow: idea") {
		t.Fatalf("a door opened an idea:\n%s", open)
	}
}

// legacyPromote writes what promoting an idea wrote before ideas became
// runs: a dated sdlc destination opened with MoE-Idea naming the idea and
// its canvas as the design seed, then the idea marked promoted in a commit
// carrying MoE-Promoted-To. Returns the destination slug.
func legacyPromote(t *testing.T, root, projectID, slug string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(root, run.ContentPath(projectID, slug, "idea")))
	if err != nil {
		t.Fatal(err)
	}
	dest := slug + "-2026-12-01"
	if _, err := run.New(root, projectID, run.Options{ID: dest, Workflow: sdlcWorkflow,
		SeedDocs: map[string]string{"design": string(body)}, Trailers: trailers.Block{Idea: slug}}); err != nil {
		t.Fatal(err)
	}
	md := mustLoad(t, root, projectID, slug)
	md.Status = run.StatusPromoted
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "--", filepath.Join(run.Dir(projectID, slug), "run.json"))
	tr := trailers.Block{Run: slug, Project: projectID, Workflow: "idea", PromotedTo: projectID + "/" + dest}
	gittest.Run(t, root, "commit", "-m", "Promote idea "+projectID+"/"+slug+"\n\n"+tr.String())
	return dest
}
