package cli

import (
	"bytes"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/md"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// walkHead is the docket walk's verdict on its head over the gate's last
// tick, as the heartbeat walks it.
func walkHead(t *testing.T, root string, g *heartbeatGate) docketItem {
	t.Helper()
	sc := mustBoardScan(t, root)
	doc, err := docket.Read(root)
	if err != nil {
		t.Fatal(err)
	}
	w := walkDocket(sc, doc.Entries, g.docketTickPRs(sc))
	if len(w.Items) == 0 {
		t.Fatal("empty walk")
	}
	return w.Items[0]
}

func assertHead(t *testing.T, it docketItem, state, wait, reason string) {
	t.Helper()
	if it.State != state || it.Wait != wait || !strings.Contains(it.Reason, reason) {
		t.Fatalf("head = %s/%q (%s), want %s/%q containing %q", it.State, it.Wait, it.Reason, state, wait, reason)
	}
}

// A pushed head with a green PR, through the heartbeat's own merge leg:
// waiting while CI, GitHub's mergeability, or a session or invocation on
// the run will move it; held when only the operator can.
func TestDocketWalkClassifiesGreenPushedHead(t *testing.T) {
	for _, tc := range []struct {
		name        string
		setup       func(t *testing.T, f *mergeFixture)
		ticks       int
		state, wait string
		reason      string
	}{
		{"first green tick", func(*testing.T, *mergeFixture) {}, 1, docketWaiting, waitMerge, "awaits merge of " + repairURL},
		{"merged on the second tick", func(*testing.T, *mergeFixture) {}, 2, docketWaiting, waitMerge, "PR is merged; the run settles on the next reconcile"},
		{"checks pending", func(_ *testing.T, f *mergeFixture) { f.gh.verdicts = []string{"SUCCESS", "IN_PROGRESS"} }, 2, docketWaiting, waitCI, "awaits CI on " + repairURL},
		{"mergeability not computed", func(_ *testing.T, f *mergeFixture) { f.gh.mergeable = "UNKNOWN" }, 2, docketWaiting, waitMerge, "has not computed"},
		{"open session", func(t *testing.T, f *mergeFixture) {
			gittest.Run(t, f.root, "branch", session.BranchName("moe", "fix-ci", "build"))
		}, 2, docketWaiting, waitMerge, "open session at build"},
		{"owner busy", func(t *testing.T, f *mergeFixture) {
			h, err := runowner.Acquire(f.root, "moe", "fix-ci")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { h.Release() })
		}, 2, docketWaiting, waitMerge, "owned by an active moe invocation"},
		{"GitHub refused", func(_ *testing.T, f *mergeFixture) {
			f.gh.mergeLands, f.gh.mergeErr = false, errors.New("base branch policy prohibits the merge")
		}, 2, docketHeld, "", "GitHub refused the merge"},
		{"conflict", func(_ *testing.T, f *mergeFixture) { f.gh.mergeable = "CONFLICTING" }, 2, docketHeld, "", "conflicts with its base"},
		{"draft", func(_ *testing.T, f *mergeFixture) { f.gh.draft = true }, 2, docketHeld, "", "PR is a draft"},
		{"head mismatch", func(_ *testing.T, f *mergeFixture) { f.gh.head = strings.Repeat("b", 40) }, 2, docketHeld, "", "is not the head MoE shipped"},
		{"operator merge hold", func(t *testing.T, f *mergeFixture) {
			t.Setenv("MOE_HOME", f.root)
			requireMergeControl(t, "hold-merge", "moe/fix-ci", "--reason", "not yet")
		}, 2, docketHeld, "", "automatic merge held — not yet"},
		{"control hold", func(t *testing.T, f *mergeFixture) {
			if _, err := runcontrol.Submit(f.root, "moe", "fix-ci", runcontrol.Request{ID: "h1", Kind: runcontrol.KindHandoff}); err != nil {
				t.Fatal(err)
			}
		}, 2, docketHeld, "", "held by the operator"},
		{"no passing checks", func(_ *testing.T, f *mergeFixture) { f.gh.verdicts = nil }, 2, docketHeld, "", "has no passing checks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMergeFixture(t)
			tc.setup(t, f)
			for range tc.ticks {
				f.tick(t)
			}
			assertHead(t, walkHead(t, f.root, f.gate), tc.state, tc.wait, tc.reason)
		})
	}
}

// A pushed head whose PR failed: next while a repair may claim it, waiting
// on its backoff or on a repair already running, held when it is
// exhausted, parked, or its PR cannot be read.
func TestDocketWalkClassifiesRedPushedHead(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	claim := func(t *testing.T, root, park string) {
		t.Helper()
		seedRepairClaim(t, root, "moe/fix-ci", run.CIRepairAttempt{ID: "c1", PR: repairURL, Head: "head-zero", Bounded: true, ClaimedAt: now}, now)
		settleRepairClaim(t, root, ciRepairClaim{id: "c1"}, park)
	}
	for _, tc := range []struct {
		name        string
		setup       func(t *testing.T, root string, p *ownedPRChecks)
		state, wait string
		reason      string
	}{
		{"repair due", func(*testing.T, string, *ownedPRChecks) {}, docketNext, "", ""},
		{"backoff", func(t *testing.T, root string, _ *ownedPRChecks) { claim(t, root, "") }, docketWaiting, waitCIRepair, "CI repair retry due at"},
		{"repair running in a session", func(t *testing.T, root string, _ *ownedPRChecks) {
			gittest.Run(t, root, "branch", session.BranchName("moe", "fix-ci", "build"))
		}, docketWaiting, waitCIRepair, "open session at build"},
		{"owner busy", func(t *testing.T, root string, _ *ownedPRChecks) {
			h, err := runowner.Acquire(root, "moe", "fix-ci")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { h.Release() })
		}, docketWaiting, waitCIRepair, "owned by an active moe invocation"},
		{"exhausted", func(t *testing.T, root string, _ *ownedPRChecks) {
			setRepairLimit(t, 1)
			claim(t, root, "")
		}, docketHeld, "", "automatic CI repair attempts used"},
		{"parked", func(t *testing.T, root string, _ *ownedPRChecks) { claim(t, root, "the agent gave up") }, docketHeld, "", "give it fresh input to retry"},
		{"control hold", func(t *testing.T, root string, _ *ownedPRChecks) { holdByOperator(t, root, "moe", "fix-ci") }, docketHeld, "", "held by the operator"},
		{"PR closed", func(_ *testing.T, _ string, p *ownedPRChecks) { p.State = "CLOSED" }, docketHeld, "", "PR is not open"},
		{"PR unreadable", func(_ *testing.T, _ string, p *ownedPRChecks) { p.Error = "offline" }, docketHeld, "", "PR is not open"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, p := pushedRepairFixture(t)
			setRepairClock(t, &now)
			tc.setup(t, root, &p)
			w := walkDocket(mustBoardScan(t, root), parseEntries(t, "- moe/fix-ci\n"), []ownedPRChecks{p})
			assertHead(t, w.Items[0], tc.state, tc.wait, tc.reason)
			if tc.name == "exhausted" && !w.Items[0].RepairExhausted {
				t.Fatalf("exhausted head lost RepairExhausted: %+v", w.Items[0])
			}
		})
	}
}

// A waiting head stops the docket exactly as a held one does: nothing
// below it is picked, and the summary says it waits rather than stopped.
func TestDocketWaitingHeadStopsTheDocket(t *testing.T) {
	f := newMergeFixture(t)
	if _, err := run.New(f.root, "moe", run.Options{ID: "later", Workflow: sdlcWorkflow, SeedDocs: map[string]string{"design": "# later\n"}}); err != nil {
		t.Fatal(err)
	}
	docketRuns(t, f.root, "moe/fix-ci", "moe/later")
	f.gh.verdicts = []string{"SUCCESS", "IN_PROGRESS"}
	f.tick(t)
	sc := mustBoardScan(t, f.root)
	doc, err := docket.Read(f.root)
	if err != nil {
		t.Fatal(err)
	}
	w := walkDocket(sc, doc.Entries, f.gate.docketTickPRs(sc))
	if w.Pick != -1 || w.Items[0].State != docketWaiting || w.Items[1].State != docketQueued || w.Items[1].Reason != "waits behind moe/fix-ci" {
		t.Fatalf("waiting head: pick %d, %+v", w.Pick, w.Items)
	}
	if got, want := w.Summary(), "waiting at moe/fix-ci: is pushed; awaits CI on "+repairURL; got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
	item := func(key, state, reason string) docketItem {
		p, s, _ := strings.Cut(key, "/")
		return docketItem{Entry: docket.Entry{Project: p, Slug: s}, State: state, Reason: reason}
	}
	held := docketWalk{Items: []docketItem{item("p/a", docketHeld, "is held — paused")}, Pick: -1}
	if got := held.Summary(); got != "stopped at p/a: is held — paused" {
		t.Fatalf("held summary = %q", got)
	}

	// `moe docket list` walks with live evidence and no merge leg: the
	// pending CI reads waiting there too, and the line says so.
	t.Setenv("MOE_HOME", f.root)
	var out bytes.Buffer
	if code := Run([]string{"docket", "list"}, &out, &out); code != 0 ||
		!strings.Contains(out.String(), "moe/fix-ci\twaiting — is pushed; awaits CI on "+repairURL) ||
		!strings.Contains(out.String(), "moe/later\tqueued — waits behind moe/fix-ci") ||
		!strings.Contains(out.String(), "waiting at moe/fix-ci") {
		t.Fatalf("docket list exit %d:\n%s", code, &out)
	}
}

// The heartbeat publishes the walk's reason for a held pushed head even
// when its CI verdict is empty (green, merge refused), so the Board can
// tell it from a wait; a waiting head publishes nothing beyond its CI, and
// its project decision is not held.
func TestHeartbeatPublishesHoldForHeldPushedHead(t *testing.T) {
	projects := func(t *testing.T, root string) []*project.Metadata {
		pj, err := project.Load(root, "moe")
		if err != nil {
			t.Fatal(err)
		}
		return []*project.Metadata{pj}
	}
	t.Run("held: conflict", func(t *testing.T) {
		f := newMergeFixture(t)
		f.gh.mergeable = "CONFLICTING"
		f.tick(t)
		sc := mustBoardScan(t, f.root)
		doc, _ := docket.Read(f.root)
		w := walkDocket(sc, doc.Entries, f.gate.docketTickPRs(sc))
		d := decisionFor(t, f.gate.projectDecisions(projects(t, f.root), w), "moe")
		if !d.Held || len(d.PRStates) != 1 {
			t.Fatalf("held head decision = %+v", d)
		}
		st := d.PRStates[0]
		if st.Run != "moe/fix-ci" || st.PR != repairURL || st.CI != "" || !strings.Contains(st.Hold, "conflicts with its base") {
			t.Fatalf("published state = %+v", st)
		}
	})
	t.Run("waiting: mergeability unknown", func(t *testing.T) {
		f := newMergeFixture(t)
		f.gh.mergeable = "UNKNOWN"
		f.tick(t)
		sc := mustBoardScan(t, f.root)
		doc, _ := docket.Read(f.root)
		w := walkDocket(sc, doc.Entries, f.gate.docketTickPRs(sc))
		for _, d := range f.gate.projectDecisions(projects(t, f.root), w) {
			if d.Project == "moe" && (d.Held || len(d.PRStates) != 0) {
				t.Fatalf("waiting head decision = %+v", d)
			}
		}
	})
}

// mergeHold names which of its holds clear by themselves.
func TestMergeHoldSelfClearing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *mergeFixture)
		waits bool
	}{
		{"mergeability unknown", func(_ *testing.T, f *mergeFixture) { f.gh.mergeable = "UNKNOWN" }, true},
		{"open session", func(t *testing.T, f *mergeFixture) {
			gittest.Run(t, f.root, "branch", session.BranchName("moe", "fix-ci", "build"))
		}, true},
		{"owner busy", func(t *testing.T, f *mergeFixture) {
			h, err := runowner.Acquire(f.root, "moe", "fix-ci")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { h.Release() })
		}, true},
		{"conflict", func(_ *testing.T, f *mergeFixture) { f.gh.mergeable = "CONFLICTING" }, false},
		{"draft", func(_ *testing.T, f *mergeFixture) { f.gh.draft = true }, false},
		{"operator merge hold", func(t *testing.T, f *mergeFixture) {
			t.Setenv("MOE_HOME", f.root)
			requireMergeControl(t, "hold-merge", "moe/fix-ci", "--reason", "not yet")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMergeFixture(t)
			tc.setup(t, f)
			p := gatherPRChecks("moe/fix-ci", repairURL)
			hold, waits := mergeHold(mustBoardScan(t, f.root), p, nil)
			if hold == "" || waits != tc.waits {
				t.Fatalf("mergeHold = %q, waits %v; want a hold, waits %v", hold, waits, tc.waits)
			}
		})
	}
}

// The Board walks without PR evidence and reads a pushed head through the
// heartbeat's last fresh tick. The screenshot case: CI pending reads
// Waiting for CI, never Needs you · stuck.
func TestBoardDocketReadsPushedHeadFromTheTick(t *testing.T) {
	const url = "https://example.com/pr/42"
	for _, tc := range []struct {
		name  string
		age   time.Duration
		state *serve.PRState
		want  []string
		omit  []string
		stage string
	}{
		{"CI pending", time.Minute, &serve.PRState{Run: "tele/fix-it", PR: url, CI: serve.PRCIPending},
			[]string{`>Waiting</span>`, `>for CI</span>`, "it is pushed; awaits CI on " + url}, []string{"Needs you", "stuck"}, "awaiting CI"},
		{"CI failed", time.Minute, &serve.PRState{Run: "tele/fix-it", PR: url, CI: serve.PRCIFailed},
			[]string{`>Waiting</span>`, `>for CI repair</span>`}, []string{"Needs you", "stuck"}, "CI failed"},
		{"held by the tick", time.Minute, &serve.PRState{Run: "tele/fix-it", PR: url, CI: serve.PRCIFailed, RepairExhausted: true, Hold: "is pushed; waiting for operator input — 3 of 3 automatic CI repair attempts used"},
			[]string{`>Needs you</span>`, `>stuck</span>`, "it is pushed; waiting for operator input — 3 of 3"}, []string{`>Waiting</span>`}, "waiting for operator input"},
		{"held, green", time.Minute, &serve.PRState{Run: "tele/fix-it", PR: url, Hold: "is pushed; " + url + " is not merged: PR conflicts with its base; a fresh push rebases it"},
			[]string{`>Needs you</span>`, `>stuck</span>`, "PR conflicts with its base"}, []string{`>Waiting</span>`}, "awaiting merge"},
		{"aged out", 11 * time.Minute, &serve.PRState{Run: "tele/fix-it", PR: url, Hold: "is pushed; stale"},
			[]string{`>Waiting</span>`, `>for merge</span>`}, []string{"Needs you", "stale"}, "awaiting merge"},
		{"other PR", time.Minute, &serve.PRState{Run: "tele/fix-it", PR: "https://example.com/pr/41", Hold: "is pushed; old PR"},
			[]string{`>Waiting</span>`, `>for merge</span>`}, []string{"Needs you", "old PR"}, "awaiting merge"},
		{"no serve", 0, nil,
			[]string{`>Waiting</span>`, `>for merge</span>`}, []string{"Needs you"}, "awaiting merge"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newMoeHome(t)
			seedPushedPR(t, root)
			trailerstest.SeedRun(t, root, "tele", "later", "sdlc", run.StatusInProgress)
			docketRuns(t, root, "tele/fix-it", "tele/later")
			if tc.state != nil {
				seedServeSnapshot(t, root, time.Now().Add(-tc.age), *tc.state)
			}
			h := serveQuotaWaitTestHandler(t, root)
			row := quotaDocketRow(quotaPage(t, h, "/"), "tele/fix-it")
			quotaContains(t, row, append(tc.want, "sdlc:"+tc.stage)...)
			quotaOmits(t, row, tc.omit...)
			// The row's PR number links to the recorded PR in a new tab:
			// beside the slug on the Docket, with no note left holding it,
			// and in the run page's header where it was. No row counts the
			// queue behind the head.
			quotaContains(t, row, `<a class="slug" href="/run/tele/fix-it">tele/fix-it</a><span class="run-card-acts"><span data-copy="tele/fix-it" data-copy-label="Copy run slug"></span></span><a class="docket-pr" href="`+url+`"`+md.ExternalAttrs+`>#42</a></span>`)
			quotaOmits(t, row, `class="note"`)
			if line := quotaStatusLine(quotaPage(t, h, "/run/tele/fix-it")); !strings.Contains(line, ` · <a href="`+url+`"`+md.ExternalAttrs+`>#42</a>`) {
				t.Errorf("run header has no PR link:\n%s", line)
			}
			quotaOmits(t, quotaPage(t, h, "/"), "queued behind it", "First on the docket")
		})
	}
}

// The Docket sets each run's PR beside its slug, ranked or not, on the
// page and on its live refresh: one link, opening in a new tab, the
// workspace label left as the row's note, no PR-only note and no queue
// sentence, with ranks, states and controls as they were, through a
// reorder.
func TestBoardDocketSetsThePRBesideTheSlug(t *testing.T) {
	const pr, side = "https://example.com/pr/42", "https://example.com/pr/43"
	root := newMoeHome(t)
	seedPushedPR(t, root)
	m, err := run.Load(root, "tele", "fix-it")
	if err != nil {
		t.Fatal(err)
	}
	m.Workspace = "ws"
	if err := run.Save(root, m); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", filepath.Join(run.Dir("tele", "fix-it"), "run.json"))
	gittest.Run(t, root, "commit", "-q", "-m", "workspace")
	trailerstest.SeedRun(t, root, "tele", "side", "sdlc", run.StatusPushed)
	trailerstest.CommitTrailer(t, root, "push: side",
		"MoE-Run: side\nMoE-Project: tele\nMoE-PR: "+side, time.Now().UTC().Add(-24*time.Hour))
	trailerstest.SeedRun(t, root, "tele", "later", "sdlc", run.StatusInProgress)
	trailerstest.SeedRun(t, root, "tele", "third", "sdlc", run.StatusInProgress)
	docketRuns(t, root, "tele/fix-it", "tele/later", "tele/third")

	// Off the docket and unowned, the run is in the Backlog, which keeps
	// its PR in the note.
	backlog := htmlBetween(quotaPage(t, serveQuotaWaitTestHandler(t, root), "/"), `id="backlog"`, "</section>")
	quotaContains(t, backlog, `<p class="note"><a href="`+side+`"`+md.ExternalAttrs+`>#43</a></p>`)
	quotaOmits(t, backlog, "docket-pr")
	// An invocation owning it puts it among the Docket's unranked runs.
	owner, err := runowner.Acquire(root, "tele", "side")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.Release() })
	h := serveQuotaWaitTestHandler(t, root)

	check := func(path string, order ...string) {
		t.Helper()
		page := quotaPage(t, h, path)
		quotaOmits(t, page, "queued behind it", "First on the docket")
		head := quotaDocketRow(page, "tele/fix-it")
		quotaContains(t, head,
			`<span class="run-card-pos">1</span>`,
			`<span class="run-card-name"><a class="slug" href="/run/tele/fix-it">tele/fix-it</a><span class="run-card-acts"><span data-copy="tele/fix-it" data-copy-label="Copy run slug"></span></span><a class="docket-pr" href="`+pr+`"`+md.ExternalAttrs+`>#42</a></span>`,
			`<p class="note">@ws</p>`,
			`>Waiting</span>`, `>for merge</span>`, "sdlc:awaiting merge",
			`aria-label="Undocket tele/fix-it"`)
		if n := strings.Count(head, "#42"); n != 1 {
			t.Errorf("%s: head row shows #42 %d times:\n%s", path, n, head)
		}
		for i, ref := range order {
			row := quotaDocketRow(page, ref)
			quotaContains(t, row, `<span class="run-card-pos">`+string(rune('2'+i))+`</span>`,
				`<span class="run-card-name"><a class="slug" href="/run/`+ref+`">`+ref+`</a><span class="run-card-acts"><span data-copy="`+ref+`" data-copy-label="Copy run slug"></span></span></span>`,
				`>Queued</span>`, `aria-label="Undocket `+ref+`"`)
			quotaOmits(t, row, "docket-pr", `class="note"`)
		}
		other := htmlBetween(page, `data-docket-add="tele/side"`, "</li>")
		quotaContains(t, other, `<span class="run-card-pos" title=`,
			`<span class="run-card-name"><a class="slug" href="/run/tele/side">tele/side</a><span class="run-card-acts"><span data-copy="tele/side" data-copy-label="Copy run slug"></span><button class="icon-btn" type="button" data-run-menu aria-haspopup="true" aria-expanded="false" aria-label="Actions for tele/side">⋯</button></span><a class="docket-pr" href="`+side+`"`+md.ExternalAttrs+`>#43</a></span>`,
			"sdlc:awaiting merge")
		quotaOmits(t, other, `class="note"`)
		if n := strings.Count(page, md.ExternalAttrs); n != 2 {
			t.Errorf("%s: %d external links on the Board, want the two PRs", path, n)
		}
	}
	check("/", "tele/later", "tele/third")
	check("/?live=1", "tele/later", "tele/third")

	doc, err := docket.Read(root)
	if err != nil {
		t.Fatal(err)
	}
	res := do(t, h, http.MethodPost, "/docket", url.Values{
		"hash": {doc.Hash}, "action": {"move"}, "ref": {"tele/third"}, "before": {"tele/later"},
	})
	if res.Code != http.StatusSeeOther {
		t.Fatalf("move: %d %s", res.Code, res.Body.String())
	}
	check("/?live=1", "tele/third", "tele/later")
	check("/", "tele/third", "tele/later")

	// The run page's header keeps the PR in its note, with the workspace.
	quotaContains(t, quotaStatusLine(quotaPage(t, h, "/run/tele/fix-it")), ` · <a href="`+pr+`"`+md.ExternalAttrs+`>#42</a> @ws`)
}
