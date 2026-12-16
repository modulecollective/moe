package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers"
)

// The ordinary stage entry requires the registered project's source
// checkout. Give it a real local submodule and keep GitHub reads stubbed.
func newRepairStageFixture(t *testing.T) *mergeFixture {
	t.Helper()
	f := newMergeFixture(t)
	origin := filepath.Join(t.TempDir(), "moe.git")
	gittest.Run(t, "", "clone", "--bare", f.clone, origin)
	gittest.Run(t, f.root, "-c", "protocol.file.allow=always", "submodule", "add", "-b", "main", origin, "projects/moe/src")
	gittest.Run(t, f.clone, "remote", "add", "origin", origin)
	gittest.Run(t, f.clone, "fetch", "origin", branchPrefix+"fix-ci")
	addInsteadOfRewrite(t, "https://github.com/owner/repo.git", origin)
	gittest.WriteAndCommit(t, f.root, "projects/moe/project.json",
		`{"id":"moe","submodule":"projects/moe/src","remote":"https://github.com/owner/repo.git","default_branch":"main"}`+"\n", "record project remote")
	if _, err := sandbox.EnsureRetained(f.root, "moe", "fix-ci"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "gh")
	if err := os.WriteFile(path, []byte(`#!/bin/sh
case "$1 $2 $4 $5" in
  'pr view --json state,mergeCommit,baseRefOid,headRefOid') printf '{"state":"OPEN"}
' ;;
  *) printf 'unexpected gh arguments: %s
' "$*" >&2; exit 1 ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return f
}

func TestRepairBudgetThroughDocketRide(t *testing.T) {
	f := newRepairStageFixture(t)
	const key = "moe/fix-ci"
	t.Setenv("MOE_HOME", f.root)
	t.Chdir(f.root)
	t.Setenv("MOE_FORCE_AGENT", "claude")
	suppressNextStagePrompt(t)
	f.gh.verdicts = []string{"FAILURE"}
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	setRepairClock(t, &now)
	argv := filepath.Join(t.TempDir(), "kickoff")
	t.Setenv("MOE_TEST_REPAIR_ARGS", argv)
	agenttest.FakeOnPath(t, "claude", `#!/bin/sh
printf '%s\n' "$@" > "$MOE_TEST_REPAIR_ARGS"
for a in "$@"; do
  if [ "$next" = 1 ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
if [ -n "$canvas" ]; then
  printf '# Design\n\n## Gate\n\n%sjson\n{"status":"ready"}\n%s\n\n## Design review\n\nOther project rode during backoff.\n' '`+"```"+`' '`+"```"+`' > "$canvas"
  exit 0
fi
`+fakeBuildCanvasesSnippet("ready no-change build")+`
printf '\n%s\n' "$GIT_COMMITTER_DATE" >> "$build_canvas"
`)
	ride := func() string {
		t.Helper()
		stampRepairCommit(t, now)
		var log bytes.Buffer
		if code := Run([]string{"docket", "ride"}, &log, &log); code != 0 {
			t.Fatalf("ride at %s exit %d:\n%s", now, code, &log)
		}
		t.Logf("docket ride at %s\n%s", now.Format("15:04:05 UTC"), &log)
		return log.String()
	}
	list := func(want string) {
		t.Helper()
		var log bytes.Buffer
		if code := Run([]string{"docket", "list"}, &log, &log); code != 0 || !strings.Contains(log.String(), want) {
			t.Fatalf("docket list exit %d, want %q in:\n%s", code, want, &log)
		}
		t.Log(strings.TrimSpace(log.String()))
	}
	claims := func(want int) []run.CIRepairAttempt {
		t.Helper()
		got := mustBoardScan(t, f.root).idx.CIRepairAttempts[key]
		if len(got) != want {
			t.Fatalf("claims = %+v, want %d", got, want)
		}
		return got
	}
	for _, minute := range []int{0, 5} {
		now = time.Date(2026, 12, 4, 12, minute, 0, 0, time.UTC)
		if out := ride(); !strings.Contains(out, "ready build left the branch at the PR head; nothing to ship") {
			t.Fatalf("missing no-change outcome: %s", out)
		}
		a := claims(minute/5 + 1)[0]
		if a.Head != f.head || a.Park != "" || a.Note || !a.Bounded || !a.ClaimedAt.Equal(now) || a.Revision == "" {
			t.Fatalf("no-change claim: %+v", a)
		}
		if minute == 0 {
			seedSdlcOneShotProject(t, f.root, "beta")
			if _, err := run.New(f.root, "beta", run.Options{ID: "other", Workflow: sdlcWorkflow}); err != nil {
				t.Fatal(err)
			}
			// The repair is the docket's head, so its backoff stops the
			// docket: the second project's entry waits behind it.
			docketRuns(t, f.root, key, "beta/other")
			now = now.Add(5*time.Minute - time.Second)
			list("waiting at " + key)
			list("CI repair retry due at")
			list("queued — waits behind " + key)
			if out := ride(); strings.Contains(out, "beta/other") || !strings.Contains(out, "CI repair retry due at") {
				t.Fatalf("the second project rode past the repair's backoff: %s", out)
			}
			docketRuns(t, f.root, key)
			if out := ride(); !strings.Contains(out, "CI repair retry due at") {
				t.Fatalf("missing backoff reason: %s", out)
			}
			claims(1)
		}
	}
	headA := f.head

	// Advance both the real clone and the PR record, then first read the
	// claim budget from a different process.
	f.advance(t)
	f.gh.verdicts = []string{"SUCCESS", "CANCELLED", "SKIPPED"}
	now = now.Add(10*time.Minute - time.Second)
	cmd := exec.Command(os.Args[0], "-test.run=^TestRepairRestartChild$", "-test.v")
	cmd.Env = append(os.Environ(), "MOE_TEST_REPAIR_RESTART="+f.head, "MOE_TEST_REPAIR_NOW="+now.Format(time.RFC3339))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restart: %v\n%s", err, out)
	} else {
		t.Logf("fresh process: %s", out)
	}
	now = now.Add(time.Second)
	ride()
	indexed := claims(3)
	if indexed[0].Head != f.head || indexed[1].Head != headA || indexed[2].Head != headA || !indexed[0].ClaimedAt.Equal(now) {
		t.Fatalf("claims across heads: %+v", indexed)
	}
	const exhausted = "waiting for operator input — 3 of 3 automatic CI repair attempts used"
	list(exhausted)
	now = now.Add(time.Hour)
	f.advance(t)
	docketRuns(t, f.root)
	docketRuns(t, f.root, key)
	list(exhausted)
	ride()
	claims(3)

	// The actual heartbeat decision supplies the Board observation.
	g := newHeartbeatGate(f.root)
	decision := decisionFor(t, g.Due(io.Discard), "moe")
	if !decision.Held || !strings.Contains(decision.Reason, exhausted) || len(decision.PRStates) != 1 || !decision.PRStates[0].RepairExhausted {
		t.Fatalf("heartbeat exhaustion decision: %+v", decision)
	}
	seedServeSnapshot(t, f.root, time.Now(), decision.PRStates...)
	assertRepairBoard(t, f.root, key, "waiting for operator input", "#1")

	f.gh.verdicts = []string{"IN_PROGRESS"}
	if got := decisionFor(t, g.Due(io.Discard), "moe").PRStates; len(got) != 1 || got[0].RepairExhausted || got[0].CI != serve.PRCIPending {
		t.Fatalf("pending tick kept exhaustion: %+v", got)
	}
	f.gh.verdicts = []string{"SUCCESS"}
	if got := decisionFor(t, g.Due(io.Discard), "moe").PRStates; len(got) != 0 {
		t.Fatalf("green tick kept exhaustion: %+v", got)
	}
	f.gh.verdicts = []string{"CANCELLED"}
	docketRuns(t, f.root)
	if got := decisionFor(t, g.Due(io.Discard), "moe").PRStates; len(got) != 1 || got[0].RepairExhausted || got[0].CI != serve.PRCIFailed {
		t.Fatalf("off-docket tick kept exhaustion: %+v", got)
	}
	docketRuns(t, f.root, key)
	list(exhausted) // The observation cleared, and the budget persisted.

	a := noteForRepair(t, f.root, "Investigate the mobile crash")
	b := noteForRepair(t, f.root, "Check the recent runner update")
	now = indexed[0].ClaimedAt.Add(20*time.Minute - time.Second)
	list("CI repair retry due at")
	now = now.Add(time.Second)
	stampRepairCommit(t, now)
	p := gatherPRChecks(key, repairURL)
	if _, err := claimCIRepair(f.root, p); err != nil {
		t.Fatal(err)
	}
	// The claiming worker stops without delivering either note.
	if got := claims(4)[0]; got.Note || !slices.Equal(got.InputIDs, []int{a, b}) {
		t.Fatalf("operator-authorized claim: %+v", got)
	}
	now = now.Add(time.Hour)
	if _, err := claimCIRepair(f.root, p); err == nil || !strings.Contains(err.Error(), "4 of 3") {
		t.Fatalf("undelivered note granted a second claim: %v", err)
	}
	list("4 of 3 automatic CI repair attempts used")

	f.gh.verdicts = []string{"SUCCESS"}
	if reason := f.tick(t); !strings.Contains(reason, "run has a pending operator input") {
		t.Fatalf("green PR lost its pending delivery guard: %s", reason)
	}
	c := noteForRepair(t, f.root, "Check the now-green PR")
	ride()
	if got := claims(5)[0]; !got.Note || !slices.Equal(got.InputIDs, []int{c}) {
		t.Fatalf("green note claim: %+v", got)
	}
	if f, err := input.Load(f.root, "moe", "fix-ci"); err != nil || len(f.Pending()) != 0 {
		t.Fatalf("successful build did not deliver pending input: %+v, %v", f, err)
	}
	f.gate = newHeartbeatGate(f.root)
	f.tick(t)
	if len(f.gh.merges) != 0 {
		t.Fatalf("merged on the first green poll: %v", f.gh.merges)
	}
	f.tick(t)
	if len(f.gh.merges) != 1 || !slices.Contains(f.gh.merges[0], f.head) {
		t.Fatalf("two green polls did not merge the recorded head: %v\n%s", f.gh.merges, &f.log)
	}
	t.Logf("two green polls: %v", f.gh.merges[0])
}

func TestRepairRestartChild(t *testing.T) {
	head := os.Getenv("MOE_TEST_REPAIR_RESTART")
	if head == "" {
		return
	}
	now, err := time.Parse(time.RFC3339, os.Getenv("MOE_TEST_REPAIR_NOW"))
	if err != nil {
		t.Fatal(err)
	}
	setRepairClock(t, &now)
	p := redPR("moe/fix-ci", head)
	stubPRChecks(t, &p)
	var output bytes.Buffer
	if code := Run([]string{"docket", "list"}, &output, &output); code != 0 || !strings.Contains(output.String(), "CI repair retry due at") {
		t.Fatalf("restart list exit %d: %s", code, &output)
	}
	t.Log(strings.TrimSpace(output.String()))
}

func noteForRepair(t *testing.T, root, text string) int {
	t.Helper()
	n, err := input.Add(root, "moe", "fix-ci", text)
	if err != nil {
		t.Fatal(err)
	}
	return n.ID
}

func assertRepairBoard(t *testing.T, root, key, label, pr string) {
	t.Helper()
	s, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	res := httptest.NewRecorder()
	s.Handler().ServeHTTP(res, httptest.NewRequest("GET", "/", nil))
	html := res.Body.String()
	_, row, found := strings.Cut(html, `data-ref="`+key+`"`)
	row, _, _ = strings.Cut(row, "</li>")
	if res.Code != 200 || !found || !strings.Contains(row, label) || !strings.Contains(row, pr) {
		t.Fatalf("GET / status %d, docket row %q does not contain %q", res.Code, row, label)
	}
	t.Logf("GET / docket row %s contains %q", key, label)
}

func TestRepairHistoryProjectsLegacyClaims(t *testing.T) {
	root, p := pushedRepairFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	setRepairClock(t, &now)
	original := now.Add(-time.Hour)
	a := noteForRepair(t, root, "older note")
	b := noteForRepair(t, root, "a note on a previous PR")
	seedRepairClaim(t, root, p.Run, run.CIRepairAttempt{PR: p.PR, Head: "head-zero", InputIDs: []int{a}}, original)
	seedRepairClaim(t, root, p.Run, run.CIRepairAttempt{PR: p.PR, Head: "head-zero", Note: true}, original.Add(time.Minute))
	last := original.Add(2 * time.Minute)
	legacy := seedRepairClaim(t, root, p.Run, run.CIRepairAttempt{PR: p.PR, Head: p.Head}, last)
	seedRepairClaim(t, root, p.Run, run.CIRepairAttempt{PR: p.PR + "2", Head: p.Head, InputIDs: []int{b}}, original.Add(3*time.Minute))
	seedRepairClaim(t, root, "moe/another-run", run.CIRepairAttempt{PR: p.PR, Head: p.Head}, original.Add(4*time.Minute))
	sc := mustBoardScan(t, root)
	h := ciRepairHistory(sc.idx.CIRepairAttempts[p.Run], p.PR)
	if h.count != 2 || !h.lastFailure.Equal(last) || h.latest.Revision != legacy || !h.used[a] || !h.used[b] {
		t.Fatalf("legacy projection: %+v", h)
	}
	if d := ciRepairEligibility(sc, p, ""); !strings.Contains(d.hold, "legacy CI repair attempt already spent") {
		t.Fatalf("legacy same-head hold: %+v", d)
	}
	p.Head = "changed"
	now = last.Add(10*time.Minute - time.Second)
	if d := ciRepairEligibility(sc, p, ""); !strings.Contains(d.hold, "retry due at") {
		t.Fatalf("legacy spacing on another head: %+v", d)
	}
	now = now.Add(time.Second)
	if d := ciRepairEligibility(sc, p, ""); d.hold != "" || len(d.ids) != 0 {
		t.Fatalf("legacy claims admitted at equality: %+v", d)
	}
	seedRepairClaim(t, root, p.Run, run.CIRepairAttempt{PR: p.PR, Head: "changed", Note: true}, now)
	now = now.Add(time.Hour)
	if d := ciRepairEligibility(mustBoardScan(t, root), p, ""); d.hold != "" {
		t.Fatalf("legacy note imposed a hold: %+v", d)
	}
	for _, tc := range []struct {
		count int
		delay time.Duration
	}{
		{1, 5 * time.Minute}, {2, 10 * time.Minute}, {3, 20 * time.Minute}, {4, 40 * time.Minute}, {5, time.Hour}, {1 << 30, time.Hour},
	} {
		if got := ciRepairDelay(tc.count); got != tc.delay {
			t.Errorf("after %d claims: %s, want %s", tc.count, got, tc.delay)
		}
	}
}

func TestRepairClaimRechecksLocalState(t *testing.T) {
	for _, change := range []string{"undocketed", "behind another entry", "paused"} {
		t.Run(change, func(t *testing.T) {
			root, p := pushedRepairFixture(t)
			t.Setenv("MOE_HOME", root)
			if d := ciRepairEligibility(mustBoardScan(t, root), p, ""); d.hold != "" {
				t.Fatalf("not nominated: %+v", d)
			}
			switch change {
			case "undocketed":
				docketRuns(t, root)
			case "behind another entry":
				if _, err := run.New(root, "moe", run.Options{ID: "earlier", Workflow: sdlcWorkflow}); err != nil {
					t.Fatal(err)
				}
				docketRuns(t, root, "moe/earlier", p.Run)
			case "paused":
				requireMergeControl(t, "pause", p.Run)
			}
			_, err := claimCIRepair(root, p)
			if err == nil || len(mustBoardScan(t, root).idx.CIRepairAttempts[p.Run]) != 0 {
				t.Fatalf("claim after %s: %v", change, err)
			}
			if change == "behind another entry" && !strings.Contains(err.Error(), "waits behind moe/earlier") {
				t.Fatalf("claim behind another entry should wait its turn: %v", err)
			}
			t.Log(err)
		})
	}
}

func TestRepairStageParksSurviveRewalk(t *testing.T) {
	for _, stop := range []string{"build gate is blocked", "review gate is blocked", "review escalated", "build nominated close", "review nominated close", "review stopped for quota after claim", "review quota admission unavailable after claim", "pre-claim quota"} {
		t.Run(stop, func(t *testing.T) {
			f := newRepairStageFixture(t)
			t.Chdir(f.root)
			t.Setenv("MOE_HOME", f.root)
			t.Setenv("MOE_FORCE_AGENT", "claude")
			suppressNextStagePrompt(t)
			now := time.Now().UTC().Truncate(time.Second)
			setRepairClock(t, &now)
			stampRepairCommit(t, now)
			f.gh.verdicts = []string{"FAILURE"}
			buildGate, reviewGate := "ready", `{"status":"ready"}`
			advance := true
			switch stop {
			case "build gate is blocked":
				buildGate, advance = "blocked", false
			case "build nominated close":
				buildGate, advance = "close", false
			case "review gate is blocked":
				reviewGate = `{"status":"blocked"}`
			case "review escalated":
				reviewGate = `{"status":"blocked","escalate":true,"reason":"A runner owner must confirm."}`
			case "review nominated close":
				reviewGate = `{"status":"close"}`
			}
			t.Setenv("MOE_TEST_REPAIR_CLONE", f.clone)
			t.Setenv("MOE_TEST_REVIEW_GATE", reviewGate)
			script := `#!/bin/sh
for a in "$@"; do
  if [ "$next" = 1 ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
if [ -n "$canvas" ]; then
  printf '# Review\n\n## Gate\n\n%sjson\n%s\n%s\n\n## Findings\n\nFresh review.\n' '` + "\x60\x60\x60" + `' "$MOE_TEST_REVIEW_GATE" '` + "\x60\x60\x60" + `' > "$canvas"
  exit 0
fi
` + strings.ReplaceAll(fakeBuildCanvasesSnippet("fresh build"), `"ready"`, `"`+buildGate+`"`)
			if advance {
				script += `
git -C "$MOE_TEST_REPAIR_CLONE" commit --allow-empty -m 'repair edits'
`
			}
			agenttest.FakeOnPath(t, "claude", script)
			prevQuota := readStageQuota
			t.Cleanup(func() { readStageQuota = prevQuota })
			var quotaCalls int
			readStageQuota = func(ctx context.Context, name, model string, env []string) (agent.Quota, error) {
				quotaCalls++
				if stop == "review quota admission unavailable after claim" && quotaCalls == 2 {
					return agent.Quota{}, fmt.Errorf("quota provider unavailable")
				}
				if stop == "pre-claim quota" || stop == "review stopped for quota after claim" && quotaCalls == 2 {
					return quota(99, time.Now().Add(time.Hour)), nil
				}
				return prevQuota(ctx, name, model, env)
			}
			var output bytes.Buffer
			code := Run([]string{"docket", "ride"}, &output, &output)
			t.Logf("docket ride exit %d\n%s", code, &output)
			idx := mustBoardScan(t, f.root).idx
			attempts := idx.CIRepairAttempts["moe/fix-ci"]
			if stop == "pre-claim quota" {
				if code != exitQuotaDeferred || len(attempts) != 0 || idx.QuotaRetries["moe/fix-ci"].NotBefore.IsZero() {
					t.Fatalf("pre-claim quota: exit %d, claims %+v, retries %+v", code, attempts, idx.QuotaRetries)
				}
				h := serveQuotaWaitTestHandler(t, f.root)
				row := quotaDocketRow(quotaPage(t, h, "/"), "moe/fix-ci")
				status := quotaStatusLine(quotaPage(t, h, "/run/moe/fix-ci"))
				for _, text := range []string{row, status} {
					quotaContains(t, text, `>Waiting for quota</span>`, "Claude build · Earliest retry", "sdlc:awaiting merge", "#1")
					quotaOmits(t, text, "Needs you", "stuck")
				}
				t.Log("GET / and GET /run/moe/fix-ci after the real pre-claim deferral: Waiting for quota, Claude build · Earliest retry, PR #1, zero claims.")
				return
			}
			wantCode := 0
			switch stop {
			case "review stopped for quota after claim":
				wantCode = 1
			case "review quota admission unavailable after claim":
				wantCode = exitNotStarted
			}
			if code != wantCode || len(attempts) != 1 || !strings.Contains(attempts[0].Park, stop) {
				t.Fatalf("post-claim park: exit %d, attempts %+v", code, attempts)
			}
			now = now.Add(time.Hour)
			f.gh.head = "human-pushed-another-head"
			g := newHeartbeatGate(f.root)
			d := decisionFor(t, g.Due(io.Discard), "moe")
			if !d.Held || !strings.Contains(d.Reason, stop) {
				t.Fatalf("park lost after backoff, push and heartbeat restart: %+v", d)
			}
			noteForRepair(t, f.root, "Try once with my changes")
			p := gatherPRChecks("moe/fix-ci", repairURL)
			stampRepairCommit(t, now)
			claim, err := claimCIRepair(f.root, p)
			if err != nil {
				t.Fatal(err)
			}
			settleRepairClaim(t, f.root, claim, "")
			now = now.Add(time.Hour)
			pick, err := readDocketView(f.root, io.Discard)
			if err != nil || len(pick.Entries) != 1 || pick.Entries[0].State != docketNext {
				t.Fatalf("obsolete park held next claim: %+v, %v", pick, err)
			}
		})
	}
}

func TestRepairIncidentRollupAndCurrentKickoff(t *testing.T) {
	f := newRepairStageFixture(t)
	t.Setenv("MOE_HOME", f.root)
	t.Chdir(f.root)
	t.Setenv("MOE_FORCE_AGENT", "claude")
	suppressNextStagePrompt(t)
	const head = "bee09068d219e53412dcc8bd8809dc1550d06f77"
	const url = "https://github.com/modulecollective/telomere/pull/98"
	const mobile = "https://github.com/modulecollective/telomere/actions/runs/47248376938/job/144757387042"
	const key = "moe/fix-ci"
	gittest.Run(t, f.root, "commit", "--allow-empty", "-m", "Record incident PR\n\n"+
		trailers.Block{Run: "fix-ci", Project: "moe", PR: url, PRHead: head}.String())
	rows := []map[string]string{}
	for _, row := range [][3]string{
		{"lint-and-test", "SUCCESS", ""},
		{"browsers / test (chromium)", "SUCCESS", ""},
		{"browsers / test (mobile)", "CANCELLED", mobile},
		{"deploy-production", "SKIPPED", ""},
	} {
		rows = append(rows, map[string]string{"__typename": "CheckRun", "workflowName": "CI", "name": row[0], "status": "COMPLETED", "conclusion": row[1], "detailsUrl": row[2]})
	}
	previous := runGH
	t.Cleanup(func() { runGH = previous })
	var views, merges int
	runGH = func(args ...string) ([]byte, error) {
		if len(args) == 5 && args[0] == "pr" && args[1] == "view" && args[2] == url && args[4] == prCheckFields {
			views++
			current := rows
			if views >= 3 {
				current = append(slices.Clone(rows), map[string]string{"__typename": "CheckRun", "name": "also cancelled", "status": "COMPLETED", "conclusion": "CANCELLED"})
			}
			return json.Marshal(map[string]any{"url": url, "headRefOid": head, "state": "OPEN", "mergeable": "MERGEABLE", "statusCheckRollup": current})
		}
		if len(args) > 1 && args[0] == "pr" && args[1] == "merge" {
			merges++
		}
		return nil, fmt.Errorf("unexpected gh call %v", args)
	}
	p := gatherPRChecks(key, url)
	if p.green() || !p.actionable() || len(p.Checks) != 4 {
		t.Fatalf("incident rollup: %+v", p)
	}
	g := newHeartbeatGate(f.root)
	d := decisionFor(t, g.Due(io.Discard), "moe")
	if len(d.PRStates) != 1 || d.PRStates[0].CI != serve.PRCIFailed || merges != 0 {
		t.Fatalf("cancelled rollup decision: %+v, merges %d", d, merges)
	}
	if w := walkDocket(mustBoardScan(t, f.root), []docket.Entry{{Project: "moe", Slug: "fix-ci"}}, []ownedPRChecks{p}); w.Picked() == nil {
		t.Fatal("cancelled PR did not nominate repair")
	}
	seedServeSnapshot(t, f.root, time.Now(), d.PRStates...)
	assertRepairBoard(t, f.root, key, "CI failed", "#98")

	logFile := filepath.Join(t.TempDir(), "prompt")
	t.Setenv("MOE_TEST_REPAIR_ARGS", logFile)
	agenttest.FakeOnPath(t, "claude", `#!/bin/sh
printf '%s\n' "$@" > "$MOE_TEST_REPAIR_ARGS"
for a in "$@"; do
  if [ "$next" = 1 ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
`+strings.ReplaceAll(fakeBuildCanvasesSnippet("known blocked while replaying incident"), `"ready"`, `"blocked"`))
	var log bytes.Buffer
	md := mustLoad(t, f.root, "moe", "fix-ci")
	if code := driveCIRepair(f.root, md, p, io.Discard, &log); code != exitParked {
		t.Fatalf("incident stage exit %d: %s", code, &log)
	}
	rendered, err := os.ReadFile(logFile)
	if err != nil || !bytes.Contains(rendered, []byte("CI / browsers / test (mobile): CANCELLED — "+mobile)) ||
		!bytes.Contains(rendered, []byte("also cancelled: CANCELLED")) {
		t.Fatalf("fresh job verdicts missing from rendered kickoff: %v", err)
	}
	if !bytes.Contains(rendered, []byte(integrateDefaultContract)) {
		t.Fatal("CI repair build prompt is missing the integrate-default contract")
	}
	if merges != 0 {
		t.Fatalf("incident replay issued %d merges", merges)
	}
	t.Log("repair picked, mobile CANCELLED and URL rendered in the kickoff, zero merges")
}

func TestRepairRideShipsReviewedCommitToExistingPR(t *testing.T) {
	f := newRepairStageFixture(t)
	const key = "moe/fix-ci"
	t.Chdir(f.root)
	t.Setenv("MOE_HOME", f.root)
	t.Setenv("MOE_FORCE_AGENT", "claude")
	suppressNextStagePrompt(t)
	if code := Run([]string{"project", "ship", "moe", "merge"}, io.Discard, io.Discard); code != 0 {
		t.Fatalf("setting the merge route exited %d", code)
	}

	origin := gittest.Output(t, f.clone, "remote", "get-url", "origin")
	defaultSHA := gittest.Output(t, origin, "rev-parse", "refs/heads/main")
	hookMarker := filepath.Join(t.TempDir(), "hook")
	t.Setenv("MOE_TEST_HOOK_MARKER", hookMarker)
	rel := "projects/moe/hooks/pre-push.d/10-probe"
	path := filepath.Join(f.root, rel)
	gittest.WriteFile(t, path, "#!/bin/sh\nprintf 'hook fired' > \"$MOE_TEST_HOOK_MARKER\"\n")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, f.root, "add", rel)
	gittest.Run(t, f.root, "commit", "-m", "install ship probe")
	f.gh.verdicts = []string{"FAILURE"}
	var readsAfterHook []string
	f.gh.beforeView = func(int) {
		f.gh.head = gittest.Output(t, origin, "rev-parse", "refs/heads/"+branchPrefix+"fix-ci")
		if _, err := os.Stat(hookMarker); err == nil {
			readsAfterHook = append(readsAfterHook, f.gh.head)
		}
	}
	t.Setenv("MOE_TEST_REPAIR_CLONE", f.clone)
	agenttest.FakeOnPath(t, "claude", `#!/bin/sh
for a in "$@"; do
  if [ "$next" = 1 ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
case "$canvas" in
  */documents/review/content.md)
    printf '# Review\n\n## Gate\n\n%sjson\n{"status":"ready"}\n%s\n\n## Findings\n\nFresh review.\n' '`+"\x60\x60\x60"+`' '`+"\x60\x60\x60"+`' > "$canvas"
    exit 0 ;;
  */documents/push/content.md)
    printf '# Push\n\n## PR body\n\nRepair failing CI.\n' > "$canvas"
    exit 0 ;;
esac
`+fakeBuildCanvasesSnippet("repair built")+`
git -C "$MOE_TEST_REPAIR_CLONE" commit --allow-empty -m 'repair CI'
`)
	var log bytes.Buffer
	if code := Run([]string{"docket", "ride"}, &log, &log); code != 0 {
		t.Fatalf("docket ride exit %d:\n%s", code, &log)
	}
	t.Log(log.String())
	remoteHead := gittest.Output(t, origin, "rev-parse", "refs/heads/"+branchPrefix+"fix-ci")
	if remoteHead == f.head || !slices.Equal(readsAfterHook, []string{f.head, remoteHead}) {
		t.Fatalf("pinned reads after hooks = %v, old head %s, remote head %s", readsAfterHook, f.head, remoteHead)
	}
	if got := gittest.Output(t, origin, "rev-parse", "refs/heads/main"); got != defaultSHA {
		t.Fatalf("repair moved default from %s to %s", defaultSHA, got)
	}
	sc := mustBoardScan(t, f.root)
	if !strings.Contains(log.String(), "existing PR: "+repairURL) || sc.idx.PRURL[key] != repairURL ||
		sc.idx.PRHead[key] != remoteHead || sc.byKey[key].Status != run.StatusPushed || len(f.gh.merges) != 0 {
		t.Fatalf("repair failed to record same-PR update: PR %s, head %s, status %s, merges %v\n%s",
			sc.idx.PRURL[key], sc.idx.PRHead[key], sc.byKey[key].Status, f.gh.merges, &log)
	}
	if claims := sc.idx.CIRepairAttempts[key]; len(claims) != 1 || claims[0].Head != f.head || claims[0].Park != "" {
		t.Fatalf("repair claim: %+v", claims)
	}
}

// CI repair's build turn attaches the run workspace. A pending synthesis
// pin that no longer matches stops it before the claim or any checkout.
func TestRepairRideStopsAtPendingSynthesisPin(t *testing.T) {
	f := newRepairStageFixture(t)
	const key = "moe/fix-ci"
	t.Chdir(f.root)
	t.Setenv("MOE_HOME", f.root)
	t.Setenv("MOE_FORCE_AGENT", "claude")
	suppressNextStagePrompt(t)
	origin := gittest.Output(t, f.clone, "remote", "get-url", "origin")
	hookMarker := filepath.Join(t.TempDir(), "hook")
	t.Setenv("MOE_TEST_HOOK_MARKER", hookMarker)
	rel := "projects/moe/hooks/pre-push.d/10-probe"
	path := filepath.Join(f.root, rel)
	gittest.WriteFile(t, path, "#!/bin/sh\nprintf 'hook fired' > \"$MOE_TEST_HOOK_MARKER\"\n")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, f.root, "add", rel)
	gittest.Run(t, f.root, "commit", "-m", "install ship probe")
	f.gh.verdicts = []string{"FAILURE", "FAILURE"}
	f.gh.beforeView = func(int) {
		f.gh.head = gittest.Output(t, origin, "rev-parse", "refs/heads/"+branchPrefix+"fix-ci")
	}
	agents := filepath.Join(t.TempDir(), "agents")
	t.Setenv("MOE_TEST_REPAIR_AGENTS", agents)
	t.Setenv("MOE_TEST_REPAIR_CLONE", f.clone)
	agenttest.FakeOnPath(t, "claude", `#!/bin/sh
printf 'turn\n' >> "$MOE_TEST_REPAIR_AGENTS"
for a in "$@"; do
  if [ "$next" = 1 ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
case "$canvas" in
  */documents/review/content.md)
    printf '# Review\n\n## Gate\n\n%sjson\n{"status":"ready"}\n%s\n\n## Findings\n\nFresh review.\n' '`+"\x60\x60\x60"+`' '`+"\x60\x60\x60"+`' > "$canvas"
    exit 0 ;;
  */documents/push/content.md)
    printf '# Push\n\n## PR body\n\nRepair failing CI.\n' > "$canvas"
    exit 0 ;;
esac
`+fakeBuildCanvasesSnippet("repair built")+`
git -C "$MOE_TEST_REPAIR_CLONE" commit --allow-empty -m 'repair CI'
`)

	md, err := run.Load(f.root, "moe", "fix-ci")
	if err != nil {
		t.Fatal(err)
	}
	pin := pushSynthesisPath(f.root, md)
	published := gittest.Output(t, f.clone, "rev-parse", "refs/heads/"+branchPrefix+"fix-ci")
	gittest.WriteFile(t, pin, published+"\n")
	gittest.Run(t, f.clone, "checkout", "-q", "--detach")
	stray := gittest.WriteAndCommit(t, f.clone, "stray.txt", "stray\n", "stray detached synthesis commit")
	remoteBefore := gittest.Output(t, origin, "rev-parse", "refs/heads/"+branchPrefix+"fix-ci")
	headBefore := mustBoardScan(t, f.root).idx.PRHead[key]

	var log bytes.Buffer
	code := Run([]string{"docket", "ride"}, &log, &log)
	if code != 1 {
		t.Fatalf("refused ride exit %d, want 1:\n%s", code, &log)
	}
	if !strings.Contains(log.String(), "push synthesis: workspace "+f.clone) || !strings.Contains(log.String(), pin) {
		t.Fatalf("ride missing the pending-pin diagnostic:\n%s", &log)
	}
	if got := gittest.HeadSHA(t, f.clone); got != stray {
		t.Fatalf("repair moved the checkout from %s to %s", stray, got)
	}
	if out, err := git.Output(f.clone, "symbolic-ref", "-q", "HEAD"); err == nil {
		t.Fatalf("repair attached HEAD to %q", out)
	}
	if got := readSynthesisTestFile(t, filepath.Join(f.clone, "stray.txt")); got != "stray\n" {
		t.Fatalf("detached commit's file = %q", got)
	}
	if got := readSynthesisTestFile(t, pin); got != published+"\n" {
		t.Fatalf("pending pin = %q", got)
	}
	assertSynthesisTestAbsent(t, hookMarker)
	assertSynthesisTestAbsent(t, agents)
	sc := mustBoardScan(t, f.root)
	if got := gittest.Output(t, origin, "rev-parse", "refs/heads/"+branchPrefix+"fix-ci"); got != remoteBefore || sc.idx.PRHead[key] != headBefore {
		t.Fatalf("refused repair moved the PR: remote %s, journal head %s", got, sc.idx.PRHead[key])
	}
	if claims := sc.idx.CIRepairAttempts[key]; len(claims) != 0 {
		t.Fatalf("refused repair spent a claim: %+v", claims)
	}

	gittest.Run(t, f.clone, "branch", "saved-synthesis", stray)
	gittest.Run(t, f.clone, "checkout", "-q", branchPrefix+"fix-ci")
	log.Reset()
	if code := Run([]string{"docket", "ride"}, &log, &log); code != 0 {
		t.Fatalf("restored ride exit %d:\n%s", code, &log)
	}
	assertSynthesisTestAbsent(t, pin)
	sc = mustBoardScan(t, f.root)
	remoteHead := gittest.Output(t, origin, "rev-parse", "refs/heads/"+branchPrefix+"fix-ci")
	if !strings.Contains(log.String(), "existing PR: "+repairURL) || remoteHead == remoteBefore || sc.idx.PRHead[key] != remoteHead {
		t.Fatalf("restored repair did not update the PR: remote %s, journal head %s\n%s", remoteHead, sc.idx.PRHead[key], &log)
	}
}
