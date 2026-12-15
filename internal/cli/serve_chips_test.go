package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// The serve-side chip tests run against a hand-written WorkflowUI stub
// (internal/serve can't import internal/cli — the dependency runs the
// other way), and the cli-side tests assert lookupServeWorkflowUI's
// return value without rendering. Neither composes the two, so a
// workflow could compose its stage set correctly and still not render
// the advance mark. These tests wire the real lookup into a real
// serve server and read the rendered run page — the seam the operator
// actually clicks.
func TestServeRunPageChipsComposeWithRealLookup(t *testing.T) {
	cases := []struct {
		workflow  string
		nextStage string
		wantChips bool
	}{
		{workflow: "sdlc", nextStage: "design", wantChips: true},
		// Undeclared workflows stay read-only: no serve declaration, so
		// no mark regardless of their CLI dispatcher.
		{workflow: "idea", nextStage: "idea", wantChips: false},
		{workflow: "pulse", nextStage: "pulse", wantChips: false},
	}
	for _, tc := range cases {
		t.Run(tc.workflow, func(t *testing.T) {
			root := t.TempDir()
			gittest.InitAt(t, root)
			seedServeRun(t, root, "alpha", "r1", tc.workflow)
			gittest.Commit(t, root, "seed run")
			// The mark only renders on a stage with a committed work turn
			// — stageProgress wants a marker *and* a turn.
			trailerstest.CommitWorkTurnAt(t, root, "alpha", "r1", tc.workflow, tc.nextStage,
				time.Now().Add(-time.Hour))
			now := time.Now().UTC()
			srv, err := serve.New(serve.Options{
				Addr:       "127.0.0.1:0",
				Root:       root,
				Logger:     io.Discard,
				Dynamic:    true,
				WorkflowUI: lookupServeWorkflowUI,
				GatherRunRow: func(p, slug string) (dash.Row, bool, error) {
					return dash.Row{Project: p, Run: slug,
						Note:   tc.workflow + ":" + tc.nextStage,
						Stage:  tc.nextStage,
						Bucket: dash.BucketActiveRuns, When: now}, true, nil
				},
			})
			if err != nil {
				t.Fatalf("serve.New: %v", err)
			}
			rr := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/r1", nil))
			if rr.Code != 200 {
				t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
			}
			body := rr.Body.String()
			chip := `action="/run/alpha/r1/advance"`
			if got := strings.Contains(body, chip); got != tc.wantChips {
				t.Errorf("%s run page: chip %q present=%v, want %v\n%s",
					tc.workflow, chip, got, tc.wantChips, body)
			}
			// The spawn chips are gone from every workflow, declared or not.
			for _, banned := range []string{`/run/alpha/r1/ship`, `/run/alpha/r1/chain`} {
				if strings.Contains(body, banned) {
					t.Errorf("%s run page still offers %q\n%s", tc.workflow, banned, body)
				}
			}
		})
	}
}

func seedServeRun(t *testing.T, root, projectID, runID, workflow string) {
	t.Helper()
	dir := filepath.Join(root, "projects", projectID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "project.json"),
		[]byte(`{"id":"`+projectID+`","remote":"git@example.com:acme/`+projectID+`.git"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	md := &run.Metadata{
		ID: runID, Project: projectID, Status: run.StatusInProgress,
		Workflow: workflow, Created: "2026-04-01",
		Documents: map[string]*run.Document{},
	}
	writeRunJSON(t, root, md)
}

// TestParkedRunRowResolvesToFirstStage pins the fact the whole parked
// flow leans on: a run a ride just promoted — no agent has touched it,
// no stage document exists — resolves through the real gatherRunRow to
// its workflow's first stage. That Stage is what the kick and the run
// page both key off, so a parked run resolving to "" would strand it.
//
// The rendering half is covered above against a stubbed row; this is the
// one assertion that runs the real gatherer.
func TestParkedRunRowResolvesToFirstStage(t *testing.T) {
	root := t.TempDir()
	gittest.InitAt(t, root)
	seedServeRun(t, root, "alpha", "seed-run", "sdlc")
	gittest.Commit(t, root, "seed project")

	// Park a run exactly the way a ride's promote does.
	if _, err := runopen.Open(root, "alpha", run.Options{
		ID: "parked-one", Workflow: "sdlc", Agent: "claude",
	}); err != nil {
		t.Fatalf("runopen.Open: %v", err)
	}

	row, ok, err := gatherRunRow(root, "alpha", "parked-one", time.Now().UTC())
	if err != nil {
		t.Fatalf("gatherRunRow: %v", err)
	}
	if !ok {
		t.Fatal("parked run not found by the real dash lookup")
	}
	if row.Stage != "design" {
		t.Errorf("parked sdlc run Stage = %q, want %q — the kick and the run page both key off this",
			row.Stage, "design")
	}
}

// TestServeOptionsCheckStageGateWiring pins the wiring, not the gates:
// the callback serveOptions hands serve must reach the run's own
// workflow registry, so a stage with no registered gate passes and the
// sdlc build gate reads the run's actual canvases. Without this, the chip
// and the route would both consult a callback nobody proved was
// connected to anything.
func TestServeOptionsCheckStageGateWiring(t *testing.T) {
	root := t.TempDir()
	seedServeRun(t, root, "alpha", "r1", "sdlc")
	md, err := run.Load(root, "alpha", "r1")
	if err != nil {
		t.Fatal(err)
	}
	gate := serveOptions(root, io.Discard, io.Discard).CheckStageGate
	if gate == nil {
		t.Fatal("serveOptions must wire CheckStageGate; a nil callback silently skips the check")
	}

	// Design requires a ready gate, including for old gate-less canvases.
	if ok, err := gate(md, "design"); err != nil || ok {
		t.Errorf("missing design gate = (%v, %v), want (false, nil)", ok, err)
	}
	writeReadyDesign(t, root, md)
	if ok, err := gate(md, "design"); err != nil || !ok {
		t.Errorf("ready design gate = (%v, %v), want (true, nil)", ok, err)
	}

	fence := "```"
	blocked := `# Test

## Gate

` + fence + `json
{"status":"blocked"}
` + fence + `

## What was verified

ran the suite; two cases still fail

## What wasn't verified

the failing cases
`
	// build's gate is derived from its files: a blocked test.md parks it
	// even with code.md stamped, through the same seam the web chip uses.
	writeBuildCanvas(t, root, md, "code.md", stampedBuildCanvas)
	writeBuildCanvas(t, root, md, "test.md", blocked)
	if ok, err := gate(md, "build"); err != nil || ok {
		t.Errorf("blocked build gate = (%v, %v), want (false, nil)", ok, err)
	}

	writeBuildCanvas(t, root, md, "test.md",
		strings.Replace(blocked, `{"status":"blocked"}`, `{"status":"ready"}`, 1))
	if ok, err := gate(md, "build"); err != nil || !ok {
		t.Errorf("ready build gate = (%v, %v), want (true, nil)", ok, err)
	}
}

func TestServeBuildAdvanceUsesBothCanvases(t *testing.T) {
	root := newMoeHome(t)
	trailerstest.SeedRun(t, root, "tele", "fix-it", sdlcWorkflow, run.StatusInProgress)
	md := stageMetadata("tele", "fix-it", sdlcWorkflow)
	writeReadyDesign(t, root, md)
	gittest.Run(t, root, "add", "--", run.ContentPath(md.Project, md.ID, "design"))
	gittest.Run(t, root, "commit", "-m", "seed design canvas")
	t0 := time.Now().Add(-time.Hour)
	trailerstest.CommitWorkTurnAt(t, root, md.Project, md.ID, sdlcWorkflow, "design", t0)
	writeStampedBuild(t, root, md)
	writeBuildCanvas(t, root, md, "test.md", strings.Replace(stampedBuildCanvas, `"ready"`, `"blocked"`, 1))
	buildDir := run.ContentDir(md.Project, md.ID, "build")
	gittest.Run(t, root, "add", "--", buildDir)
	gittest.Run(t, root, "commit", "-m", "seed build canvases")
	trailerstest.CommitWorkTurnAt(t, root, md.Project, md.ID, sdlcWorkflow, "build", t0.Add(time.Minute))

	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	advance := func(t *testing.T, wantStatus int, wantBody string) {
		t.Helper()
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, httptest.NewRequest("POST", "/run/tele/fix-it/advance", nil))
		if rr.Code != wantStatus || !strings.Contains(rr.Body.String(), wantBody) {
			t.Fatalf("POST advance: got %d %q, want %d containing %q", rr.Code, rr.Body.String(), wantStatus, wantBody)
		}
		sha, _, err := run.LatestAdvanceSHA(root, md.Project, md.ID, "build")
		if err != nil || (sha != "") != (wantStatus == http.StatusSeeOther) {
			t.Fatalf("build advance after %d = %q, %v", wantStatus, sha, err)
		}
		t.Logf("POST advance returned %d %s; build marker present=%t", rr.Code, strings.TrimSpace(rr.Body.String()), sha != "")
	}
	advance(t, http.StatusConflict, "stage build gate not satisfied")

	t.Run("invalid canvas path", func(t *testing.T) {
		path := filepath.Join(root, run.ContentPath(md.Project, md.ID, "build"))
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
		})
		advance(t, http.StatusInternalServerError, "content.md is a directory")
	})
	writeStampedBuild(t, root, md)
	gittest.Run(t, root, "add", "--", buildDir)
	gittest.Run(t, root, "commit", "-m", "finish verification")
	t.Run("owned", func(t *testing.T) {
		h, err := runowner.Acquire(root, md.Project, md.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		advance(t, http.StatusConflict, "owned by another moe invocation")
	})
	advance(t, http.StatusSeeOther, "")
}
