package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/stylesheet"
)

func TestSurveyQuotaOnWebDashAndUI(t *testing.T) {
	root := surveyFixture(t)
	saved := time.Local
	time.Local = time.FixedZone("PST", -8*3600)
	t.Cleanup(func() { time.Local = saved })
	now := time.Now()
	e := run.QuotaRetry{Survey: true, Project: project.RootID, Token: "_cabinet/hold", NotBefore: now.Add(time.Hour), Targets: []run.QuotaTarget{{Backend: "claude", Model: "", Reason: "quota exhausted"}}}
	if err := commitSurveyRetry(root, e); err != nil {
		t.Fatal(err)
	}
	rows := []dash.Row{{Project: project.RootID, Run: "last-real", Workflow: pulseWorkflow, Bucket: dash.BucketCompletedRuns, When: now.Add(-time.Hour)}}
	opts := serveOptions(root, io.Discard)
	opts.Dynamic = true
	opts.GatherDash = func(string) ([]dash.Row, int, int, []int, error) { return rows, 2, 0, nil, nil }
	srv, err := serve.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"waiting", "due", "changed selection", "unreadable"} {
		t.Run(scenario, func(t *testing.T) {
			want := "retry after"
			switch scenario {
			case "due":
				e.NotBefore = now.Add(-time.Hour)
				if err := commitSurveyRetry(root, e); err != nil {
					t.Fatal(err)
				}
				want = "eligible for quota recheck"
			case "changed selection":
				if _, err := overrides.SetAgent(root, "codex", nil); err != nil {
					t.Fatal(err)
				}
				want = ""
			case "unreadable":
				gittest.WriteAndCommit(t, root, overrides.FileName, "bad", "malformed setting")
				want = "survey quota status unavailable"
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if rec.Code != 200 {
				t.Fatal(rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			for _, text := range []string{`id="board-status"`, "/run/_cabinet/last-real"} {
				if !strings.Contains(body, text) {
					t.Fatal("web missing", text)
				}
			}
			refresh := httptest.NewRecorder()
			srv.Handler().ServeHTTP(refresh, httptest.NewRequest(http.MethodGet, "/?live=1", nil))
			if want != "" {
				for _, render := range []string{body, refresh.Body.String()} {
					if !strings.Contains(render, want) {
						t.Fatalf("%s missing %q: %s", scenario, want, render)
					}
				}
			} else if strings.Contains(body, "retry after") || strings.Contains(refresh.Body.String(), "retry after") {
				t.Fatal("old backend still blocks new selection")
			}
			if scenario == "waiting" && !strings.Contains(body, "PST") {
				t.Fatal("missing local zone")
			}
		})
	}
	// Unreadable quota remains additional context when globally paused/stopped.
	// One record holds both overrides, so the selection is made unreadable
	// through the stylesheet instead.
	gittest.WriteAndCommit(t, root, overrides.FileName, "{\"revision\": 9, \"sweeps_paused\": true}\n", "pause")
	gittest.WriteAndCommit(t, root, stylesheet.FileName, "* {agent: nope;}", "unusable selection")
	state := readServeState(root)
	if status, quota := state.bannerCluster(now), state.quota.Summary(now); !strings.Contains(status, "new automatic sweeps paused") || !strings.Contains(quota, "unavailable") {
		t.Fatal(status, quota)
	}
}
