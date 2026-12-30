package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/activity"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers"
)

func activityHandler(t *testing.T, root string) http.Handler {
	t.Helper()
	s, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	return s.Handler()
}

func activityRun(t *testing.T, root, project, id string, tr trailers.Block) *run.Metadata {
	t.Helper()
	md, err := run.New(root, project, run.Options{ID: id, Workflow: "sdlc", Trailers: tr})
	if err != nil {
		t.Fatal(err)
	}
	return md
}

func activityReceipt(t *testing.T, root string, md *run.Metadata, status string, tr trailers.Block) string {
	t.Helper()
	if status != "" {
		md.Status = status
		if err := run.Save(root, md); err != nil {
			t.Fatal(err)
		}
	}
	tr.Project, tr.Run, tr.Workflow = md.Project, md.ID, md.Workflow
	gittest.Run(t, root, "add", "--", run.Dir(md.Project, md.ID))
	return gittest.Commit(t, root, "Activity receipt\n\n"+tr.String())
}

func activityMerge(t *testing.T, root, project, slug, draft, push string) string {
	t.Helper()
	md := activityRun(t, root, project, slug, trailers.Block{})
	writeContent(t, root, project, slug, "design", "# Design "+slug+"\n")
	if draft != "" {
		gittest.WriteFile(t, filepath.Join(root, run.ContentFilePath(project, slug, "build", "code.md")), "# Code\n\n## PR draft\n\n"+draft+"\n")
	}
	if push != "" {
		writeContent(t, root, project, slug, "push", push)
	}
	return activityReceipt(t, root, md, run.StatusMerged, trailers.Block{Document: "push", Merged: strings.Repeat("a", 40)})
}

func activityBand(t *testing.T, root string, md *run.Metadata, body string) string {
	t.Helper()
	writeContent(t, root, md.Project, md.ID, "design", body)
	return activityReceipt(t, root, md, "", trailers.Block{Document: "design", Kind: trailers.KindTurn})
}

const activityGate = "\n\n## Gate\n\n```json\n{\"status\":\"close\"}\n```\n"
const activityDates = " (2026-12-21 to 2026-12-28)\n\n"

func mixedActivity(t *testing.T) (string, string) {
	t.Helper()
	root := newMoeHome(t)
	for _, id := range []string{"atlas", "other"} {
		gittest.WriteFile(t, filepath.Join(root, "projects", id, "project.json"), fmt.Sprintf(`{"id":%q,"default_branch":"trunk","remote":"/source"}`, id))
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Commit(t, root, "Register projects")
	// Every receipt lands in the same second. Only journal order can sort it.
	t.Setenv("GIT_COMMITTER_DATE", "2026-12-29T01:23:45Z")
	template, _ := chore.NewTemplate(outsideActivity)
	if err := chore.Create(root, "atlas", "weekly-brief", template); err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		activityMerge(t, root, "atlas", fmt.Sprintf("offpage-%02d", i), "Old merge\n\nOld excerpt.", "")
	}
	for i := range 12 {
		name := fmt.Sprintf("unrelated-%02d", i)
		if err := chore.Create(root, "other", name, chore.Spec{Cadence: "30d"}); err != nil {
			t.Fatal(err)
		}
		activityRun(t, root, "other", name, trailers.Block{Chore: "other/" + name})
	}
	activityMerge(t, root, "atlas", "missing-draft", "", "")
	pre := strings.Repeat("1", 40)
	tip := strings.Repeat("2", 40)
	quiet := activityRun(t, root, "atlas", "quiet", trailers.Block{Chore: "atlas/weekly-brief"})
	activityBand(t, root, quiet, "# No outside changes"+activityGate+"\n## Summary\n\nRange: "+pre+".."+tip+activityDates+"Quiet explanation.\n")
	activityReceipt(t, root, quiet, run.StatusClosed, trailers.Block{Closed: "operator"})
	activityMerge(t, root, "atlas", "seeded-pr", "Seeded synthesis fallback\n\nUse the draft.", pushCanvasSkeleton)
	activityMerge(t, root, "atlas", "direct", "**Direct title**\n\nDirect draft.", "# Push\n\nShipped by fast-forward merge. No push synthesis was run for this path.")
	band := activityRun(t, root, "atlas", "outside-band", trailers.Block{Chore: "atlas/weekly-brief"})
	gittest.WriteFile(t, filepath.Join(root, run.DocDir("atlas", band.ID, "design"), "chart.svg"), "<svg>first picture</svg>")
	bandRev := activityBand(t, root, band, "# Summary title"+activityGate+"\nAdjacent sentence.\n\n## Summary\n\nRange: "+tip+".."+tip+activityDates+"An <unsafe> tag and [reference](https://example.com/story).\n\n![chart](chart.svg)\n")
	activityReceipt(t, root, band, run.StatusClosed, trailers.Block{Closed: "operator"})
	activityMerge(t, root, "atlas", "pr", "PR draft title\n\nDraft getting replaced.", "# Push\n\n## PR body\n\nFinal PR account.\n\n## Ship readiness\n\nGreen.")
	pending := activityRun(t, root, "atlas", "pending-pr", trailers.Block{})
	activityReceipt(t, root, pending, run.StatusPushed, trailers.Block{Document: "push", PR: "https://example.com/pull/23"})
	other := activityRun(t, root, "other", "outside-band", trailers.Block{})
	activityReceipt(t, root, other, run.StatusMerged, trailers.Block{Document: "push", Merged: tip})
	closed := activityRun(t, root, "atlas", "outside-activity-ux", trailers.Block{})
	activityBand(t, root, closed, "# Ordinary close"+activityGate)
	activityReceipt(t, root, closed, run.StatusClosed, trailers.Block{Closed: "operator"})
	for _, tc := range []struct {
		slug, chore, body, status string
	}{
		{"adopted", "", "# Adoption alone" + activityGate, run.StatusClosed},
		{"manual-close", "atlas/weekly-brief", "", run.StatusClosed},
		{"live-draft", "atlas/weekly-brief", "# Draft with a close gate" + activityGate, ""},
		{"bad-key", "other/weekly-brief", "# Other project key" + activityGate, run.StatusClosed},
	} {
		md := activityRun(t, root, "atlas", tc.slug, trailers.Block{Chore: tc.chore})
		if tc.slug == "adopted" {
			activityReceipt(t, root, md, "", trailers.Block{Kind: trailers.KindChoreAdopt, Chore: "atlas/weekly-brief"})
		}
		if tc.body != "" {
			activityBand(t, root, md, tc.body)
		}
		if tc.status != "" {
			activityReceipt(t, root, md, tc.status, trailers.Block{Closed: "operator"})
		}
	}
	// A checkout-only draft on a published canvas and on its image cannot
	// replace the contents committed by the publishing turn.
	writeContent(t, root, "atlas", "outside-band", "design", "# Invisible draft\n")
	gittest.WriteFile(t, filepath.Join(root, run.DocDir("atlas", "outside-band", "design"), "chart.svg"), "<svg>draft picture</svg>")
	return root, bandRev
}

func activityCLI(t *testing.T, project, source string) activity.Result {
	t.Helper()
	var out, errs bytes.Buffer
	if code := Run([]string{"project", "activity", project, "--source", source}, &out, &errs); code != 0 {
		t.Fatalf("project activity exit %d: %s", code, &errs)
	}
	var got activity.Result
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestProjectActivityTimeline(t *testing.T) {
	root, publication := mixedActivity(t)
	h := activityHandler(t, root)
	const page = "/projects/atlas/activity"
	before := headSHA(t, root)
	for _, path := range []string{"/projects/atlas", "/projects/atlas?live=1"} {
		if rr := do(t, h, "GET", path, nil); rr.Code != 200 || !strings.Contains(rr.Body.String(), `href="`+page+`">Activity`) {
			t.Fatalf("hub entry point %s: %d", path, rr.Code)
		}
	}
	if rr := do(t, h, "GET", "/projects/missing/activity", nil); rr.Code != 404 {
		t.Fatalf("unknown project = %d", rr.Code)
	}
	// Force server-side dates across the journal commit's UTC day boundary.
	local := time.Local
	time.Local = time.FixedZone("PST", -8*60*60)
	t.Cleanup(func() { time.Local = local })
	rr := do(t, h, "GET", page, nil)
	body := rr.Body.String()
	wantOrder := []string{"pr", "outside-band", "direct", "seeded-pr", "quiet"}
	last := -1
	for _, slug := range wantOrder {
		pos := strings.Index(body, `id="activity-`+slug+`"`)
		if pos <= last {
			t.Fatalf("expected %s after previous row. %d %d", slug, pos, last)
		}
		last = pos
	}
	for _, want := range []string{"Changes to <code>trunk", "Dec 28, 2026", "PR draft title", "Final PR account.",
		"Direct title", "Direct draft.", "Seeded synthesis fallback", "Use the draft.", "No outside changes", "Quiet explanation.",
		"Adjacent sentence.", "&lt;unsafe&gt;", `href="https://example.com/story" target="_blank"`,
		`id="activity-range-outside-band"`, `aria-label="View run atlas/outside-band"`, `href="/run/atlas/outside-band/canvas/design"`,
		`href="` + page + `?before=quiet"`, `href="/chore/atlas/weekly-brief">Manage summaries`,
		`href="` + page + `" aria-current="page"`, "Open outside activity run", "live-draft</a>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("timeline lacks %q", want)
		}
	}
	for _, wrong := range []string{`id="activity-live-draft"`, `id="activity-pending-pr"`, "Draft getting replaced.", "Invisible draft",
		"first picture", "Shipped by fast-forward", "status&#34;", "status\":\"close", "MoE-Merged:", "<unsafe>"} {
		if strings.Contains(body, wrong) {
			t.Errorf("timeline contains %q", wrong)
		}
	}
	image := page + "/outside-band/" + publication + "/image/chart.svg"
	if rr := do(t, h, "GET", image, nil); rr.Code != 200 || rr.Body.String() != "<svg>first picture</svg>" || !strings.Contains(rr.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("committed image: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(t, h, "GET", strings.Replace(image, "chart.svg", "..%2Fchart.svg", 1), nil); rr.Code != 404 {
		t.Fatalf("image traversal = %d", rr.Code)
	}
	outside := do(t, h, "GET", page+"?source=outside", nil).Body.String()
	if strings.Count(outside, `class="activity-item`) != 2 || strings.Contains(outside, "PR draft title") {
		t.Fatal("outside filter did not filter before paging")
	}
	moe := do(t, h, "GET", page+"?source=moe", nil).Body.String()
	if !strings.Contains(moe, "Design missing-draft") || !strings.Contains(moe, "before=offpage-11&amp;source=moe") || strings.Contains(moe, "Quiet explanation.") {
		t.Fatal("MoE filter does not keep its own page or fallback heading")
	}
	got := activityCLI(t, "atlas", "outside")
	if len(got.Entries) != 2 || got.Entries[0].Run != "atlas/outside-band" || got.Entries[0].Publication != publication || got.Entries[0].Range.From != got.Entries[0].Range.To || !got.Entries[1].Quiet {
		t.Fatalf("CLI outside activity %+v", got)
	}
	shared, err := testCatalogRead(root, "project_activity")(t.Context(), json.RawMessage(`{"project":"atlas","source":"outside"}`))
	if err != nil {
		t.Fatal(err)
	}
	fromTool, ok := shared.(activity.Result)
	if !ok || len(fromTool.Entries) != len(got.Entries) || fromTool.Entries[0].Publication != got.Entries[0].Publication {
		t.Fatalf("registered read disagrees with the CLI: %+v", shared)
	}

	if headSHA(t, root) != before {
		t.Fatal("activity read modified HEAD")
	}
	t.Log("real handlers returned two outside publications, five mixed rows, a filter-specific cursor and the committed image; the CLI agreed at the same HEAD")
}

func TestProjectActivityPagingAndReadFailure(t *testing.T) {
	root, _ := mixedActivity(t)
	// Restore committed files so subsequent writes can proceed normally.
	gittest.Run(t, root, "restore", "--", run.Dir("atlas", "outside-band"))
	h := activityHandler(t, root)
	const page = "/projects/atlas/activity"
	older := func() string {
		return do(t, h, "GET", page+"?before=quiet&live=1", nil).Body.String()
	}
	first := older()
	activityMerge(t, root, "atlas", "inserted", "New insertion", "")
	if second := older(); second != first {
		t.Fatal("insertion changed the older page at the same cursor")
	}
	stale := do(t, h, "GET", page+"?source=outside&before=gone", nil).Body.String()
	if !strings.Contains(stale, "This activity page has moved") || !strings.Contains(stale, `href="`+page+`?source=outside">Latest`) {
		t.Fatal("stale cursor lost its recovery link")
	}
	cfg := filepath.Join(chore.Dir("atlas", "weekly-brief"), "chore.json")
	original := installedChoreFile(t, root, "atlas", "weekly-brief", "chore.json")
	gittest.WriteAndCommit(t, root, cfg, "{bad", "Corrupt current chore configuration")
	bad := do(t, h, "GET", page+"?source=outside", nil).Body.String()
	if !strings.Contains(bad, "Some activity could not be read") || !strings.Contains(bad, "Summary title") || strings.Contains(bad, "starting with the first commit") {
		t.Fatal("failed current definition lookup hid published data or claimed first import")
	}
	gittest.WriteAndCommit(t, root, cfg, original, "Restore current chore configuration")
	recovered := do(t, h, "GET", page+"?source=outside", nil).Body.String()
	if strings.Contains(recovered, "Some activity could not be read") || !strings.Contains(recovered, "Manage chore") {
		t.Fatal("activity did not recover after restoring the definition")
	}
	if err := chore.Remove(root, "atlas", "weekly-brief"); err != nil {
		t.Fatal(err)
	}
	removed := do(t, h, "GET", page+"?source=outside", nil).Body.String()
	for _, want := range []string{"Continue from the last summary", "Summary title", "live-draft</a>", "Set up outside activity"} {
		if !strings.Contains(removed, want) {
			t.Errorf("removed chore activity lacks %s", want)
		}
	}
	t.Log("a newer merge left the older page byte-identical; a stale cursor recovered to the same filter; corrupt settings left history visible and restored settings recovered management")
}

func TestProjectActivityLimitsMergeReads(t *testing.T) {
	root, _ := mixedActivity(t)
	var calls [][]string
	previous := git.Hook
	t.Cleanup(func() { git.Hook = previous })
	// A fresh root makes the first activity lookup cold. Trace the
	// reader itself so the shared shell's existing board gather is
	// outside the measurement.
	path := filepath.Join(t.TempDir(), "journal")
	if err := os.Symlink(root, path); err != nil {
		t.Fatal(err)
	}
	git.Hook = func(dir string, args []string, _ time.Duration, _ error) {
		if dir == path {
			calls = append(calls, slices.Clone(args))
		}
	}
	for _, pass := range []string{"cold", "warm"} {
		calls = nil
		got, err := projectActivity(path, activity.Query{Project: "atlas", Source: activity.All, PageSize: 5})
		if err != nil || len(got.Problems) > 0 || len(got.Entries) != 5 {
			t.Fatalf("%s: %+v, %v", pass, got, err)
		}
		var logs, mergeReads int
		for _, args := range calls {
			stream := strings.Join(args, " ")
			switch {
			case strings.HasPrefix(stream, "log --topo-order"):
				logs++
			case strings.Contains(stream, "/offpage-") || strings.Contains(stream, "/other/chores/"):
				t.Fatalf("%s read off-page or unrelated data: %q", pass, stream)
			case strings.Contains(stream, "/documents/build/content/code.md"):
				mergeReads++
			}
		}
		wantLogs := map[string]int{"cold": 1, "warm": 0}
		if logs != wantLogs[pass] || mergeReads != 3 {
			t.Fatalf("%s: %d journal walks, %d visible merge reads", pass, logs, mergeReads)
		}
		t.Logf("%s: %d Git calls, %d topological walks, %d merge canvas batches; no off-page or other-project chore reads", pass, len(calls), logs, mergeReads)
	}
}

func TestProjectActivityMalformedLatestRange(t *testing.T) {
	root, _ := mixedActivity(t)
	gittest.Run(t, root, "restore", "--", run.Dir("atlas", "outside-band"))
	md := activityRun(t, root, "atlas", "malformed", trailers.Block{Chore: "atlas/weekly-brief"})
	activityBand(t, root, md, "# Check notes"+activityGate+"\n## Summary\n\nRange: missing\n\n[Evidence](https://example.com/evidence).")
	activityReceipt(t, root, md, run.StatusClosed, trailers.Block{Closed: "operator"})
	result := activityCLI(t, "atlas", "outside")
	if len(result.Entries) != 3 || result.Entries[0].Range != nil || result.Entries[0].Run != "atlas/malformed" {
		t.Fatalf("newest summary omitted on malformed range: %+v", result.Entries)
	}
	body := do(t, activityHandler(t, root), "GET", "/projects/atlas/activity?source=outside", nil).Body.String()
	if !strings.Contains(body, "Range unavailable") || !strings.Contains(body, "https://example.com/evidence") || !strings.Contains(body, `href="/run/atlas/malformed"`) {
		t.Fatal("malformed range lost evidence")
	}
	// A later real Design turn supersedes the close nomination, even when
	// someone subsequently closes the run by hand.
	activityBand(t, root, md, "# New Design turn\n\n## Gate\n\n```json\n{\"status\":\"blocked\"}\n```")
	again := activityCLI(t, "atlas", "outside")
	if reflect.DeepEqual(result.Entries, again.Entries) || len(again.Entries) != 2 {
		t.Fatalf("latest turn did not supersede old gate: %+v", again.Entries)
	}
}

func TestProjectActivityUnavailableOpenEvidence(t *testing.T) {
	root := newMoeHome(t)
	gittest.WriteAndCommit(t, root, "projects/atlas/project.json", `{"id":"atlas","default_branch":"main","remote":"/source"}`, "Register Atlas")
	activityMerge(t, root, "atlas", "landed", "Landed independently", "")
	// The receipt names a definition missing at open. Reusing that name
	// today must never turn missing historical evidence into an empty result.
	md := activityRun(t, root, "atlas", "orphaned-open", trailers.Block{Chore: "atlas/history-gap"})
	activityReceipt(t, root, md, run.StatusClosed, trailers.Block{Closed: "operator"})
	spec, _ := chore.NewTemplate(outsideActivity)
	if err := chore.Create(root, "atlas", "history-gap", spec); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if code := Run([]string{"project", "activity", "atlas", "--source", "outside"}, &out, &errs); code != 1 || !strings.Contains(errs.String(), "chore open atlas/orphaned-open") {
		t.Fatalf("outside lookup: %d %s", code, &errs)
	}
	var result activity.Result
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || len(result.Problems) != 1 || len(result.Entries) != 0 {
		t.Fatalf("outside lookup did not report incomplete evidence: %+v %v", result, err)
	}
	if page := do(t, activityHandler(t, root), "GET", "/projects/atlas/activity", nil).Body.String(); !strings.Contains(page, "Landed independently") || !strings.Contains(page, "Some activity could not be read") {
		t.Fatal("the mixed page lost its independently readable landing")
	}
	t.Log("missing definition at the typed open caused a nonzero lookup and an explicit gap; the independent landing remained visible")
}
