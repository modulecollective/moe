package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/serve"
)

// The run page's Reopen, driven through the production serveOptions on a
// disarmed server: the same callback wiring `moe serve` uses, against a
// real journal.

func reopenServer(t *testing.T, root string) http.Handler {
	t.Helper()
	opts := serveOptions(root, io.Discard, io.Discard)
	if opts.Dynamic {
		t.Fatal("serveOptions armed the server; the reopen must work disarmed")
	}
	srv, err := serve.New(opts)
	if err != nil {
		t.Fatalf("serve.New: %v", err)
	}
	return srv.Handler()
}

var reopenRevisionRE = regexp.MustCompile(`action="(/run/[^"]+/reopen)" data-slot="reopen"><input type="hidden" name="successors" value="([0-9a-f]+)">`)

// reopenForm reads the run page and returns its Reopen form's revision, or
// "" when the page offers no Reopen.
func reopenForm(t *testing.T, h http.Handler, ref string) (string, string) {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/run/"+ref, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", ref, rr.Code, rr.Body.String())
	}
	m := reopenRevisionRE.FindStringSubmatch(rr.Body.String())
	if m == nil {
		return "", rr.Body.String()
	}
	if m[1] != "/run/"+ref+"/reopen" {
		t.Fatalf("Reopen posts to %s", m[1])
	}
	return m[2], rr.Body.String()
}

func postReopen(t *testing.T, h http.Handler, ref, revision string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{}
	if revision != "" {
		form.Set("successors", revision)
	}
	req := httptest.NewRequest("POST", "/run/"+ref+"/reopen", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func runCount(t *testing.T, root, projectID string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "projects", projectID, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func journalHead(t *testing.T, root string) string {
	t.Helper()
	head, err := git.HEAD(root)
	if err != nil {
		t.Fatal(err)
	}
	return head
}

// Reopen on a closed run opens one parked successor linked to it, with
// the prior's settings and design, redirects to it, and leaves the prior
// and everything else alone. A replayed form and a form a CLI reopen
// overtook are refused; a fresh page reopens again under the next name.
func TestServeReopenClosedRunOpensOneParkedSuccessor(t *testing.T) {
	const design = "# Carry me\n\n## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n\nThe rest of the design.\n"
	root := seedClosedSDLCRunWithFields(t, "tele", "fix-it", design, func(md *run.Metadata) {
		md.Agent, md.Workspace, md.Intent = "codex", "dev", "tele/steady"
	})
	h := reopenServer(t, root)

	revision, page := reopenForm(t, h, "tele/fix-it")
	if revision == "" {
		t.Fatalf("closed sdlc run offers no Reopen:\n%s", page)
	}
	if strings.Contains(page, `data-slot="close"`) || !strings.Contains(page, "Open a new parked run from this design. This run stays in Closed.") {
		t.Fatalf("closed run's last action should be Reopen with its explanation:\n%s", page)
	}
	before := runCount(t, root, "tele")

	rr := postReopen(t, h, "tele/fix-it", revision)
	successor := "fix-it-" + todayDateSuffix()
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/run/tele/"+successor {
		t.Fatalf("POST = %d Location=%q body=%s", rr.Code, rr.Header().Get("Location"), rr.Body.String())
	}
	next, err := run.Load(root, "tele", successor)
	if err != nil {
		t.Fatal(err)
	}
	if next.Status != run.StatusInProgress || next.Workflow != sdlcWorkflow || next.ReopenOf != "fix-it" ||
		next.Agent != "codex" || next.Workspace != "dev" || next.Intent != "tele/steady" {
		t.Fatalf("successor = %+v", next)
	}
	body, err := os.ReadFile(filepath.Join(root, run.ContentPath("tele", successor, "design")))
	if err != nil || string(body) != design {
		t.Fatalf("successor design = %q, %v; want the prior's bytes", body, err)
	}
	if prior, err := run.Load(root, "tele", "fix-it"); err != nil || prior.Status != run.StatusClosed {
		t.Fatalf("prior = %+v, %v; want it left closed", prior, err)
	}
	msg := gittest.Output(t, root, "log", "-1", "--format=%B")
	if !strings.Contains(msg, "MoE-Reopen-Of: fix-it") {
		t.Fatalf("open commit lacks the reopen trailer:\n%s", msg)
	}
	if runCount(t, root, "tele") != before+1 {
		t.Fatal("want exactly one new run")
	}
	if sandbox.Exists(root, "tele", successor) {
		t.Fatal("a web reopen must not provision a clone")
	}
	if b, _ := os.ReadFile(filepath.Join(root, docket.FileName)); strings.Contains(string(b), successor) {
		t.Fatal("a web reopen must not docket the successor")
	}
	if dirty := gittest.Output(t, root, "status", "--porcelain"); strings.TrimSpace(dirty) != "" {
		t.Fatalf("reopen left the journal dirty:\n%s", dirty)
	}

	// The same form again: refused, nothing written.
	head := journalHead(t, root)
	if rr := postReopen(t, h, "tele/fix-it", revision); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "Reload") {
		t.Fatalf("replay = %d %s", rr.Code, rr.Body.String())
	}
	if journalHead(t, root) != head || runCount(t, root, "tele") != before+1 {
		t.Fatal("a replayed form wrote")
	}

	// A fresh page may reopen again, deliberately; the name moves on.
	fresh, _ := reopenForm(t, h, "tele/fix-it")
	if fresh == "" || fresh == revision {
		t.Fatalf("fresh revision %q should differ from %q", fresh, revision)
	}
	// A CLI reopen lands between render and submit: the form is stale.
	suppressNextStagePrompt(t)
	var errb bytes.Buffer
	if code := Run([]string{"sdlc", "reopen", "--park", "tele/fix-it"}, io.Discard, &errb); code != 0 {
		t.Fatalf("cli reopen: %s", errb.String())
	}
	head = journalHead(t, root)
	if rr := postReopen(t, h, "tele/fix-it", fresh); rr.Code != http.StatusConflict {
		t.Fatalf("overtaken form = %d %s", rr.Code, rr.Body.String())
	}
	if journalHead(t, root) != head {
		t.Fatal("an overtaken form wrote")
	}
	third, _ := reopenForm(t, h, "tele/fix-it")
	rr = postReopen(t, h, "tele/fix-it", third)
	if want := "/run/tele/fix-it-" + todayDateSuffix() + "-3"; rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != want {
		t.Fatalf("third reopen = %d %q, want 303 %s", rr.Code, rr.Header().Get("Location"), want)
	}
}

// A merged run reopens the same way. A close-nominating design loses its
// gate and keeps the rest; an absent design gets the reopen starter.
func TestServeReopenMergedRunAndDesignVariants(t *testing.T) {
	const closing = "# Done already\n\n## Gate\n\n```json\n{\"status\":\"close\"}\n```\n\n## Problem\n\nIt landed.\n"
	for _, tc := range []struct {
		name string
		seed func(t *testing.T) string
		want string
	}{
		{"close gate", func(t *testing.T) string { return seedClosedSDLCRun(t, "tele", "fix-it", closing) }, "# Done already\n\n## Problem\n\nIt landed.\n"},
		{"absent", func(t *testing.T) string {
			root := seedCloseFixture(t, "tele", "fix-it", sdlcWorkflow, run.StatusClosed)
			t.Setenv("MOE_HOME", root)
			return root
		}, renderEmptyReopenSeed("fix-it")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := tc.seed(t)
			setRunStatus(t, root, "tele", "fix-it", run.StatusMerged)
			h := reopenServer(t, root)
			revision, page := reopenForm(t, h, "tele/fix-it")
			if revision == "" {
				t.Fatalf("merged run offers no Reopen:\n%s", page)
			}
			if rr := postReopen(t, h, "tele/fix-it", revision); rr.Code != http.StatusSeeOther {
				t.Fatalf("POST = %d %s", rr.Code, rr.Body.String())
			}
			successor := "fix-it-" + todayDateSuffix()
			body, err := os.ReadFile(filepath.Join(root, run.ContentPath("tele", successor, "design")))
			if err != nil || string(body) != tc.want {
				t.Fatalf("successor design = %q, %v; want %q", body, err, tc.want)
			}
			if prior, _ := run.Load(root, "tele", "fix-it"); prior.Status != run.StatusMerged {
				t.Fatalf("prior status = %s", prior.Status)
			}
		})
	}
}

// Refusals write nothing: a pushed run (its Close stays, disabled), a run
// of another workflow, a missing or forged revision, an inherited
// workspace another run holds, an unknown run, and a design that cannot
// be read.
func TestServeReopenRefusals(t *testing.T) {
	t.Run("pushed", func(t *testing.T) {
		root := seedClosedSDLCRun(t, "tele", "fix-it", "# d\n")
		setRunStatus(t, root, "tele", "fix-it", run.StatusPushed)
		h := reopenServer(t, root)
		revision, page := reopenForm(t, h, "tele/fix-it")
		if revision != "" || !strings.Contains(page, `data-slot="close"`) || !strings.Contains(page, "This run is pushed.") {
			t.Fatalf("pushed run should keep a disabled Close and offer no Reopen:\n%s", page)
		}
		assertReopenRefused(t, root, h, "tele/fix-it", "anything", http.StatusConflict)
	})
	t.Run("revision", func(t *testing.T) {
		root := seedClosedSDLCRun(t, "tele", "fix-it", "# d\n")
		h := reopenServer(t, root)
		assertReopenRefused(t, root, h, "tele/fix-it", "", http.StatusConflict)
		assertReopenRefused(t, root, h, "tele/fix-it", "deadbeef", http.StatusConflict)
	})
	t.Run("workspace held", func(t *testing.T) {
		root := seedClosedSDLCRunWithFields(t, "tele", "fix-it", "# d\n", func(md *run.Metadata) { md.Workspace = "dev" })
		plantClaim(t, root, "tele", "dev", "tele/other")
		h := reopenServer(t, root)
		revision, _ := reopenForm(t, h, "tele/fix-it")
		rr := assertReopenRefused(t, root, h, "tele/fix-it", revision, http.StatusConflict)
		if !strings.Contains(rr.Body.String(), "tele/other") {
			t.Fatalf("refusal should name the holder: %s", rr.Body.String())
		}
	})
	t.Run("unknown", func(t *testing.T) {
		root := seedClosedSDLCRun(t, "tele", "fix-it", "# d\n")
		assertReopenRefused(t, root, reopenServer(t, root), "tele/ghost", "x", http.StatusNotFound)
	})
	t.Run("unreadable design", func(t *testing.T) {
		root := seedClosedSDLCRun(t, "tele", "fix-it", "# d\n")
		canvas := filepath.Join(root, run.ContentPath("tele", "fix-it", "design"))
		if err := os.Remove(canvas); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(canvas, 0o755); err != nil {
			t.Fatal(err)
		}
		h := reopenServer(t, root)
		revision, _ := reopenForm(t, h, "tele/fix-it")
		assertReopenRefused(t, root, h, "tele/fix-it", revision, http.StatusInternalServerError)
	})
	t.Run("other workflow", func(t *testing.T) {
		root := seedCloseFixture(t, "tele", "talk", "chat", run.StatusClosed)
		t.Setenv("MOE_HOME", root)
		h := reopenServer(t, root)
		if revision, page := reopenForm(t, h, "tele/talk"); revision != "" {
			t.Fatalf("a chat run offers Reopen:\n%s", page)
		}
		assertReopenRefused(t, root, h, "tele/talk", "x", http.StatusConflict)
	})
}

func assertReopenRefused(t *testing.T, root string, h http.Handler, ref, revision string, code int) *httptest.ResponseRecorder {
	t.Helper()
	head, before := journalHead(t, root), runCount(t, root, "tele")
	rr := postReopen(t, h, ref, revision)
	if rr.Code != code {
		t.Fatalf("POST %s = %d, want %d: %s", ref, rr.Code, code, rr.Body.String())
	}
	if journalHead(t, root) != head || runCount(t, root, "tele") != before {
		t.Fatalf("refused reopen of %s wrote", ref)
	}
	return rr
}

// An intent still reopens in place and returns to itself.
func TestServeReopenIntentInPlace(t *testing.T) {
	root := seedCloseFixture(t, "tele", "steady", "intent", run.StatusClosed)
	t.Setenv("MOE_HOME", root)
	h := reopenServer(t, root)
	rr := postReopen(t, h, "tele/steady", "")
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/run/tele/steady" {
		t.Fatalf("intent reopen = %d %q %s", rr.Code, rr.Header().Get("Location"), rr.Body.String())
	}
	if md, _ := run.Load(root, "tele", "steady"); md.Status != run.StatusInProgress {
		t.Fatalf("intent status = %s", md.Status)
	}
}
