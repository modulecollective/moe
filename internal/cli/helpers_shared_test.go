package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/session"
)

// mustBoardScan builds the one-per-sweep scan the context blocks read
// from. The blocks take it rather than a root so a sweep pays for one
// read instead of five.
func mustBoardScan(t *testing.T, root string) *boardScan {
	t.Helper()
	sc, ok := newBoardScan(root)
	if !ok {
		t.Fatalf("newBoardScan(%q) failed", root)
	}
	return sc
}

// writeDeadClaim stages the liveness record a session leaves behind when
// its process dies mid-turn: owned by a same-host pid that has exited,
// with a heartbeat old enough to have stopped vouching. Both dead
// signals are needed, so both are here. machine is who was driving — a
// walk that died, or the operator's own Ctrl-C.
//
// The pid comes from a child run to completion rather than an invented
// number — it is the only way to name a pid this host is genuinely
// finished with.
func writeDeadClaim(t *testing.T, s *session.Session, machine bool) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run throwaway child: %v", err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Skip("no hostname on this box; the same-host leg can't be staged")
	}
	body, err := json.Marshal(session.Claim{
		Branch:      s.Branch,
		Machine:     machine,
		Owner:       fmt.Sprintf("%s/%d", host, cmd.Process.Pid),
		StartedAt:   time.Now().Add(-time.Hour).UTC(),
		HeartbeatAt: time.Now().Add(-2 * session.StaleAfter).UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	path := session.ClaimPath(s.Root, s.Project, s.Run, s.Doc)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustLoad(t *testing.T, root, projectID, slug string) *run.Metadata {
	t.Helper()
	md, err := run.Load(root, projectID, slug)
	if err != nil {
		t.Fatal(err)
	}
	return md
}

// nextFixture is a scratch bureaucracy of two projects with the agent's
// stage and ship seams captured, so a sweep's ride is observable.
func nextFixture(t *testing.T) (string, *[]openSdlcStageInvocation) {
	t.Helper()
	root, stages, _ := kickFixture(t)
	seedGitHubProject(t, root, "beta")
	return root, stages
}

// dueDecisions runs one gate pass and returns the whole verdict set.
func dueDecisions(t *testing.T, g *heartbeatGate, tick time.Duration) []serve.HeartbeatDecision {
	t.Helper()
	var log bytes.Buffer
	got := g.Due(&log)
	t.Logf("gate log:\n%s", log.String())
	return got
}

// quietFixture seeds a registration older than the timestamp-based journal probes.
func quietFixture(t *testing.T) string {
	t.Helper()
	root := spawnFixture(t)
	backdateHead(t, root, time.Hour)
	return root
}

// journalCommit stamps a file-changing commit in the project's tree, so
// the tip walk has something project-scoped to find. trailers is the
// block appended verbatim — empty for an operator-authored commit, a
// MoE-Consent line for a machine one.
func journalCommit(t *testing.T, root, projectID, subject, trailers string) {
	t.Helper()
	rel := "projects/" + projectID + "/.journal-probe"
	if err := os.WriteFile(root+"/"+rel, []byte(subject+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := git.Run(root, "add", "--", rel); err != nil {
		t.Fatal(err)
	}
	msg := subject
	if trailers != "" {
		msg += "\n\n" + trailers
	}
	if err := git.Run(root, "commit", "-m", msg); err != nil {
		t.Fatal(err)
	}
}

func rideIDs(decisions []serve.HeartbeatDecision) []string {
	var ids []string
	for _, d := range decisions {
		if d.Ride {
			ids = append(ids, d.Project)
		}
	}
	return ids
}

// failCommits points root's core.hooksPath at a pre-commit hook that
// always refuses, so every later `git commit` under root fails while
// every other git operation keeps working. The returned func lifts the
// hook again, so a test can drive a failed attempt and its retry
// against one fixture.
func failCommits(t *testing.T, root string) func() {
	t.Helper()
	hooks := t.TempDir()
	hook := filepath.Join(hooks, "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Output(t, root, "config", "core.hooksPath", hooks)
	return func() {
		t.Helper()
		gittest.Output(t, root, "config", "--unset", "core.hooksPath")
	}
}

// seedRun writes a run.json (and optional canvases) straight to disk —
// run.Scan reads nothing else, and going through run.New would drag in
// the whole open pipeline for a fixture.
func seedRun(t *testing.T, root, projectID, id, workflow, status string, created time.Time, canvases map[string]string) {
	t.Helper()
	md := run.Metadata{
		ID:        id,
		Project:   projectID,
		Status:    status,
		Workflow:  workflow,
		Created:   created.Format("2006-01-02"),
		Documents: map[string]*run.Document{},
	}
	for docID, body := range canvases {
		md.Documents[docID] = &run.Document{}
		// build is directory-form: the body seeds both declared files.
		if docID == "build" {
			for _, name := range []string{"code.md", "test.md"} {
				writeFile(t, filepath.Join(root, run.ContentFilePath(projectID, id, docID, name)), body)
			}
			continue
		}
		rel := run.ContentPath(projectID, id, docID)
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(root, run.Dir(projectID, id))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(md)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
}

// dueProjects runs one gate pass and returns the subjects it would sweep:
// DocketSubject when the docket ride is due.
func dueProjects(t *testing.T, g *heartbeatGate) []string {
	t.Helper()
	return rideIDs(dueDecisions(t, g, 0))
}

func seedIdea(t *testing.T, root, projectID, slug string) {
	t.Helper()
	if _, err := run.New(root, projectID, run.Options{
		ID:       slug,
		Workflow: dash.IdeaWorkflow,
		SeedDocs: map[string]string{dash.IdeaDocID: "# " + slug + "\n"},
	}); err != nil {
		t.Fatal(err)
	}
}

// backdateHead rewrites HEAD's committer date to ago in the past, which
// is the field the durable unswept-work probes compare.
func backdateHead(t *testing.T, root string, ago time.Duration) {
	t.Helper()
	when := time.Now().Add(-ago).Format(time.RFC3339)
	gittest.RunWithEnv(t, root, []string{"GIT_COMMITTER_DATE=" + when, "GIT_AUTHOR_DATE=" + when},
		"commit", "--amend", "--no-edit", "--date="+when)
}

// commitCanvasOnSession writes and commits a canvas on the session
// branch — the turn commit a stage lands before it tries to close. It is
// what makes session.Close do real work instead of refusing with
// CanvasUnchangedError.
func commitCanvasOnSession(t *testing.T, s *session.Session, body string) {
	t.Helper()
	rel := run.ContentPath(s.Project, s.Run, s.Doc)
	writeFile(t, filepath.Join(s.WorktreePath, rel), body)
	gittest.Run(t, s.WorktreePath, "add", "--", rel)
	gittest.Run(t, s.WorktreePath, "commit", "-m", "work: update "+s.Doc)
}

// seedGitHubProject registers a project whose project.json carries the
// remote and default branch the GitHub gather reads. trailerstest's
// SeedProject writes neither, and project.Load refuses a remote-less
// project — so the gather needs its own seed.
func seedGitHubProject(t *testing.T, root, projectID string) {
	t.Helper()
	dir := filepath.Join(root, "projects", projectID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"id":"` + projectID + `","remote":"https://github.com/owner/repo.git","default_branch":"main"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "project.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "register project "+projectID)
}

// groomFixture opens parked sdlc runs in the moe project, each with a
// seeded design brief, and returns the slug → id map.
func groomFixture(t *testing.T, root string, slugs ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, s := range slugs {
		if _, err := run.New(root, "moe", run.Options{ID: s, Workflow: "sdlc", SeedDocs: map[string]string{"design": "# " + s + "\n"}}); err != nil {
			t.Fatal(err)
		}
		out[s] = s
	}
	return out
}

// machineAuthored reports whether a commit body carries either machine
// mark: what reads a commit as the machine's rather than the operator's.
func machineAuthored(body string) bool {
	return strings.Contains(body, "\nMoE-Consent:") || strings.Contains(body, "\nMoE-Spawned-By:")
}

// dueWithLog runs one whole tick and returns its decisions and its log.
func dueWithLog(t *testing.T, g *heartbeatGate) ([]serve.HeartbeatDecision, string) {
	t.Helper()
	var log bytes.Buffer
	got := g.Due(&log)
	t.Logf("gate log:\n%s", log.String())
	return got, log.String()
}

// docketRuns writes and commits a docket of the given lines, in order.
func docketRuns(t *testing.T, root string, lines ...string) {
	t.Helper()
	body := ""
	for _, l := range lines {
		body += l + "\n"
	}
	gittest.WriteAndCommit(t, root, docket.FileName, body, "docket")
}

func assertEditorModes(t *testing.T, root, rel string, checkout os.FileMode, tracked string) {
	t.Helper()
	info, err := os.Stat(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != checkout {
		t.Errorf("%s checkout mode = %04o, want %04o", rel, got, checkout)
	}
	tree := gittest.Output(t, root, "ls-tree", "HEAD", "--", rel)
	index := gittest.Output(t, root, "ls-files", "--stage", "--", rel)
	if !strings.HasPrefix(tree, tracked+" ") || !strings.HasPrefix(index, tracked+" ") {
		t.Errorf("%s tree and index entries should both have mode %s: %s %s", rel, tracked, tree, index)
	}
	if status := gittest.Output(t, root, "status", "--porcelain", "--", rel); status != "" {
		t.Errorf("%s is dirty: %s", rel, status)
	}
}

func rejectParityCommit(t *testing.T, root, subject string) {
	t.Helper()
	hooks := t.TempDir()
	t.Setenv("MOE_TEST_REJECT_COMMIT_SUBJECT", subject)
	hook := `#!/bin/sh
IFS= read -r subject < "$1"
if [ "$subject" = "$MOE_TEST_REJECT_COMMIT_SUBJECT" ]; then
  echo 'test commit rejected by hook' >&2
  exit 1
fi
`
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
}

func advanceAfterCommit(t *testing.T, root string) {
	t.Helper()
	hooks := t.TempDir()
	hook := `#!/bin/sh
set -eu
tree=$(git rev-parse HEAD^{tree})
old=$(git rev-parse HEAD)
later=$(git commit-tree "$tree" -p "$old" -m "Record intervening work")
git update-ref HEAD "$later" "$old"
`
	if err := os.WriteFile(filepath.Join(hooks, "post-commit"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
}

func assertGitFile(t *testing.T, root, object, want string) {
	t.Helper()
	if got, err := git.Output(root, "show", object); err != nil || got != want {
		t.Errorf("%s = %q, %v; want %q", object, got, err, want)
	}
}
