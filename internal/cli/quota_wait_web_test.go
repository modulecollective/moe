package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runsock"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/stylesheet"
)

func serveQuotaWaitTestHandler(t *testing.T, root string) http.Handler {
	t.Helper()
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	return srv.Handler()
}

func quotaPage(t *testing.T, h http.Handler, path string) string {
	t.Helper()
	rr := do(t, h, http.MethodGet, path, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

func quotaStatusLine(page string) string {
	return htmlBetween(page, `id="run-statusline" data-live>`, "</p>")
}

func quotaDocketRow(page, key string) string {
	return htmlBetween(page, `data-ref="`+key+`"`, "</li>")
}

func quotaContains(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, part := range want {
		if !strings.Contains(text, part) {
			t.Errorf("missing %q in %s", part, text)
		}
	}
}

func quotaOmits(t *testing.T, text string, unwanted ...string) {
	t.Helper()
	for _, part := range unwanted {
		if strings.Contains(text, part) {
			t.Errorf("unexpected %q in %s", part, text)
		}
	}
}

func recordWebQuotaWait(t *testing.T, root, slug, backend, stage string, due time.Time) {
	t.Helper()
	defer withRideMode(rideDynamic)()
	q := docketQuota{root: root}
	deferral := quotaDeferral{
		target:  run.QuotaTarget{Project: "moe", Run: slug, Stage: stage, Backend: backend, Reason: "provider diagnostic"},
		retryAt: due,
	}
	if err := q.record(deferral, io.Discard); err != nil {
		t.Fatal(err)
	}
}

type quotaEventRecorder struct {
	*httptest.ResponseRecorder
	flushes chan string
}

func (r *quotaEventRecorder) Flush() {
	r.flushes <- r.Body.String()
}

func TestServeQuotaWaitExpiresAtDeadline(t *testing.T) {
	const slug = "push-prompt-states-wrong-ship-order"
	const key = "moe/" + slug
	const page = "/run/" + key
	const second, third = "update-model-prices-2026-12-08", "readme-update-2026-12-08"
	root := spawnFixture(t)
	t.Setenv("MOE_FORCE_AGENT", "")
	gittest.WriteAndCommit(t, root, stylesheet.FileName, "sdlc {agent:claude;}", "select Claude for SDLC")
	groomFixture(t, root, slug, second, third)
	commitDesignTurn(t, root, "moe", slug, readyDesign, time.Now())
	// A stale docket entry must not count as head or as a follower.
	docketRuns(t, root, "moe/gone", key, "moe/"+second, "moe/"+third)
	due := time.Date(2026, time.December, 8, 19, 40, 4, 815348000, time.UTC)
	recordWebQuotaWait(t, root, slug, "claude", "build", due)
	recordWebQuotaWait(t, root, second, "claude", "design", due.Add(time.Hour))
	head := gittest.HeadSHA(t, root)

	local := time.Local
	time.Local = time.FixedZone("PST", -8*60*60)
	t.Cleanup(func() { time.Local = local })
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(due) - time.Nanosecond)
		h := serveQuotaWaitTestHandler(t, root)
		board := quotaPage(t, h, "/")
		const detail = `class="status-detail">Claude build · Earliest retry Dec 8, 11:40:04 PST</span>`
		first := quotaDocketRow(board, key)
		status := quotaStatusLine(quotaPage(t, h, page))
		for _, text := range []string{first, status} {
			quotaContains(t, text, `class="status-label">Waiting for quota</span>`, detail, "sdlc:design")
			quotaOmits(t, text, "Needs you", "stuck", "provider diagnostic")
		}
		quotaContains(t, first, `class="run-card-pos">2</span>`)
		quotaOmits(t, board, "queued behind it", "First on the docket")
		for i, follower := range []string{second, third} {
			row := quotaDocketRow(board, "moe/"+follower)
			quotaContains(t, row, fmt.Sprintf(`class="run-card-pos">%d</span>`, i+3), `class="status-label">Queued</span>`)
			quotaOmits(t, row, "Earliest retry", "First on the docket")
		}
		t.Log("GET / and GET " + page + " before NotBefore: Waiting for quota, Claude build · Earliest retry Dec 8, 11:40:04 PST, sdlc:design. Docket ranks 2/3/4, Queued below the head, no queue sentence.")

		ctx, cancel := context.WithCancel(context.Background())
		stream := &quotaEventRecorder{httptest.NewRecorder(), make(chan string, 2)}
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(stream, httptest.NewRequest(http.MethodGet, "/events", nil).WithContext(ctx))
		}()
		defer func() { cancel(); <-done }()
		synctest.Wait() // The connected stream has sampled the active wait.
		select {
		case connected := <-stream.flushes:
			quotaContains(t, connected, ": connected")
			quotaOmits(t, connected, "event: board")
		default:
			t.Fatal("GET /events did not connect")
		}

		// Both requests reuse the Board snapshot within its cache lifetime.
		for i := range 2 {
			time.Sleep(time.Nanosecond)
			board = quotaPage(t, h, "/?live=1")
			first = quotaDocketRow(board, key)
			status = quotaStatusLine(quotaPage(t, h, page+"?live=1"))
			quotaContains(t, first, `class="status-label">Next</span>`)
			quotaContains(t, status, `class="status-label">Stopped</span>`, "sdlc:design")
			quotaOmits(t, first, "Waiting for quota", "Earliest retry", "queued behind it")
			quotaOmits(t, status, "Waiting for quota", "Earliest retry")
			if got := gittest.HeadSHA(t, root); got != head {
				t.Fatalf("GETs changed journal HEAD: %s -> %s", head, got)
			}
			t.Logf("GET /?live=1 and GET %s?live=1 at NotBefore + %dns: Next on the Board, Stopped on the run page, journal HEAD unchanged.", page, i)
		}
		select {
		case sample := <-stream.flushes:
			quotaContains(t, sample, "event: board\ndata: \n\n")
			if now := time.Now(); !now.Truncate(time.Minute).Equal(due.Truncate(time.Minute)) || gittest.HeadSHA(t, root) != head {
				t.Fatalf("refresh requires a same-minute, same-HEAD sample, got %s", now)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("GET /events did not announce the expired wait")
		}
		t.Log("GET /events published event: board within the same clock minute and at the same journal HEAD.")
	})
}

func TestServeQuotaWaitReordersAndResolves(t *testing.T) {
	root := walkBoard(t)
	t.Setenv("MOE_FORCE_AGENT", "")
	gittest.WriteAndCommit(t, root, stylesheet.FileName, "sdlc.design {agent:codex;}", "select Codex for design")
	docketRuns(t, root, "moe/a", "moe/b")
	due := time.Now().Add(time.Hour)
	recordWebQuotaWait(t, root, "a", "codex", "design", due)
	h := serveQuotaWaitTestHandler(t, root)
	board := quotaPage(t, h, "/")
	quotaContains(t, quotaDocketRow(board, "moe/a"), "Codex design")
	quotaContains(t, quotaDocketRow(board, "moe/b"), `class="run-card-pos">2</span>`, `>Queued</span>`)
	quotaOmits(t, board, "queued behind it", "First on the docket")

	edit := func(action, ref, before string) {
		t.Helper()
		doc, err := docket.Read(root)
		if err != nil {
			t.Fatal(err)
		}
		res := do(t, h, http.MethodPost, "/docket", url.Values{
			"hash": {doc.Hash}, "action": {action}, "ref": {ref}, "before": {before},
		})
		if res.Code != http.StatusSeeOther || res.Header().Get("Location") != "/" {
			t.Fatalf("%s %s: %d %s %s", action, ref, res.Code, res.Header().Get("Location"), res.Body.String())
		}
	}
	edit("move", "moe/a", "")
	board = quotaPage(t, h, "/?live=1")
	quotaContains(t, quotaDocketRow(board, "moe/b"), `class="run-card-pos">1</span>`, `>Next</span>`)
	quotaContains(t, quotaDocketRow(board, "moe/a"), `class="run-card-pos">2</span>`, `>Queued</span>`)
	quotaOmits(t, board, "queued behind it", "Earliest retry")
	quotaContains(t, quotaStatusLine(quotaPage(t, h, "/run/moe/a")), "Waiting for quota")

	edit("rm", "moe/b", "")
	first := quotaDocketRow(quotaPage(t, h, "/"), "moe/a")
	quotaContains(t, first, "Waiting for quota")
	quotaOmits(t, first, "queued behind it")

	edit("rm", "moe/a", "")
	parked := htmlBetween(quotaPage(t, h, "/"), `class="slug" href="/run/moe/a"`, "</li>")
	parkedStatus := quotaStatusLine(quotaPage(t, h, "/run/moe/a"))
	for _, text := range []string{parked, parkedStatus} {
		quotaContains(t, text, `>Parked</span>`, "Waiting for quota · Codex design · Earliest retry")
	}
	quotaOmits(t, quotaStatusLine(quotaPage(t, h, "/run/moe/b")), "Waiting for quota", "Earliest retry")
	t.Log("POST /docket move and rm: former head shows Queued, lone head has no follower count, and removal shows Parked with the retry on the Board and run page.")

	retry := mustBoardScan(t, root).idx.QuotaRetries["moe/a"]
	block, err := quotaRetryTrailer(run.QuotaRetry{Project: "moe", Resolves: map[string]string{"moe/a": retry.Fingerprint()}})
	if err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "Resolve quota retry\n\n"+block.String())
	edit("add", "moe/a", "")
	quotaContains(t, quotaDocketRow(quotaPage(t, h, "/"), "moe/a"), `>Next</span>`)
	quotaOmits(t, quotaStatusLine(quotaPage(t, h, "/run/moe/a")), "Waiting for quota", "Earliest retry")
	t.Log("GET / and GET /run/moe/a after the resolution trailer: Next and ordinary run status.")

	recordWebQuotaWait(t, root, "a", "codex", "design", time.Now())
	quotaContains(t, quotaDocketRow(quotaPage(t, h, "/"), "moe/a"), `>Next</span>`)
	quotaOmits(t, quotaStatusLine(quotaPage(t, h, "/run/moe/a")), "Waiting for quota", "Earliest retry")
	t.Log("An unknown-reset record due at observation time leaves the Board head Next and the run page at its ordinary status.")

	recordWebQuotaWait(t, root, "a", "", "", due)
	fresh := serveQuotaWaitTestHandler(t, root)
	quotaContains(t, quotaDocketRow(quotaPage(t, fresh, "/"), "moe/a"), `>Next</span>`)
	quotaOmits(t, quotaStatusLine(quotaPage(t, fresh, "/run/moe/a")), "Waiting for quota", "Earliest retry")
	t.Log("A future record with missing target fields leaves the Board head Next and the run page at its ordinary status.")

	recordWebQuotaWait(t, root, "a", "codex", "design", due)
	fresh = serveQuotaWaitTestHandler(t, root)
	quotaContains(t, quotaDocketRow(quotaPage(t, fresh, "/"), "moe/a"), "Waiting for quota")
	close := do(t, fresh, http.MethodPost, "/run/moe/a/close", nil)
	if close.Code != http.StatusSeeOther {
		t.Fatalf("POST close: %d %s", close.Code, close.Body.String())
	}
	quotaContains(t, quotaStatusLine(quotaPage(t, fresh, "/run/moe/a")), `>Closed</span>`)
	quotaOmits(t, quotaPage(t, fresh, "/"), "Earliest retry")
	t.Log("POST close on a head with a matching retry renders Closed with no retry on either surface.")
}

func TestServeQuotaWaitKeepsBlockedGate(t *testing.T) {
	root := walkBoard(t)
	t.Setenv("MOE_FORCE_AGENT", "")
	gittest.WriteAndCommit(t, root, stylesheet.FileName, "sdlc.design {agent:claude;}", "select Claude for design")
	docketRuns(t, root, "moe/a")
	blocked := strings.Replace(readyDesign, `"ready"`, `"blocked"`, 1)
	commitDesignTurn(t, root, "moe", "a", blocked, time.Now())
	for _, recordRetry := range []bool{false, true} {
		if recordRetry {
			recordWebQuotaWait(t, root, "a", "claude", "design", time.Now().Add(time.Hour))
		}
		h := serveQuotaWaitTestHandler(t, root)
		row := quotaDocketRow(quotaPage(t, h, "/"), "moe/a")
		quotaContains(t, row, `>Needs you</span>`, `>stuck</span>`, `>Blocked</span>`)
		quotaOmits(t, row, "Waiting for quota")
		status := quotaStatusLine(quotaPage(t, h, "/run/moe/a"))
		quotaContains(t, status, `>Blocked</span>`)
		quotaOmits(t, status, "Waiting for quota")
	}
	t.Log("GET / and GET /run/moe/a preserve a real blocked gate, both with and without a future retry. The Board retains Needs you · stuck.")
}

func TestServeQuotaWaitKeepsRunControls(t *testing.T) {
	root, _ := controlFixture(t)
	t.Setenv("MOE_FORCE_AGENT", "")
	gittest.WriteAndCommit(t, root, stylesheet.FileName, "sdlc.design {agent:claude;}", "select Claude for design")
	const key = "moe/change-auth"
	const page = "/run/" + key
	docketRuns(t, root, key)
	if _, err := input.AskSpentReview(root, "moe", "change-auth", "Which store?", ""); err != nil {
		t.Fatal(err)
	}
	recordWebQuotaWait(t, root, "change-auth", "claude", "design", time.Now().Add(time.Hour))
	h := serveQuotaWaitTestHandler(t, root)
	quotaContains(t, quotaDocketRow(quotaPage(t, h, "/"), key), "Waiting for input", "Waiting for quota")
	runPage := quotaPage(t, h, page)
	quotaContains(t, quotaStatusLine(runPage), "Waiting for input", "Waiting for quota")
	quotaContains(t, runPage, "Which store?", `action="/run/moe/change-auth/input"`, `name="text"`)
	t.Log("GET / and GET " + page + ": Waiting for input survives alongside quota, with the open question and answer field.")

	post := func(action string, revision string) {
		t.Helper()
		rr := do(t, h, http.MethodPost, page+"/control", url.Values{
			"action": {action}, "id": {"test-" + action}, "revision": {revision},
		})
		if rr.Code != http.StatusSeeOther {
			t.Fatalf("POST %s: %d %s", action, rr.Code, rr.Body.String())
		}
	}
	post("pause", "0")
	runPage = quotaPage(t, h, page)
	for _, text := range []string{quotaDocketRow(quotaPage(t, h, "/"), key), quotaStatusLine(runPage)} {
		quotaContains(t, text, `>Needs you</span>`, `>paused</span>`, "Waiting for input")
		quotaOmits(t, text, "Earliest retry", "stuck")
	}
	quotaContains(t, runPage, `value="resume"`, ">Resume<")
	post("resume", "1")
	quotaContains(t, quotaStatusLine(quotaPage(t, h, page)), "Waiting for quota")
	t.Log("POST pause and resume: both surfaces showed Needs you · paused, the run page offered Resume, and releasing the hold restored Waiting for quota.")

	// Use another server to read the new runtime state without inheriting
	// the previous request's Board cache.
	ownForTest(t, root)
	publishRun(root, "moe", "change-auth", func(s *runsock.Status) {
		s.Phase, s.Stage, s.Agent = runsock.PhaseRunning, "build", "codex"
		s.Interactive = true
	})
	h = serveQuotaWaitTestHandler(t, root)
	for _, text := range []string{quotaDocketRow(quotaPage(t, h, "/"), key), quotaStatusLine(quotaPage(t, h, page))} {
		quotaContains(t, text, `>Running</span>`, "by operator", "sdlc:build")
		quotaOmits(t, text, "Waiting for quota", "Earliest retry")
	}
	t.Log("GET / and GET " + page + " with a live run endpoint: Running by operator, sdlc:build.")
}

func TestServeQuotaWaitMatchesPendingSelection(t *testing.T) {
	root := walkBoard(t)
	t.Setenv("MOE_FORCE_AGENT", "")
	groomFixture(t, root, "parked")
	gittest.WriteAndCommit(t, root, stylesheet.FileName, "sdlc.design {agent:codex;} sdlc.build {agent:claude;model-claude:build-x;}", "select different design and build agents")
	for _, slug := range []string{"a", "parked"} {
		commitDesignTurn(t, root, "moe", slug, readyDesign, time.Now())
	}
	docketRuns(t, root, "moe/a", "moe/b")
	due := time.Now().Add(time.Hour).UTC()
	target := run.QuotaTarget{Project: "moe", Run: "a", Stage: "build", Backend: "claude", Model: "build-x"}
	block, err := quotaRetryTrailer(run.QuotaRetry{
		Project: "moe", Token: "moe/a", NotBefore: due,
		Targets: []run.QuotaTarget{{Project: "moe", Run: "a", Stage: "design", Backend: "codex"}, target},
	})
	if err != nil {
		t.Fatal(err)
	}
	block.Run, block.Project, block.Consent = "a", "moe", rideDynamic.String()
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "Record aggregate quota retry\n\n"+block.String())
	parkedTarget := target
	parkedTarget.Run = "parked"
	restore := withRideMode(rideDynamic)
	err = (&docketQuota{root: root}).record(quotaDeferral{target: parkedTarget, retryAt: due}, io.Discard)
	restore()
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		h := serveQuotaWaitTestHandler(t, root)
		check := func(waiting bool) {
			t.Helper()
			before := gittest.HeadSHA(t, root)
			board := quotaPage(t, h, "/?live=1")
			head := quotaDocketRow(board, "moe/a")
			follower := quotaDocketRow(board, "moe/b")
			runHeader := quotaStatusLine(quotaPage(t, h, "/run/moe/a?live=1"))
			parkedRow := htmlBetween(board, `class="slug" href="/run/moe/parked"`, "</li>")
			parkedHeader := quotaStatusLine(quotaPage(t, h, "/run/moe/parked?live=1"))
			quotaContains(t, follower, `>Queued</span>`)
			quotaOmits(t, follower, "Earliest retry")
			for _, text := range []string{parkedRow, parkedHeader} {
				quotaContains(t, text, `>Parked</span>`)
			}
			if waiting {
				for _, text := range []string{head, runHeader, parkedRow, parkedHeader} {
					quotaContains(t, text, "Waiting for quota", "Claude build · Earliest retry")
					quotaOmits(t, text, "Codex design")
				}
				quotaOmits(t, board, "queued behind it", "First on the docket")
			} else {
				quotaContains(t, head, `>Next</span>`)
				quotaContains(t, runHeader, `>Stopped</span>`)
				for _, text := range []string{head, runHeader, parkedRow, parkedHeader} {
					quotaOmits(t, text, "Waiting for quota", "Earliest retry", "queued behind it")
				}
			}
			statuses, err := serveRunStatuses(root, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"moe/a", "moe/parked"} {
				if got := statuses[key].QuotaWaiting; got != waiting {
					t.Errorf("%s: sampler QuotaWaiting = %v, want %v", key, got, waiting)
				}
			}
			diagnosis, err := diagnoseRun(t.Context(), root, runTargetRequest{Project: "moe", Run: "a"})
			if err != nil || len(diagnosis.Quota) != 1 || !diagnosis.Quota[0].NotBefore.Equal(due) ||
				len(diagnosis.Quota[0].Targets) != 2 || diagnosis.Quota[0].Targets[1] != target || diagnosis.Stage != "design" {
				t.Fatalf("saved retry and unadvanced design changed: %+v, %v", diagnosis, err)
			}
			if got := gittest.HeadSHA(t, root); got != before {
				t.Fatalf("status reads changed journal HEAD: %s -> %s", before, got)
			}
		}

		check(true)
		t.Log("Before the override, GET / and both run headers show Claude build quota; the first stored target was Codex design and the follower shows Queued.")
		ctx, cancel := context.WithCancel(context.Background())
		stream := &quotaEventRecorder{httptest.NewRecorder(), make(chan string, 2)}
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(stream, httptest.NewRequest(http.MethodGet, "/events", nil).WithContext(ctx))
		}()
		defer func() { cancel(); <-done }()
		select {
		case connected := <-stream.flushes:
			quotaContains(t, connected, ": connected")
		case <-time.After(3 * time.Second):
			t.Fatal("GET /events did not connect")
		}
		synctest.Wait()
		for _, backend := range []string{"codex", "claude"} {
			if _, err := overrides.SetAgent(root, backend, nil); err != nil {
				t.Fatal(err)
			}
			select {
			case sample := <-stream.flushes:
				quotaContains(t, sample, "event: board\ndata: \n\n")
			case <-time.After(3 * time.Second):
				t.Fatalf("GET /events did not announce the %s override", backend)
			}
			check(backend == "claude")
			t.Logf("After the %s override and Board event, the same server rendered the matching wait state. The sampler agreed and diagnosis retained the original retry.", backend)
		}
	})
}

func TestServeQuotaWaitMatchesPushedRepairSelection(t *testing.T) {
	root, _ := pushedRepairFixture(t)
	t.Setenv("MOE_FORCE_AGENT", "")
	gittest.WriteAndCommit(t, root, stylesheet.FileName, "sdlc.build {agent:claude;}", "select Claude for repair build")
	recordWebQuotaWait(t, root, "fix-ci", "claude", "build", time.Now().Add(time.Hour))

	const key = "moe/fix-ci"
	for _, backend := range []string{"claude", "codex", "claude"} {
		if _, err := overrides.SetAgent(root, backend, nil); err != nil {
			t.Fatal(err)
		}
		h := serveQuotaWaitTestHandler(t, root)
		boardRow := quotaDocketRow(quotaPage(t, h, "/"), key)
		runHeader := quotaStatusLine(quotaPage(t, h, "/run/"+key))
		waiting := backend == "claude"
		if waiting {
			for _, text := range []string{boardRow, runHeader} {
				quotaContains(t, text, "Waiting for quota", "Claude build · Earliest retry")
			}
		} else {
			quotaContains(t, boardRow, `>Waiting</span>`, `>for merge</span>`, "is pushed; awaits merge")
			quotaContains(t, runHeader, `>Pushed</span>`)
			for _, text := range []string{boardRow, runHeader} {
				quotaOmits(t, text, "Waiting for quota", "Earliest retry")
			}
		}
		statuses, err := serveRunStatuses(root, "moe")
		if err != nil || statuses[key].QuotaWaiting != waiting {
			t.Fatalf("pushed repair with %s: statuses = %+v, err = %v", backend, statuses, err)
		}
		t.Logf("Pushed repair with %s: GET / and GET /run/%s show matching quota wait = %v, as does the sampler.", backend, key, waiting)
	}
}
