package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/activity"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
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
	h := activityHandler(t, root)
	assertOutsideReaders(t, root, h, "atlas", nil, "chore open atlas/orphaned-open")
	if page := do(t, h, "GET", "/projects/atlas/activity", nil).Body.String(); !strings.Contains(page, "Landed independently") || !strings.Contains(page, "Some activity could not be read") {
		t.Fatal("the mixed page lost its independently readable landing")
	}
	t.Log("missing definition at the typed open caused a nonzero lookup and an explicit gap; the independent landing remained visible")
}

func activityRecoveryJournal(t *testing.T) string {
	t.Helper()
	root := newMoeHome(t)
	for _, id := range []string{"atlas", "other", "replacement"} {
		gittest.WriteFile(t, filepath.Join(root, project.Dir(id), "project.json"),
			fmt.Sprintf(`{"id":%q,"default_branch":"trunk","remote":"/source"}`, id))
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Commit(t, root, "Register projects")
	untouchedChoreEditor(t)
	reviewChoreCommand(t, "chore", "new", "atlas/weekly", "--template", outsideActivity)
	return root
}

func assertOutsideReaders(t *testing.T, root string, h http.Handler, projectID string, wantRuns []string, problem string) string {
	t.Helper()
	var out, stderr bytes.Buffer
	wantCode := 0
	if problem != "" {
		wantCode = 1
	}
	if code := Run([]string{"project", "activity", projectID, "--source", "outside"}, &out, &stderr); code != wantCode {
		t.Fatalf("CLI exit=%d want=%d: %s", code, wantCode, &stderr)
	}
	var cli activity.Result
	if err := json.Unmarshal(out.Bytes(), &cli); err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(fmt.Sprintf(`{"project":%q,"source":"outside"}`, projectID))
	shared, err := testCatalogRead(root, "project_activity")(t.Context(), raw)
	registered := shared.(activity.Result)
	for _, got := range []activity.Result{cli, registered} {
		var ids []string
		for _, entry := range got.Entries {
			ids = append(ids, entry.Run)
		}
		if !slices.Equal(ids, wantRuns) || got.OutsideIncomplete != (problem != "") {
			t.Fatalf("outside rows=%v, incomplete=%v, problems=%v", ids, got.OutsideIncomplete, got.Problems)
		}
	}
	rr := do(t, h, "GET", "/projects/"+projectID+"/activity?source=outside", nil)
	page := rr.Body.String()
	if rr.Code != http.StatusOK || strings.Count(page, "Outside summary</span>") != len(wantRuns) {
		t.Fatalf("GET activity returned %d or unexpected rows: %s", rr.Code, page)
	}
	for _, id := range wantRuns {
		if !strings.Contains(page, `aria-label="View run `+id+`"`) {
			t.Errorf("page lacks outside publication %s", id)
		}
	}
	if problem == "" {
		if err != nil || len(cli.Problems) != 0 || strings.Contains(page, "Some activity could not be read") {
			t.Fatalf("unexpected gap: %v, %s", err, &stderr)
		}
	} else if err == nil || !strings.Contains(err.Error(), problem) || !strings.Contains(stderr.String(), problem) || !strings.Contains(page, problem) {
		t.Fatalf("readers did not identify %q: %v, %s, %s", problem, err, &stderr, page)
	}
	return page
}

func publishActivityTestBand(t *testing.T, root, slug string) *run.Metadata {
	t.Helper()
	md := activityRun(t, root, "atlas", slug, trailers.Block{Chore: "atlas/weekly"})
	tip := strings.Repeat("a", 40)
	activityBand(t, root, md, "# "+slug+activityGate+"\n## Summary\n\nRange: "+tip+".."+tip+activityDates)
	activityReceipt(t, root, md, run.StatusClosed, trailers.Block{Closed: "operator"})
	return md
}

func TestProjectActivityInvalidCommittedEvidence(t *testing.T) {
	for _, older := range []bool{false, true} {
		t.Run(fmt.Sprintf("older=%v", older), func(t *testing.T) {
			root := activityRecoveryJournal(t)
			h := activityHandler(t, root)
			var good []string
			if older {
				publishActivityTestBand(t, root, "known-summary")
				good = []string{"atlas/known-summary"}
			}
			activityMerge(t, root, "atlas", "landing", "Independent landing", "")
			md := publishActivityTestBand(t, root, "affected")
			valid := append([]string{"atlas/affected"}, good...)
			path := filepath.Join(run.Dir(md.Project, md.ID), "run.json")
			original, err := os.ReadFile(filepath.Join(root, path))
			if err != nil {
				t.Fatal(err)
			}
			for _, fault := range []struct{ field, value, problem string }{
				{"workflow", "", "workflow is required"},
				{"status", "", "missing or invalid status"},
				{"status", `"unknown"`, "missing or invalid status"},
			} {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(original, &fields); err != nil {
					t.Fatal(err)
				}
				if fault.value == "" {
					delete(fields, fault.field)
				} else {
					fields[fault.field] = json.RawMessage(fault.value)
				}
				corrupt, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				gittest.WriteAndCommit(t, root, path, string(corrupt), "Damage run metadata")
				page := assertOutsideReaders(t, root, h, "atlas", good, fault.problem)
				for _, unwanted := range []string{"Due on this project's schedule", "docket ride can queue", "Open outside activity run", "No published activity"} {
					if strings.Contains(page, unwanted) {
						t.Errorf("%s: page asserted %q with incomplete evidence", fault.field, unwanted)
					}
				}
				if !strings.Contains(page, "Schedule state is unavailable") || !strings.Contains(page, "Manage chore") {
					t.Fatal("missing schedule uncertainty or management link")
				}
				if fault.field == "workflow" {
					rr := do(t, h, "GET", "/chore/atlas/weekly", nil)
					if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Schedule unresolved") ||
						!strings.Contains(rr.Body.String(), `href="/chore/atlas/weekly/edit"`) {
						t.Fatal("malformed run hid the readable chore and its edit link")
					}
				}
				gittest.WriteAndCommit(t, root, path, string(original), "Restore run metadata")
				assertOutsideReaders(t, root, h, "atlas", valid, "")
			}
			gittest.Run(t, root, "rm", "--", path)
			gittest.Commit(t, root, "Lose metadata without a move receipt")
			assertOutsideReaders(t, root, h, "atlas", good, "run.json missing from the activity snapshot")
			gittest.WriteAndCommit(t, root, path, string(original), "Restore missing run record")
			assertOutsideReaders(t, root, h, "atlas", valid, "")
			activityBand(t, root, md, "# Broken gate\n\n## Gate\n\n```json\n{bad\n```\n")
			assertOutsideReaders(t, root, h, "atlas", good, "could not read the Design gate")
			if older {
				rr := do(t, h, "GET", "/projects/atlas/activity?source=outside&before=affected", nil)
				if rr.Code != 200 || !strings.Contains(rr.Body.String(), "starting point for this page could not be verified") ||
					!strings.Contains(rr.Body.String(), `aria-label="View run atlas/known-summary"`) {
					t.Fatal("unverifiable cursor hid known rows")
				}
			}

			mixed := do(t, h, "GET", "/projects/atlas/activity", nil).Body.String()
			if !strings.Contains(mixed, "Independent landing") {
				t.Fatal("the gap hid an independently readable landing")
			}
			reviewChoreCommand(t, "chore", "rm", "atlas/weekly")
			page := assertOutsideReaders(t, root, h, "atlas", good, "could not read the Design gate")
			if !strings.Contains(page, "could not establish where the next summary should start") ||
				strings.Contains(page, "Continue from the last summary") || strings.Contains(page, "starting with the first commit") {
				t.Fatal("setup claimed a boundary during a partial lookup")
			}
			t.Log("CLI and registered reads failed without hiding known rows; Activity kept the gap, management and independent landing visible")
		})
	}
}

func TestProjectActivityMoveAndAddressReuse(t *testing.T) {
	root := activityRecoveryJournal(t)
	h := activityHandler(t, root)
	assertWeekly := func(wantDue bool) {
		t.Helper()
		const key = "atlas/weekly"
		check := reviewChoreCommand(t, "chore", "check", key)
		list := reviewChoreCommand(t, "chore", "list", "--project", "atlas")
		named, err := gatherNamedChoreState(root, "atlas", "weekly")
		if err != nil || named.Due != wantDue || strings.Contains(check, "\tdue\t") != wantDue ||
			strings.Contains(list, key) != wantDue {
			t.Fatalf("weekly due=%v: named=%+v (%v), check=%q, list=%q", wantDue, named, err, check, list)
		}
		decisions, log := dueWithLog(t, newHeartbeatGate(root))
		if len(decisions) == 0 || decisions[0].Ride != wantDue ||
			wantDue && decisions[0].Reason != "a mechanical chore is due: "+key {
			t.Fatalf("heartbeat due=%v: %+v, %s", wantDue, decisions, log)
		}
		for _, op := range []string{"chore_check", "chore_list"} {
			result, err := testCatalogRead(root, op)(t.Context(), json.RawMessage(`{"project":"atlas"}`))
			body, marshalErr := json.Marshal(result)
			if err != nil || marshalErr != nil ||
				strings.Contains(string(body), "definition changed") != wantDue {
				t.Fatalf("%s due=%v: %s, %v, %v", op, wantDue, body, err, marshalErr)
			}
		}
	}
	reviewChoreCommand(t, "chore", "open", "atlas/weekly", "--park")
	assertWeekly(false)
	page := assertOutsideReaders(t, root, h, "atlas", nil, "")
	if !strings.Contains(page, `href="/run/atlas/weekly">weekly</a>`) {
		t.Fatal("outside run missing at its original address")
	}
	reviewChoreCommand(t, "run", "move", "atlas/weekly", "other")
	assertWeekly(true)
	for _, p := range []string{"atlas", "other"} {
		if page := assertOutsideReaders(t, root, h, p, nil, ""); strings.Contains(page, "Open outside activity run") {
			t.Fatalf("moved run counted in %s history", p)
		}
	}
	reviewChoreCommand(t, "run", "move", "other/weekly", "atlas")
	assertWeekly(false)
	page = assertOutsideReaders(t, root, h, "atlas", nil, "")
	if !strings.Contains(page, `href="/run/atlas/weekly">weekly</a>`) {
		t.Fatal("return move lost the original association")
	}
	reviewChoreCommand(t, "run", "move", "atlas/weekly", "other")
	rewriteEditor(t, "# Replacement\n\nOrdinary work.\n")
	reviewChoreCommand(t, "sdlc", "new", "replacement/weekly", "--seed", "--park")
	reviewChoreCommand(t, "run", "move", "replacement/weekly", "atlas")
	assertWeekly(true)
	if page := assertOutsideReaders(t, root, h, "atlas", nil, ""); strings.Contains(page, "Open outside activity run") {
		t.Fatal("replacement inherited the old address's association")
	}
	md, err := run.Load(root, "atlas", "weekly")
	if err != nil {
		t.Fatal(err)
	}
	activityBand(t, root, md, "# An ordinary Design turn"+activityGate)
	activityReceipt(t, root, md, run.StatusClosed, trailers.Block{Closed: "operator"})
	assertOutsideReaders(t, root, h, "atlas", nil, "")
	activityRun(t, root, "other", "foreign-open", trailers.Block{Chore: "atlas/weekly"})
	reviewChoreCommand(t, "run", "move", "other/foreign-open", "atlas")
	page = assertOutsideReaders(t, root, h, "atlas", nil, "")
	if strings.Contains(page, "Open outside activity run") {
		t.Fatal("a mismatched open key became valid after moving")
	}
	reviewChoreCommand(t, "sdlc", "close", "other/weekly")
	assertWeekly(true)
	out := reviewChoreCommand(t, "chore", "open", "atlas/weekly", "--park")
	if !strings.Contains(out, "atlas/weekly-") {
		t.Fatalf("second open did not use a dated slug: %s", out)
	}
	page = assertOutsideReaders(t, root, h, "atlas", nil, "")
	if !strings.Contains(page, "Open outside activity run") || !strings.Contains(page, `href="/run/atlas/weekly-`) ||
		strings.Contains(page, `href="/run/atlas/weekly">weekly</a>`) {
		t.Fatal("wrong run shown after re-opening")
	}
	state, err := gatherNamedChoreState(root, "atlas", "weekly")
	if err != nil || !strings.HasPrefix(state.OpenRun, "weekly-") {
		t.Fatalf("dated run: %+v, %v", state, err)
	}
	dueRun := "atlas/" + state.OpenRun
	reviewChoreCommand(t, "run", "move", dueRun, "other")
	assertWeekly(true)
	docketBookkeeping(root, io.Discard, io.Discard)
	doc, err := docket.Read(root)
	if err != nil || len(doc.Entries) != 1 || !strings.HasPrefix(doc.Entries[0].Key(), "atlas/weekly-") || doc.Entries[0].Key() == dueRun {
		t.Fatalf("automatic docket open after move: %q, %v", doc.Body, err)
	}
	t.Log("named and global CLI checks, registered reads, heartbeat, Activity and docket opening agreed across departure, return, address reuse and foreign close")
}

func TestProjectActivityJudgedOwnerAfterMove(t *testing.T) {
	root := activityRecoveryJournal(t)
	reviewChoreCommand(t, "chore", "edit", "atlas/weekly", "--cadence=", "--cooldown=7d", "--when=When the release changes")
	reviewChoreCommand(t, "chore", "open", "atlas/weekly", "--now", "--park")
	reviewChoreCommand(t, "run", "move", "atlas/weekly", "other")
	reviewChoreCommand(t, "sdlc", "close", "other/weekly")
	if got := reviewChoreCommand(t, "chore", "check", "atlas/weekly"); !strings.Contains(got, "\tjudged\t") {
		t.Fatal(got)
	}
	// Provide the twin so unrelated bootstrap work does not enter the docket.
	gittest.WriteAndCommit(t, root, "projects/atlas/digital-twin/vision.md", "# Existing twin", "Save twin")
	md := activityRun(t, root, "atlas", "reviewed", trailers.Block{})
	commitReview(t, root, md, `{"status":"ready","chores":["weekly"]}`)
	applyReviewChores(root, md, io.Discard)
	doc, err := docket.Read(root)
	if err != nil || len(doc.Entries) != 1 || !strings.HasPrefix(doc.Entries[0].Key(), "atlas/weekly-") {
		t.Fatalf("judged admission after move: %q, %v", doc.Body, err)
	}
	t.Log("a judged chore remained eligible at passing review after the moved run closed")
}

func TestProjectActivityEditedSchedule(t *testing.T) {
	root := activityRecoveryJournal(t)
	h := activityHandler(t, root)
	const key, pageURL = "atlas/weekly", "/projects/atlas/activity?source=outside"
	compare := func(view, cliState, detailState string) {
		t.Helper()
		page := do(t, h, "GET", pageURL, nil)
		detail := do(t, h, "GET", "/chore/"+key, nil)
		check := reviewChoreCommand(t, "chore", "check", key)
		if page.Code != 200 || detail.Code != 200 || !strings.Contains(page.Body.String(), view) ||
			!strings.Contains(page.Body.String(), detailState) || !strings.Contains(detail.Body.String(), detailState) ||
			!strings.Contains(check, cliState) {
			t.Fatalf("schedule %q disagreed: %s\n%s\n%s", view, check, detail.Body.String(), page.Body.String())
		}
	}
	reviewChoreCommand(t, "chore", "edit", key, "--cadence=", "--cooldown=", "--trigger=src/*.go")
	reviewChoreCommand(t, "chore", "skip", key)
	compare("Trigger <code>src/*.go</code>", "not due", "Not due")
	reviewChoreCommand(t, "chore", "edit", key, "--trigger=", "--when=The public API changes", "--cooldown=1h")
	compare("Cooldown 1h0m0s", "cooldown until", "Cooling down until")
	reviewChoreCommand(t, "chore", "edit", key, "--cooldown=")
	compare("When The public API changes", "judged", "Judged — review decides")
	reviewChoreCommand(t, "chore", "edit", key, "--when=", "--cooldown=", "--once-if-missing=digital-twin")
	page := do(t, h, "GET", pageURL, nil).Body.String()
	if !strings.Contains(page, "Once if missing <code>digital-twin</code>") || !strings.Contains(page, "admission spent") {
		t.Fatal("existing skip did not spend the edited one-time registration")
	}
	reviewChoreCommand(t, "chore", "skip", key)
	compare("Once if missing <code>digital-twin</code>", "admission spent", "admission spent")
	// An unspent target check sees untracked files on the detail page.
	const second = "atlas/one-time"
	reviewChoreCommand(t, "chore", "new", second, "--template", outsideActivity, "--cadence=", "--cooldown=", "--once-if-missing=knowledge")
	gittest.WriteFile(t, filepath.Join(root, "projects", "atlas", "knowledge", "untracked.md"), "untracked")
	page = do(t, h, "GET", pageURL, nil).Body.String()
	detail := do(t, h, "GET", "/chore/"+second, nil).Body.String()
	if !strings.Contains(page, "see chore details for the current path check") || !strings.Contains(detail, "directory has content") {
		t.Fatal("checkout-only path inspection was not delegated to the detail")
	}
	t.Log("trigger, judged, cooldown and spent one-time conditions matched the chore views; the unchecked live path linked to detail")
}

func TestProjectActivityMoveAfterChoreAdoption(t *testing.T) {
	root := activityRecoveryJournal(t)
	h := activityHandler(t, root)
	reviewChoreCommand(t, "chore", "edit", "atlas/weekly", "--cadence=", "--cooldown=", "--once-if-missing=digital-twin")
	rewriteEditor(t, "# Existing owner\n\nPark before review.\n")
	reviewChoreCommand(t, "sdlc", "new", "atlas/weekly", "--seed", "--park")
	reviewed := activityRun(t, root, "atlas", "reviewed", trailers.Block{})
	commitReview(t, root, reviewed, `{"status":"ready"}`)
	applyReviewChores(root, reviewed, io.Discard)
	if doc, err := docket.Read(root); err != nil || docket.IndexOf(doc.Entries, "atlas/weekly") < 0 {
		t.Fatalf("review did not adopt the run: %v", err)
	}
	reviewChoreCommand(t, "docket", "rm", "atlas/weekly")
	reviewChoreCommand(t, "run", "move", "atlas/weekly", "other")
	page := assertOutsideReaders(t, root, h, "atlas", nil, "")
	if !strings.Contains(page, "admission spent") || strings.Contains(page, "Open outside activity run") {
		t.Fatal("move lost or misreported the recorded one-time admission")
	}
	if check := reviewChoreCommand(t, "chore", "check", "atlas/weekly"); !strings.Contains(check, "admission spent") {
		t.Fatal(check)
	}
	reviewChoreCommand(t, "run", "move", "other/weekly", "atlas")
	assertOutsideReaders(t, root, h, "atlas", nil, "")
	activity := do(t, h, "GET", "/projects/atlas/activity?source=outside", nil).Body.String()
	if !strings.Contains(activity, `Open run <a href="/run/atlas/weekly"`) || strings.Contains(activity, "Open outside activity run") {
		t.Fatal("adopted owner should remain a schedule link")
	}
	t.Log("production review adopted the parked owner, a move preserved spent admission, and a move back recovered the schedule link without publishing an outside band")
}

func TestReviewOneTimeDocketRemovalSurvivesMove(t *testing.T) {
	for _, scenario := range []string{"automatic seed", "manual chore open", "matching parked run", "never queued"} {
		t.Run(scenario, func(t *testing.T) {
			root := activityRecoveryJournal(t)
			h := activityHandler(t, root)
			reviewed := activityRun(t, root, "atlas", "reviewed", trailers.Block{})
			commitReview(t, root, reviewed, `{"status":"ready"}`)
			key := "atlas/weekly"
			owner := key
			if scenario == "automatic seed" {
				key = "atlas/seed-digital-twin"
				owner = key
				applyReviewChores(root, reviewed, io.Discard)
			} else {
				gittest.WriteAndCommit(t, root, "projects/atlas/digital-twin/vision.md", "# Existing twin", "Save twin")
				reviewChoreCommand(t, "chore", "edit", key, "--cadence=", "--cooldown=", "--once-if-missing=knowledge")
				if scenario == "matching parked run" {
					owner = "atlas/weekly-2026-12-30"
					rewriteEditor(t, "# Parked work\n\nA matching manual owner.\n")
					reviewChoreCommand(t, "sdlc", "new", owner, "--seed", "--park")
				} else {
					reviewChoreCommand(t, "chore", "open", key, "--now", "--park")
				}
				if scenario != "never queued" {
					reviewChoreCommand(t, "docket", "add", owner)
				}
			}
			if scenario != "never queued" {
				expectReviewDocket(t, root, "- "+owner+"\n")
				reviewChoreCommand(t, "docket", "rm", owner)
			}
			reviewChoreCommand(t, "run", "move", owner, "other")
			if scenario == "never queued" {
				reviewChoreCommand(t, "docket", "add", "other/weekly")
				reviewChoreCommand(t, "docket", "rm", "other/weekly")
				applyReviewChores(root, reviewed, io.Discard)
				doc, err := docket.Read(root)
				if err != nil || len(doc.Entries) != 1 || !strings.HasPrefix(doc.Entries[0].Key(), key+"-") {
					t.Fatalf("foreign docket history spent local admission: %q, %v", doc.Body, err)
				}
				return
			}
			assertSpent := func() {
				t.Helper()
				before := gittest.HeadSHA(t, root)
				applyReviewChores(root, reviewed, io.Discard)
				expectReviewDocket(t, root, "")
				if gittest.HeadSHA(t, root) != before {
					t.Fatal("a passing review admitted the removed owner again")
				}
			}
			assertSpent()
			if got := reviewChoreCommand(t, "chore", "check", key); !strings.Contains(got, "admission spent") {
				t.Fatal(got)
			}
			if key == "atlas/weekly" {
				page := assertOutsideReaders(t, root, h, "atlas", nil, "")
				if !strings.Contains(page, "admission spent") || strings.Contains(page, "Open outside activity run") {
					t.Fatal("Activity lost the spent admission or listed the departed run")
				}
			}
			_, slug, _ := strings.Cut(owner, "/")
			reviewChoreCommand(t, "run", "move", "other/"+slug, "atlas")
			assertSpent()
			reviewChoreCommand(t, "run", "move", owner, "other")
			rewriteEditor(t, "# Replacement\n\nOrdinary work.\n")
			reviewChoreCommand(t, "sdlc", "new", "replacement/"+slug, "--seed", "--park")
			reviewChoreCommand(t, "run", "move", "replacement/"+slug, "atlas")
			assertSpent()
			t.Log("passing review kept the docket empty after departure, return and reuse of the old address")
		})
	}
}

func TestProjectActivityPartialSettingsManagement(t *testing.T) {
	root := activityRecoveryJournal(t)
	h := activityHandler(t, root)
	const pageURL = "/projects/atlas/activity"
	const detailURL = "/chore/atlas/weekly"
	const setupURL = "/projects/atlas/chores/new?template=outside-activity"
	activityMerge(t, root, "atlas", "landing", "Independent landing", "")
	publishActivityTestBand(t, root, "known-summary")
	path := "projects/atlas/project.json"
	config := `{"id":"atlas","default_branch":"trunk","remote":"/source"}`
	badSibling := "projects/atlas/chores/unreadable/chore.json"
	gittest.WriteAndCommit(t, root, path, "{bad", "Damage project settings")
	manage := func(want string) {
		t.Helper()
		page := do(t, h, "GET", pageURL, nil)
		if page.Code != 200 || !strings.Contains(page.Body.String(), want) ||
			!strings.Contains(page.Body.String(), "Independent landing") || !strings.Contains(page.Body.String(), "known-summary") ||
			!strings.Contains(page.Body.String(), `href="`+detailURL+`">Manage summaries`) {
			t.Fatalf("partial settings hid rows, error or management: %d %s", page.Code, page.Body.String())
		}
		activityPage := do(t, h, "GET", pageURL+"?source=outside", nil)
		if activityPage.Code != 200 || !strings.Contains(activityPage.Body.String(), `href="`+detailURL+`">Manage chore`) {
			t.Fatal("outside filter lost its management link")
		}
		if rr := do(t, h, "GET", setupURL, nil); rr.Code != 303 || rr.Header().Get("Location") != detailURL {
			t.Fatalf("single installation setup redirect: %d %q", rr.Code, rr.Header().Get("Location"))
		}
		if rr := do(t, h, "GET", detailURL, nil); rr.Code != 200 || !strings.Contains(rr.Body.String(), `href="`+detailURL+`/edit"`) {
			t.Fatalf("management destination returned %d: %s", rr.Code, rr.Body.String())
		}
		if rr := do(t, h, "GET", detailURL+"/edit", nil); rr.Code != 200 || !strings.Contains(rr.Body.String(), `name="cadence"`) {
			t.Fatalf("edit destination returned %d: %s", rr.Code, rr.Body.String())
		}
	}
	assertOutsideReaders(t, root, h, "atlas", []string{"atlas/known-summary"}, "activity settings "+path)
	manage("activity settings " + path)
	if rr := do(t, h, "GET", "/projects/unknown/activity", nil); rr.Code != 404 {
		t.Fatalf("unknown project returned %d", rr.Code)
	}
	gittest.WriteAndCommit(t, root, path, config, "Restore project settings")
	assertOutsideReaders(t, root, h, "atlas", []string{"atlas/known-summary"}, "")

	gittest.WriteAndCommit(t, root, badSibling, "{bad", "Damage sibling chore settings")
	manage("outside chore settings: " + badSibling)
	spec, err := chore.LoadSpec(root, "atlas", "weekly")
	if err != nil {
		t.Fatal(err)
	}
	edit := url.Values{"revision": {chore.SpecRevision(spec)}, "cadence": {"14d"}, "cooldown": {spec.Cooldown}, "prompt": {spec.Prompt}}
	if rr := do(t, h, "POST", detailURL+"/edit", edit); rr.Code != 303 || rr.Header().Get("Location") != detailURL {
		t.Fatalf("edit with a corrupt sibling: %d %s", rr.Code, rr.Body.String())
	}
	saved, err := chore.LoadSpec(root, "atlas", "weekly")
	if err != nil || saved.Cadence != "14d" || saved.Template != outsideActivity {
		t.Fatalf("edit readback: %+v %v", saved, err)
	}
	if rr := do(t, h, "POST", detailURL+"/open", url.Values{}); rr.Code != 303 || !strings.HasPrefix(rr.Header().Get("Location"), "/run/atlas/weekly") {
		t.Fatalf("opening with a corrupt sibling: %d %s", rr.Code, rr.Body.String())
	}
	bad, err := os.ReadFile(filepath.Join(root, badSibling))
	if err != nil || string(bad) != "{bad" {
		t.Fatal("the unreadable sibling was changed")
	}
	gittest.Run(t, root, "rm", "--", badSibling)
	gittest.Commit(t, root, "Remove corrupt sibling")
	if rr := do(t, h, "GET", pageURL, nil); strings.Contains(rr.Body.String(), "Some activity could not be read") {
		t.Fatal("restoring readable settings did not recover the page")
	}
	t.Log("both management links and the single-install redirect reached an editable chore while the bad settings were present")
}

func TestProjectActivityRegistrationEvidence(t *testing.T) {
	root := activityRecoveryJournal(t)
	h := activityHandler(t, root)
	reviewChoreCommand(t, "chore", "rm", "atlas/weekly")
	activityMerge(t, root, "atlas", "landing", "Independent landing", "")
	const path = "projects/atlas/project.json"
	for _, tc := range []struct{ body, problem string }{
		{"{}", "has no remote"},
		{`{"default_branch":"trunk"}`, "has no remote"},
		{`{"remote":"/source"}`, "missing default branch"},
		{"null", "has no remote"},
	} {
		gittest.WriteAndCommit(t, root, path, tc.body, "Damage project settings")
		page := assertOutsideReaders(t, root, h, "atlas", nil, tc.problem)
		mixed := do(t, h, "GET", "/projects/atlas/activity", nil).Body.String()
		if !strings.Contains(page, "could not establish where the next summary should start") ||
			!strings.Contains(page, "Set up outside activity") || strings.Contains(page, "starting with the first commit") ||
			!strings.Contains(mixed, "Independent landing") {
			t.Fatalf("settings %s hid independent evidence or advertised a first import", tc.body)
		}
	}
	gittest.WriteAndCommit(t, root, path, `{"id":"atlas","remote":"/source","default_branch":"trunk"}`, "Restore project settings")
	if page := assertOutsideReaders(t, root, h, "atlas", nil, ""); !strings.Contains(page, "starting with the first commit") {
		t.Fatal("restoring the registration did not recover setup guidance")
	}
	t.Log("pinned registration failures stopped the CLI and registered lookups and qualified web setup until both fields were restored")
}

func TestProjectActivityQueueGuidanceWithBrokenRegister(t *testing.T) {
	root := activityRecoveryJournal(t)
	h := activityHandler(t, root)
	const qualified = "when project and chore settings are readable across the register"
	const unavailable = "Automatic queueing is unavailable while chore settings are incomplete"
	assertQueueGuidance := func(want, omit string) string {
		t.Helper()
		page := do(t, h, "GET", "/projects/atlas/activity?source=outside", nil).Body.String()
		if !strings.Contains(page, want) || strings.Contains(page, omit) ||
			!strings.Contains(page, `href="/chore/atlas/weekly">Manage chore`) {
			t.Fatalf("expected %q and management, without %q", want, omit)
		}
		return page
	}
	assertBlocked := func() {
		t.Helper()
		decisions, log := dueWithLog(t, newHeartbeatGate(root))
		if len(decisions) == 0 || decisions[0].Ride {
			t.Fatalf("broken register offered a ride: %+v, %s", decisions, log)
		}
		var diag bytes.Buffer
		if got := openDueMechanicalChores(root, "atlas", &diag); len(got) != 0 || !strings.Contains(diag.String(), "read chore states") {
			t.Fatalf("broken register opened %v: %s", got, &diag)
		}
	}
	assertQueueGuidance(qualified, unavailable)
	const sibling = "projects/atlas/chores/broken/"
	gittest.WriteAndCommit(t, root, sibling+"prompt.md", "# Incomplete chore\n", "Save orphaned prompt")
	if page := assertQueueGuidance(unavailable, qualified); !strings.Contains(page, "read chore.json") {
		t.Fatal("missing sibling manifest was invisible")
	}
	assertBlocked()
	for _, bad := range []string{"{bad", `{"cadence":"bad"}`, `{"cadence":"1d","cooldown":"7d"}`} {
		gittest.WriteAndCommit(t, root, sibling+"chore.json", bad, "Break sibling schedule")
		if page := assertQueueGuidance(unavailable, qualified); !strings.Contains(page, "outside chore settings") {
			t.Fatalf("bad sibling %s lacked a diagnostic", bad)
		}
		assertBlocked()
	}
	// A recorded removal may leave other tracked content in the directory.
	gittest.Run(t, root, "rm", "--", sibling+"chore.json")
	gittest.Commit(t, root, "Remove sibling definition")
	assertOutsideReaders(t, root, h, "atlas", nil, "")
	const cross = "projects/other/chores/broken/chore.json"
	gittest.WriteAndCommit(t, root, cross, `{"cadence":"bad"}`, "Break other project's register")
	if page := assertQueueGuidance(qualified, unavailable); strings.Contains(page, "other/chores") {
		t.Fatal("project-local page depended on a foreign chore definition")
	}
	assertBlocked()
	gittest.WriteAndCommit(t, root, cross, `{"when":"When the release changes"}`, "Restore global register")
	decisions, log := dueWithLog(t, newHeartbeatGate(root))
	if len(decisions) == 0 || !decisions[0].Ride || decisions[0].Reason != "a mechanical chore is due: atlas/weekly" {
		t.Fatalf("restored register did not recover discovery: %+v, %s", decisions, log)
	}
	docketBookkeeping(root, io.Discard, io.Discard)
	expectReviewDocket(t, root, "- atlas/weekly\n")
	t.Log("missing, malformed and invalid same-project settings and a broken foreign schedule blocked discovery and docket opening until recovery")
}

func TestProjectActivityReferencesUseQueryRevision(t *testing.T) {
	root := activityRecoveryJournal(t)
	h := activityHandler(t, root)
	const atlas = "projects/atlas/project.json"
	projectSettings := func(repo string) string {
		return fmt.Sprintf(`{"id":"atlas","remote":"https://github.com/org/%s.git","default_branch":"trunk"}`, repo)
	}
	gittest.WriteAndCommit(t, root, atlas, projectSettings("before"), "Set original remote")
	for _, ref := range [][2]string{{"atlas", "bare"}, {"atlas", "qualified"}, {"other", "foreign"}} {
		activityRun(t, root, ref[0], ref[1], trailers.Block{})
	}
	band := activityRun(t, root, "atlas", "linked", trailers.Block{Chore: "atlas/weekly"})
	activityBand(t, root, band, "# Linked summary"+activityGate+"\n## Summary\n\n"+
		"See abc1234, `bare`, atlas/qualified, other/foreign and `newly-added`.\n")
	activityReceipt(t, root, band, run.StatusClosed, trailers.Block{Closed: "operator"})
	head := gittest.HeadSHA(t, root)
	read := func() string {
		t.Helper()
		rr := do(t, h, "GET", "/projects/atlas/activity?source=outside", nil)
		if rr.Code != 200 {
			t.Fatalf("Activity returned %d", rr.Code)
		}
		return rr.Body.String()
	}
	oldLinks := []string{`href="https://github.com/org/before/commit/abc1234"`,
		`<code><a href="/run/atlas/bare">bare</a></code>`,
		`href="/run/atlas/qualified">atlas/qualified</a>`, `href="/run/other/foreign">other/foreign</a>`}
	newLinks := []string{`href="https://github.com/org/after/commit/abc1234"`,
		`<code><a href="/run/atlas/newly-added">newly-added</a></code>`}
	assertLinks := func(body string, want, omit []string) {
		t.Helper()
		for _, href := range want {
			if !strings.Contains(body, href) {
				t.Errorf("missing %s", href)
			}
		}
		for _, href := range omit {
			if strings.Contains(body, href) {
				t.Errorf("unexpected %s", href)
			}
		}
	}
	assertLinks(read(), oldLinks, newLinks)
	gittest.WriteFile(t, filepath.Join(root, atlas), projectSettings("after"))
	for _, ref := range [][2]string{{"atlas", "bare"}, {"atlas", "qualified"}, {"other", "foreign"}} {
		gittest.WriteFile(t, filepath.Join(root, run.Dir(ref[0], ref[1]), "run.json"), "{bad")
	}
	if err := run.Save(root, &run.Metadata{Project: "atlas", ID: "newly-added", Workflow: sdlcWorkflow, Status: run.StatusInProgress}); err != nil {
		t.Fatal(err)
	}
	assertLinks(read(), oldLinks, newLinks)
	if got := gittest.HeadSHA(t, root); got != head {
		t.Fatal("checkout edits or Activity read changed journal HEAD")
	}
	gittest.Run(t, root, "add", "--", "projects")
	gittest.Commit(t, root, "Publish changed reference metadata")
	assertLinks(read(), newLinks, oldLinks)
	t.Log("fixed-HEAD checkout edits, damage and untracked metadata left all four links stable; committing the changes updated the links")
}
