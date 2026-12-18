package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/stylesheet"
	"github.com/modulecollective/moe/internal/trailers"
)

func TestDocketRechecksQuotaAfterBackendOverride(t *testing.T) {
	for _, tc := range []struct {
		name string
		used float64
		exit int
	}{
		{"available", 1, 0},
		{"exhausted", 99, exitQuotaDeferred},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newTestBureaucracy(t)
			markBureaucracy(t, root)
			seedSdlcOneShotProject(t, root, "tele")
			t.Setenv("MOE_HOME", root)
			t.Setenv("MOE_FORCE_AGENT", "")
			t.Chdir(root)
			for _, id := range []string{"head", "follower"} {
				if _, err := run.New(root, "tele", parkedRunOptions(id, "# Brief\n")); err != nil {
					t.Fatal(err)
				}
			}
			const key = "tele/head"
			commitDesignTurn(t, root, "tele", "head", readyDesign, time.Now())
			docketRuns(t, root, key, "tele/follower")
			gittest.WriteAndCommit(t, root, stylesheet.FileName,
				"* {agent:claude;} sdlc.design {model-claude:design-c;model-codex:design-x;} sdlc.build {model-claude:build-c;model-codex:root-x;}",
				"set separate design and build selections")
			gittest.WriteAndCommit(t, root, filepath.Join(project.Dir("tele"), stylesheet.FileName),
				"sdlc.build {model-codex:build-x;}", "set project build model")
			reset := time.Now().Add(time.Hour).UTC()
			deferred := run.QuotaTarget{Project: "tele", Run: "head", Stage: "build", Backend: "claude", Model: "build-c", Reason: "spent"}
			if err := (&docketQuota{root: root}).record(quotaDeferral{target: deferred, retryAt: reset}, io.Discard); err != nil {
				t.Fatal(err)
			}

			priorRead, priorSkip := readStageQuota, cooldownSkipped.Load()
			t.Cleanup(func() { readStageQuota = priorRead; cooldownSkipped.Store(priorSkip) })
			cooldownSkipped.Store(false)
			var reads []string
			readStageQuota = func(_ context.Context, name, model string, _ []string) (agent.Quota, error) {
				reads = append(reads, name+"/"+model)
				return quota(tc.used, reset), nil
			}
			callsPath := filepath.Join(t.TempDir(), "codex-calls")
			t.Setenv("MOE_TEST_QUOTA_CODEX_CALLS", callsPath)
			agenttest.FakeOnPath(t, "claude", "#!/bin/sh\necho unexpected Claude >&2\nexit 1\n")
			agenttest.FakeOnPath(t, "codex", `#!/bin/sh
set -eu
printf 'codex %s\n' "$1" >> "$MOE_TEST_QUOTA_CODEX_CALLS"
test "$1" = exec
while [ "$#" -gt 0 ]; do
  if [ "$1" = --model ]; then
    test "$2" = build-x
    break
  fi
  shift
done
test "$#" -gt 0
for name in code test; do
  printf '\nFake Codex build turn.\n' >> "projects/tele/runs/head/documents/build/content/$name.md"
done
printf '%s\n' '{"type":"thread.started","thread_id":"quota-build"}' '{"type":"turn.completed"}'
`)

			assertWalks := func(ride bool, state, summary string) {
				t.Helper()
				head := gittest.Output(t, root, "rev-parse", "HEAD")
				due := newHeartbeatGate(root).Due(io.Discard)
				if len(due) == 0 || due[0].Ride != ride || !strings.Contains(due[0].Reason, summary) {
					t.Fatalf("heartbeat: %+v, want ride=%v and %q", due, ride, summary)
				}
				web, err := readServeDocket(root)
				if err != nil || len(web.Entries) != 2 || web.Entries[0].State != state || web.Entries[1].State != docketQueued {
					t.Fatalf("board docket: %+v, %v", web, err)
				}
				var cli bytes.Buffer
				if code := runDocketList(nil, &cli, &cli); code != 0 || !strings.Contains(cli.String(), summary) ||
					!strings.Contains(cli.String(), "tele/follower\tqueued") {
					t.Fatalf("docket list exit %d: %s", code, &cli)
				}
				if got := gittest.Output(t, root, "rev-parse", "HEAD"); got != head {
					t.Fatal("walking or listing changed the journal")
				}
				t.Logf("Heartbeat offers ride=%v, board head=%s and follower=queued. CLI: %s", ride, state, strings.TrimSpace(cli.String()))
			}

			head := gittest.Output(t, root, "rev-parse", "HEAD")
			assertWalks(false, docketWaiting, "is deferred for quota until")
			var log bytes.Buffer
			if code := runDocketRide(nil, &log, &log); code != 0 || !strings.Contains(log.String(), "waiting at tele/head: is deferred for quota until") {
				t.Fatalf("unchanged selection, ride exit %d: %s", code, &log)
			}
			if got := gittest.Output(t, root, "rev-parse", "HEAD"); got != head || len(reads) != 0 {
				t.Fatalf("held ride changed head to %s or read quota %v", got, reads)
			}
			if _, err := os.Stat(callsPath); !os.IsNotExist(err) {
				t.Fatalf("held ride invoked Codex: %v", err)
			}
			t.Logf("Held ride exit 0 with zero advances, provider reads and agent starts: %s", strings.TrimSpace(log.String()))

			if _, err := overrides.SetAgent(root, "codex", nil); err != nil {
				t.Fatal(err)
			}
			assertWalks(true, docketNext, "next: tele/head (ride)")
			diagnosis, err := diagnoseRun(context.Background(), root, runTargetRequest{Project: "tele", Run: "head"})
			if err != nil || diagnosis.Stage != "design" || len(diagnosis.Quota) != 1 ||
				!slices.Equal(diagnosis.Quota[0].Targets, []run.QuotaTarget{deferred}) {
				t.Fatalf("diagnosis after override: %+v, %v", diagnosis, err)
			}
			if len(reads) != 0 {
				t.Fatalf("read-only comparisons queried the provider: %v", reads)
			}
			log.Reset()
			if code := runDocketRide(nil, &log, &log); code != tc.exit {
				t.Fatalf("after override, ride exit %d, want %d: %s", code, tc.exit, &log)
			}
			sc := mustBoardScan(t, root)
			design := run.WorkTurnKey{Project: "tele", Run: "head", Doc: "design"}
			build := run.WorkTurnKey{Project: "tele", Run: "head", Doc: "build"}
			if !slices.Equal(reads, []string{"codex/build-x"}) || sc.idx.AdvanceTime[design].IsZero() ||
				!sc.idx.WorkTurnTime[run.WorkTurnKey{Project: "tele", Run: "follower", Doc: "design"}].IsZero() ||
				!strings.Contains(log.String(), "tele/head's design is done") {
				t.Fatalf("ride did not advance to build and read its new quota: reads=%v\n%s", reads, &log)
			}
			t.Logf("After override, ride exit %d, quota reads %v:\n%s", tc.exit, reads, &log)
			calls, err := os.ReadFile(callsPath)
			if tc.exit == exitQuotaDeferred {
				retry := sc.idx.QuotaRetries[key]
				if len(retry.Targets) != 1 || retry.Targets[0].Project != "tele" || retry.Targets[0].Run != "head" ||
					retry.Targets[0].Stage != "build" || retry.Targets[0].Backend != "codex" || retry.Targets[0].Model != "build-x" ||
					!retry.NotBefore.Equal(reset.Add(cooldownResetSlack)) || !os.IsNotExist(err) || !sc.idx.WorkTurnTime[build].IsZero() ||
					openSessionStage(root, sc.byKey[key]) != "" || !strings.Contains(log.String(), "while the head's pending stage, backend and model match") {
					t.Fatalf("exhausted replacement or reservation cleanup: %+v, agent calls=%q (%v)", retry, calls, err)
				}
				t.Logf("Replacement retry: %+v. The untouched build reservation was released.", retry.Targets[0])
				assertWalks(false, docketWaiting, "is deferred for quota until")
				return
			}
			if err != nil || string(calls) != "codex exec\n" || sc.idx.WorkTurnTime[build].IsZero() ||
				!strings.Contains(log.String(), "parked at its build gate") {
				t.Fatalf("Codex build did not run once and park: calls=%q (%v)\n%s", calls, err, &log)
			}
			assertWalks(false, docketHeld, "is parked at its build gate")
		})
	}
}

func TestDocketQuotaRetryTargets(t *testing.T) {
	for _, tc := range []struct {
		name, selection, boundAgent, override, forcedAgent, reason string
		changeTarget                                               func(*run.QuotaTarget)
	}{
		{name: "matching binding masks override", boundAgent: "claude", override: "codex", reason: "is deferred for quota until"},
		{name: "force masks override", forcedAgent: "claude", override: "codex", reason: "is deferred for quota until"},
		{name: "model changed", selection: "sdlc.design {agent:claude;model-claude:other;}"},
		{name: "different stage", changeTarget: func(target *run.QuotaTarget) { target.Stage = "build" }},
		{name: "different run", changeTarget: func(target *run.QuotaTarget) { target.Run = "elsewhere" }},
		{name: "different project", changeTarget: func(target *run.QuotaTarget) { target.Project = "beta" }},
		{name: "unreadable selection", selection: "sdlc.design {invalid}", reason: "cannot resolve design selection for quota retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := spawnFixture(t)
			t.Setenv("MOE_FORCE_AGENT", tc.forcedAgent)
			opts := parkedRunOptions("head", "# Brief\n")
			opts.Agent = tc.boundAgent
			if _, err := run.New(root, "moe", opts); err != nil {
				t.Fatal(err)
			}
			docketRuns(t, root, "moe/head")
			selection := tc.selection
			if selection == "" {
				selection = "sdlc.design {agent:claude;model-claude:old;}"
			}
			gittest.WriteAndCommit(t, root, stylesheet.FileName, selection, "select design agent and model")
			if tc.override != "" {
				if _, err := overrides.SetAgent(root, tc.override, nil); err != nil {
					t.Fatal(err)
				}
			}
			target := run.QuotaTarget{Project: "moe", Run: "head", Stage: "design", Backend: "claude", Model: "old", Reason: "spent"}
			if tc.changeTarget != nil {
				tc.changeTarget(&target)
			}
			retryAt := time.Now().Add(time.Hour).UTC()
			unrelated := run.QuotaTarget{Project: "moe", Run: "head", Stage: "review", Backend: "claude", Reason: "spent"}
			block, err := quotaRetryTrailer(run.QuotaRetry{Project: "moe", Token: "moe/head", NotBefore: retryAt, Targets: []run.QuotaTarget{unrelated, target}})
			if err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "commit", "--allow-empty", "-m", "quota retry\n\n"+block.String())
			expectReadOnlyQuotaWalk(t, root, tc.reason)
			sc := mustBoardScan(t, root)
			if reason, waiting := quotaWaitHold(sc, sc.byKey["moe/head"], retryAt); reason != "" || waiting {
				t.Fatalf("at the retry deadline got %q", reason)
			}
			t.Logf("At the deadline the retry releases even with selection %q", selection)
		})
	}
}

func TestDocketQuotaRetrySwitchBackAndHandoff(t *testing.T) {
	root := spawnFixture(t)
	t.Setenv("MOE_FORCE_AGENT", "")
	if _, err := run.New(root, "moe", parkedRunOptions("head", "# Brief\n")); err != nil {
		t.Fatal(err)
	}
	docketRuns(t, root, "moe/head")
	gittest.WriteAndCommit(t, root, stylesheet.FileName, "sdlc.design {agent:claude;}", "select Claude with default model")
	target := run.QuotaTarget{Project: "moe", Run: "head", Stage: "design", Backend: "claude", Reason: "spent"}
	if err := (&docketQuota{root: root}).record(quotaDeferral{target: target, retryAt: time.Now().Add(time.Hour)}, io.Discard); err != nil {
		t.Fatal(err)
	}
	change := func(name string) {
		t.Helper()
		if _, err := overrides.SetAgent(root, name, nil); err != nil {
			t.Fatal(err)
		}
	}
	change("codex")
	expectReadOnlyQuotaWalk(t, root, "")
	change("claude")
	expectReadOnlyQuotaWalk(t, root, "is deferred for quota until")
	head := gittest.Output(t, root, "rev-parse", "HEAD")
	var log bytes.Buffer
	if code := rideDocketEntry(root, "moe/head", &log, &log); code != 0 || !strings.Contains(log.String(), "is deferred for quota until") {
		t.Fatalf("ride's fresh floor after selection returned, exit %d: %s", code, &log)
	}
	if got := gittest.Output(t, root, "rev-parse", "HEAD"); got != head {
		t.Fatal("fresh floor changed the journal")
	}
	t.Logf("Fresh ride recheck after switching back: %s", strings.TrimSpace(log.String()))
	change("codex")
	holdByOperator(t, root, "moe", "head")
	expectReadOnlyQuotaWalk(t, root, "is held by the operator (handoff)")
}

func TestDocketQuotaRetryProjectsAdvancePastReopenedDesign(t *testing.T) {
	root := spawnFixture(t)
	t.Setenv("MOE_FORCE_AGENT", "")
	md, err := run.New(root, "moe", parkedRunOptions("head", "# Brief\n"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	commitDesignTurn(t, root, "moe", "head", readyDesign, now.Add(-3*time.Minute))
	writeStampedBuild(t, root, md)
	atTime(t, now.Add(-2*time.Minute), func() {
		msg := "Build turn\n\n" + trailers.Block{Project: "moe", Run: "head", Workflow: "sdlc", Document: "build", Kind: trailers.KindTurn}.String()
		if err := run.StageAndCommit(root, msg, filepath.Join(run.DocDir("moe", "head", "build"), "content")); err != nil {
			t.Fatal(err)
		}
	})
	atTime(t, now.Add(-time.Minute), func() {
		if err := commitAdvance(root, md, "build"); err != nil {
			t.Fatal(err)
		}
	})
	commitDesignTurn(t, root, "moe", "head", readyDesign+"\nReopened design.\n", now)
	docketRuns(t, root, "moe/head")
	gittest.WriteAndCommit(t, root, stylesheet.FileName, "sdlc.review {agent:claude;model-claude:review-c;}", "select review model")
	target := run.QuotaTarget{Project: "moe", Run: "head", Stage: "review", Backend: "claude", Model: "review-c", Reason: "spent"}
	if err := (&docketQuota{root: root}).record(quotaDeferral{target: target, retryAt: now.Add(time.Hour)}, io.Discard); err != nil {
		t.Fatal(err)
	}
	expectReadOnlyQuotaWalk(t, root, "is deferred for quota until")
	if err := commitAdvance(root, md, "design"); err != nil {
		t.Fatal(err)
	}
	wf, err := lookupWorkflow(md.Workflow)
	if err != nil {
		t.Fatal(err)
	}
	if stage, _, err := wf.Next(root, md); err != nil || stage != "review" {
		t.Fatalf("actual stage after advancing design: %q, %v", stage, err)
	}
	t.Log("The projected review retry matched the stage after the real advance.")

	canvas := filepath.Join(root, run.ContentPath("moe", "head", "design"))
	if err := os.Remove(canvas); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(canvas, 0o755); err != nil {
		t.Fatal(err)
	}
	expectReadOnlyQuotaWalk(t, root, "cannot resolve pending stage for quota retry")
}

func expectReadOnlyQuotaWalk(t *testing.T, root, reason string) {
	t.Helper()
	head := gittest.Output(t, root, "rev-parse", "HEAD")
	walk := walkDocket(mustBoardScan(t, root), parseEntries(t, "- moe/head\n"), nil)
	if reason == "" {
		if walk.Picked() == nil {
			t.Fatalf("head should be eligible: %s", walk.Summary())
		}
	} else if walk.Picked() != nil || !strings.Contains(walk.Items[0].Reason, reason) {
		t.Fatalf("head should be held with %q: %s", reason, walk.Summary())
	}
	if got := gittest.Output(t, root, "rev-parse", "HEAD"); got != head {
		t.Fatal("walk changed the journal")
	}
	t.Log(walk.Summary())
}
