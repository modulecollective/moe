package serve

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
)

// commentServer is a git-backed run with a committed design canvas, the
// canvas read from the root, and a live reply for comment 2.
func commentServer(t *testing.T) (*server, string) {
	t.Helper()
	root := seedInputRoot(t)
	writeCanvas(t, root, "alpha", "fix-it", "design", "# Design\n\nThe cache expires hourly.\n\n## Risks\n\nNone known.\n")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "design canvas")
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0", Root: root,
		CanvasCheckout: func(_, _, _ string) (string, error) { return root, nil },
		RunReplies: func(_, _ string) (map[int]string, error) {
			return map[int]string{2: "Still deciding."}, nil
		},
	})
	return s, root
}

func postComment(t *testing.T, s *server, path string, form url.Values) (int, commentReply) {
	t.Helper()
	rr := postInput(t, s, path, "", form)
	var reply commentReply
	if err := json.Unmarshal(rr.Body.Bytes(), &reply); err != nil {
		t.Fatalf("%s: %d %s", path, rr.Code, rr.Body.String())
	}
	return rr.Code, reply
}

// The canvas page's comment routes: save holds, a bad passage is refused
// with its reason, edit and withdraw act on held comments, send releases
// them all, and a sent comment no longer edits.
func TestCommentRoutes(t *testing.T) {
	s, root := commentServer(t)
	base := "/run/alpha/fix-it/comments"

	code, r := postComment(t, s, base, url.Values{"stage": {"design"}, "start": {"3"}, "end": {"3"}, "text": {"Why hourly?"}})
	if code != http.StatusOK || r.ID != 1 || r.Held != 1 || r.State != "Saved" {
		t.Fatalf("save = %d %+v", code, r)
	}
	code, r = postComment(t, s, base, url.Values{"stage": {"design"}, "start": {"7"}, "end": {"7"}, "quote": {"known"}, "text": {"really?"}})
	if code != http.StatusOK || r.ID != 2 || r.Held != 2 {
		t.Fatalf("second save = %d %+v", code, r)
	}
	code, r = postComment(t, s, base, url.Values{"stage": {"design"}, "start": {"40"}, "end": {"41"}, "text": {"x"}})
	if code != http.StatusBadRequest || !strings.Contains(r.Error, "outside design") {
		t.Fatalf("bad passage = %d %+v", code, r)
	}
	code, r = postComment(t, s, base, url.Values{"stage": {"design"}, "start": {"x"}, "end": {"3"}, "text": {"x"}})
	if code != http.StatusBadRequest {
		t.Fatalf("bad line = %d %+v", code, r)
	}

	code, r = postComment(t, s, base+"/1/edit", url.Values{"text": {"Why hourly, not daily?"}})
	if code != http.StatusOK || r.State != "Saved" {
		t.Fatalf("edit = %d %+v", code, r)
	}
	code, r = postComment(t, s, base+"/2/withdraw", nil)
	if code != http.StatusOK || r.State != "Withdrawn" || r.Held != 1 {
		t.Fatalf("withdraw = %d %+v", code, r)
	}

	// The page shows the rail with both comments, the Send count, the
	// edit affordance on the held one, the selection quote and the live
	// reply.
	page := getBody(t, s, "/run/alpha/fix-it/canvas/design")
	for _, want := range []string{
		`data-comments="open"`, `data-run="alpha/fix-it"`,
		`id="comment-1"`, `data-start="3"`, `lines 3–3 at blob `, `Why hourly, not daily?`, `Send to agent (1)`, `data-comment-edit`,
		`id="comment-2"`, `is-withdrawn`, `>known</blockquote>`, `Agent · this turn</span> Still deciding.`,
		`<p data-lines="3-3">The cache expires hourly.</p>`,
		`/static/canvas.js`, `/static/canvas.css`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("canvas page missing %q", want)
		}
	}

	code, r = postComment(t, s, base+"/send", nil)
	if code != http.StatusOK || len(r.Sent) != 1 || r.Sent[0] != 1 || r.Held != 0 {
		t.Fatalf("send = %d %+v", code, r)
	}
	code, r = postComment(t, s, base+"/1/edit", url.Values{"text": {"late"}})
	if code == http.StatusOK || r.Error == "" {
		t.Fatalf("edit after send = %d %+v", code, r)
	}
	f, err := input.Load(root, "alpha", "fix-it")
	if err != nil {
		t.Fatal(err)
	}
	if f.Notes[0].Held || !f.Notes[0].Pending() || f.Notes[0].Text != "Why hourly, not daily?" {
		t.Fatalf("record = %+v", f.Notes[0])
	}

	// The run page lists the comment by its address, linked to the block.
	mustContain(t, get(t, s, "/run/alpha/fix-it"), `/run/alpha/fix-it/canvas/design#comment-1`)
}

// A run that takes no more input shows its comments read-only and
// refuses new ones.
func TestCommentsClosedRun(t *testing.T) {
	s, root := commentServer(t)
	if _, err := input.AddWithOrigin(root, "alpha", "fix-it", "kept", nil, &input.At{
		Stage: "design", Start: 3, End: 3, Locate: func(string) (string, error) { return root, nil },
	}); err != nil {
		t.Fatal(err)
	}
	md, err := run.Load(root, "alpha", "fix-it")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusMerged
	writeRunJSON(t, root, md)
	gittest.Run(t, root, "commit", "-qam", "merged")

	page := getBody(t, s, "/run/alpha/fix-it/canvas/design")
	if !strings.Contains(page, `data-comments="closed"`) || !strings.Contains(page, "read-only") || strings.Contains(page, "data-comment-send") {
		t.Fatalf("closed run page offers input:\n%s", page)
	}
	code, _ := postComment(t, s, "/run/alpha/fix-it/comments", url.Values{"stage": {"design"}, "start": {"3"}, "end": {"3"}, "text": {"late"}})
	if code == http.StatusOK {
		t.Fatal("a closed run took a comment")
	}
}

// Cross-origin posts are refused before any handler runs.
func TestCommentRoutesRefuseCrossOrigin(t *testing.T) {
	s, _ := commentServer(t)
	req := httptest.NewRequest(http.MethodPost, "/run/alpha/fix-it/comments/send", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("cross-origin send = %d", rr.Code)
	}
}

// A long input history folds on the run page: the newest few show and
// the rest sit behind one "Show N earlier" disclosure, which works without
// script.
func TestRunPageFoldsEarlierInput(t *testing.T) {
	root := seedInputRoot(t)
	for i := 1; i <= 5; i++ {
		if _, err := input.Add(root, "alpha", "fix-it", fmt.Sprintf("note number %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	page := getBody(t, s, "/run/alpha/fix-it")
	fold := strings.Index(page, `<details class="input-earlier"><summary>Show 2 earlier</summary>`)
	end := fold + strings.Index(page[max(fold, 0):], "</details>")
	if fold < 0 {
		t.Fatalf("no fold:\n%s", page)
	}
	for i := 1; i <= 5; i++ {
		at := strings.Index(page, fmt.Sprintf("note number %d", i))
		if folded := at > fold && at < end; folded != (i <= 2) {
			t.Errorf("note %d folded = %v", i, folded)
		}
	}
}
