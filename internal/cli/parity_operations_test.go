package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

func TestRegisteredReferenceRevisionsRecoveryAndReadParity(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	base := filepath.Join(root, "projects", "tele", "knowledge")
	catalog := mustCommandCatalog(root)
	origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "knowledge"}
	apply := func(name, target string, args any) (conversation.ActionResult, conversation.Action) {
		t.Helper()
		a := conversation.Action{Kind: name, Target: target, Arguments: contextRequest(t, args)}
		result, err := testTool(catalog, name).Apply(t.Context(), a, origin)
		if err != nil {
			t.Fatal(err)
		}
		return result, a
	}
	q := referenceWriteRequest{Project: "tele", Slug: "wire", Body: "# Wire\n\nThe first fact.\n", IndexRevision: "missing", Index: "# Topics\n\n- [Wire](topics/wire.md)\n"}
	indexRel := filepath.Join("projects", "tele", "knowledge", "index.md")
	const originalIndex = "# Topics\n"
	dirtyBase := gittest.WriteAndCommit(t, root, indexRel, originalIndex, "Start an empty knowledge index")
	writeFile(t, filepath.Join(root, indexRel), q.Index)
	q.IndexRevision = documentRevision([]byte(q.Index))
	result, _ := apply("knowledge_add", "knowledge/tele/wire", q)
	if result.State != "refused" || !strings.Contains(result.Detail, "journal: "+indexRel) || gittest.HeadSHA(t, root) != dirtyBase {
		t.Fatalf("locally indexed addition: %+v", result)
	}
	if kept, err := os.ReadFile(filepath.Join(root, indexRel)); err != nil || string(kept) != q.Index {
		t.Fatalf("local index was consumed: %q %v", kept, err)
	}
	for _, flag := range []string{"assume-unchanged", "skip-worktree"} {
		gittest.Run(t, root, "update-index", "--"+flag, "--", indexRel)
		result, _ = apply("knowledge_add", "knowledge/tele/wire", q)
		if result.State != "refused" || gittest.HeadSHA(t, root) != dirtyBase {
			t.Fatalf("%s: locally indexed addition: %+v", flag, result)
		}
		if kept, err := os.ReadFile(filepath.Join(root, indexRel)); err != nil || string(kept) != q.Index {
			t.Fatalf("%s: local index was consumed: %q %v", flag, kept, err)
		}
		gittest.Run(t, root, "update-index", "--no-"+flag, "--", indexRel)
	}
	gittest.Run(t, root, "restore", "--", indexRel)
	q.IndexRevision = documentRevision([]byte(originalIndex))
	sibling := filepath.Join(base, "topics", "local.md")
	writeFile(t, sibling, "# Local\n\nAn untracked sibling.\n")
	completeIndex := q.Index
	q.Index += "- [Local](topics/local.md)\n"
	result, _ = apply("knowledge_add", "knowledge/tele/wire", q)
	if result.State != "refused" || !strings.Contains(result.Detail, "topics/local.md") || gittest.HeadSHA(t, root) != dirtyBase {
		t.Fatalf("the proposed commit depended on an untracked topic: %+v", result)
	}
	q.Index = completeIndex
	result, a := apply("knowledge_add", "knowledge/tele/wire", q)
	if result.State != "added" {
		t.Fatalf("knowledge add: %+v", result)
	}
	firstHead := gittest.HeadSHA(t, root)
	index, err := os.ReadFile(filepath.Join(base, "index.md"))
	if err != nil || string(index) != q.Index {
		t.Fatalf("index bytes: %q %v", index, err)
	}
	files := gittest.Output(t, root, "show", "--format=", "--name-only", "HEAD")
	if !strings.Contains(files, "knowledge/index.md") || !strings.Contains(files, "knowledge/topics/wire.md") {
		t.Fatalf("topic and index did not land together: %q", files)
	}
	recovered, err := testTool(catalog, a.Kind).Recover(t.Context(), a, origin)
	if err != nil || recovered.State != result.State || recovered.Reference != result.Reference || gittest.HeadSHA(t, root) != firstHead {
		t.Fatalf("recovered: %+v %v", recovered, err)
	}
	for rel, want := range map[string]string{indexRel: q.Index, filepath.Join("projects", "tele", "knowledge", "topics", "wire.md"): q.Body} {
		if got := gittest.Output(t, root, "show", "HEAD:"+rel); got != strings.TrimSpace(want) {
			t.Fatalf("recovered commit %s = %q", rel, got)
		}
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("local topic was removed: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"knowledge", "read", "tele/wire"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "The first fact.") {
		t.Fatalf("CLI knowledge read: %d %s %s", code, stdout.String(), stderr.String())
	}
	origin.Action = "knowledge-edit"
	q.Revision, q.IndexRevision = documentRevision([]byte(q.Body)), documentRevision(index)
	q.Body = "# Wire\n\nThe new fact.\n"
	q.Index = "# Broken index\n\n- [Absent](topics/absent.md)\n"
	result, _ = apply("knowledge_edit", "knowledge/tele/wire", q)
	if result.State != "refused" || gittest.HeadSHA(t, root) != firstHead {
		t.Fatalf("invalid knowledge index changed journal: %+v", result)
	}
	q.Index = string(index)
	q.Revision = "stale"
	result, _ = apply("knowledge_edit", "knowledge/tele/wire", q)
	if result.State != "refused" || gittest.HeadSHA(t, root) != firstHead {
		t.Fatalf("stale knowledge edit changed journal: %+v", result)
	}

	const original = "---\r\ntitle: Wire\r\napplies-when: reading wire\r\ndiscovered-in: tele/runs/original\r\nformat: example\r\n---\r\n\r\n# Wire\n\nKeep metadata.\n"
	gittest.WriteAndCommit(t, root, "lore/wire.md", original, "Capture lore")
	origin.Action = "lore-edit"
	result, _ = apply("lore_edit", "lore/wire", referenceWriteRequest{Slug: "wire", Revision: documentRevision([]byte(original)), Body: "# Wire\n\nReplacement body.\n"})
	if result.State != "edited" {
		t.Fatalf("lore edit: %+v", result)
	}
	lore := gittest.Output(t, root, "show", "HEAD:lore/wire.md")
	if !strings.Contains(lore, "discovered-in: tele/runs/original\r\nformat: example\r\n") || !strings.Contains(lore, "Replacement body.") {
		t.Fatalf("provenance or original metadata lost: %q", lore)
	}
	head := gittest.HeadSHA(t, root)
	for _, item := range []struct {
		Tool string
		Args any
	}{{"lore_search", referenceRequest{Query: "replacement"}}, {"usage", usageRequest{Project: "tele"}}, {"context_use", contextUseRequest{Project: "tele"}}} {
		if _, err := testCatalogRead(root, item.Tool)(t.Context(), contextRequest(t, item.Args)); err != nil {
			t.Fatal(err)
		}
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("read-only tools wrote journal state")
	}
}

func TestRegisteredChoreDeletionAndIdeaMoveHaveDurableReceipts(t *testing.T) {
	root := conversationContextFixture(t)
	trailerstest.SeedProject(t, root, "beta")
	t.Setenv("MOE_HOME", root)
	catalog := mustCommandCatalog(root)
	origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m"}
	act := func(name, target string, args any, state string) {
		t.Helper()
		origin.Action = name + "-" + strings.ReplaceAll(target, "/", "-")
		a := conversation.Action{Kind: name, Target: target, Arguments: contextRequest(t, args)}
		tool := testTool(catalog, name)
		got, err := tool.Apply(t.Context(), a, origin)
		if err != nil || got.State != state {
			t.Fatalf("%s: %+v %v", name, got, err)
		}
		head := gittest.HeadSHA(t, root)
		gotAgain, err := tool.Recover(t.Context(), a, origin)
		if err != nil || gotAgain.State != state || gotAgain.Reference != got.Reference || gittest.HeadSHA(t, root) != head {
			t.Fatalf("%s recovery: %+v %v", name, gotAgain, err)
		}
	}
	const spec = "cadence: 30d\n---\n# Original chore\n\nKeep the prompt.\n"
	act("chore_new", "tele/due", choreSpecRequest{Project: "tele", Chore: "due", Spec: spec}, "created")
	current, err := chore.LoadSpec(root, "tele", "due")
	if err != nil || current.Cadence != "30d" {
		t.Fatalf("chore definition: %+v %v", current, err)
	}
	act("chore_edit", "tele/due", choreSpecRequest{Project: "tele", Chore: "due", Revision: chore.SpecRevision(current), Spec: "cadence: 40d\n---\n"}, "edited")
	current, err = chore.LoadSpec(root, "tele", "due")
	if err != nil || current.Prompt != "" {
		t.Fatalf("deleted prompt: %+v %v", current, err)
	}
	act("chore_skip", "tele/due", choreTargetRequest{"tele", "due"}, "skipped")
	act("chore_open", "tele/due", choreOpenRequest{"tele", "due", "force"}, "created")
	act("chore_new", "beta/review", choreSpecRequest{Project: "beta", Chore: "review", Spec: "when: Review open work.\n---\n"}, "created")
	dir := filepath.Join(root, chore.Dir("tele", "due"))
	keep := filepath.Join(dir, "operator-notes")
	writeFile(t, keep, "retain these notes")
	rm := choreSpecRequest{Project: "tele", Chore: "due", Revision: chore.SpecRevision(current)}
	origin.Action = "refused-removal"
	refused := conversation.Action{Kind: "chore_rm", Target: "tele/due", Arguments: contextRequest(t, rm)}
	if result, err := testTool(catalog, refused.Kind).Apply(t.Context(), refused, origin); err != nil || result.State != "refused" {
		t.Fatalf("registered chore removal: %+v %v", result, err)
	}
	var out, stderr bytes.Buffer
	if code := Run([]string{"chore", "rm", "tele/due"}, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "unmanaged") {
		t.Fatalf("CLI chore removal: %d %q %q", code, &out, &stderr)
	}
	if got, err := os.ReadFile(keep); err != nil || string(got) != "retain these notes" {
		t.Fatalf("chore removal altered unmanaged file: %q %v", got, err)
	}
	if err := os.Remove(keep); err != nil {
		t.Fatal(err)
	}
	act("chore_rm", "tele/due", rm, "removed")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("chore directory remains after removal: %v", err)
	}
	// Model exit after the definition commit but before the directory removal.
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	a := conversation.Action{Kind: "chore_rm", Target: "tele/due", Arguments: contextRequest(t, rm)}
	if result, err := testTool(catalog, a.Kind).Recover(t.Context(), a, origin); err != nil || result.State != "removed" {
		t.Fatalf("recover directory cleanup: %+v %v", result, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("empty directory survives recovered chore removal: %v", err)
	}
	writeFile(t, keep, "created after removal")
	if result, err := testTool(catalog, a.Kind).Recover(t.Context(), a, origin); err != nil || result.State != "removed" {
		t.Fatalf("recover beside unmanaged file: %+v %v", result, err)
	}
	if got, err := os.ReadFile(keep); err != nil || string(got) != "created after removal" {
		t.Fatalf("recovery altered unmanaged file: %q %v", got, err)
	}
	defs, err := chore.LoadAll(root)
	if err != nil || len(defs) != 1 || defs[0].Key() != "beta/review" {
		t.Fatalf("cross-project discovery: %+v %v", defs, err)
	}
	out.Reset()
	stderr.Reset()
	if code := Run([]string{"chore", "check"}, &out, &stderr); code != 0 || !strings.Contains(out.String(), "beta/review") {
		t.Fatalf("CLI chore check: %d %q %q", code, &out, &stderr)
	}

	act("open_idea", "tele/portable", openIdeaRequest{Project: "tele", Slug: "portable", Body: "# Portable\n\nKeep the idea.\n"}, "created")
	act("idea_tag", "tele/portable", ideaTagRequest{Project: "tele", Run: "portable", Scope: "design"}, "tagged")
	act("idea_move", "tele/portable", ideaMoveRequest{"tele", "portable", "beta"}, "moved")
	md, err := run.Load(root, "beta", "portable")
	if err != nil || !md.DesignOnly || md.PromoteTo != "sdlc" {
		t.Fatalf("move lost tag: %+v %v", md, err)
	}
	if _, err := os.Stat(filepath.Join(root, run.Dir("tele", "portable"))); !os.IsNotExist(err) {
		t.Fatalf("moved source remains: %v", err)
	}
	act("idea_close", "beta/portable", runTargetRequest{"beta", "portable"}, "closed")
	act("idea_reopen", "beta/portable", runTargetRequest{"beta", "portable"}, "reopened")
}

func TestRegisteredExactDesignLaunchStopsAtDesign(t *testing.T) {
	root := stageWorkspaceFixture(t)
	result, _, origin := prepareRegisteredLaunch(t, root, "sdlc_design", "tele/fix-it", conversation.StageTarget{Project: "tele", Run: "fix-it"})
	if result.State != "launching" {
		t.Fatal(result)
	}
	store := &conversation.Store{Root: root}
	id := conversation.LaunchID(origin)
	if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchDispatching, Host: "local-pty"}); err != nil {
		t.Fatal(err)
	}
	calls := conversationLaunchBackend(t, root, id)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"conversation-launch", id}, &stdout, &stderr); code != 0 {
		t.Fatalf("launch: %d %s %s", code, stdout.String(), stderr.String())
	}
	body, err := os.ReadFile(calls)
	if err != nil || !strings.Contains(string(body), "/design/") || strings.Count(string(body), "\n") != 1 {
		t.Fatalf("ran a stage outside the request: %q %v", body, err)
	}
	l, err := store.ReadLaunch(id)
	if err != nil || l.Report().State != "completed" || l.Settled() {
		t.Fatalf("stage completion and host exit were conflated: %+v %v", l, err)
	}
}

func TestRegisteredManualPulseUsesOrdinarySurveyBoundary(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	result, _, origin := prepareRegisteredLaunch(t, root, "pulse_new", conversation.ManualPulseTarget, conversation.PulseRequest{Mode: "survey"})
	if result.State != "launching" {
		t.Fatal(result)
	}
	store := &conversation.Store{Root: root}
	id := conversation.LaunchID(origin)
	if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchDispatching, Host: "local-pty"}); err != nil {
		t.Fatal(err)
	}
	calls := conversationLaunchBackend(t, root, id)
	var stdout, stderr bytes.Buffer
	for range 2 {
		if code := Run([]string{"conversation-launch", id}, &stdout, &stderr); code != 0 {
			t.Fatalf("manual pulse: %d %s %s", code, stdout.String(), stderr.String())
		}
	}
	l, err := store.ReadLaunch(id)
	ref := l.Report().Reference
	if err != nil || !strings.HasPrefix(ref, "_cabinet/pulse") || l.Report().State != "completed" {
		t.Fatalf("pulse receipt: %+v %v", l, err)
	}
	_, slug, _ := strings.Cut(ref, "/")
	md, err := run.Load(root, "_cabinet", slug)
	if err != nil || md.Workflow != pulseWorkflow || md.Status != run.StatusClosed {
		t.Fatalf("ordinary pulse did not close its survey: %+v %v", md, err)
	}
	body, err := os.ReadFile(calls)
	if err != nil || strings.Count(string(body), "\n") != 1 || !strings.Contains(string(body), "/pulse/content.md") {
		t.Fatalf("manual survey repeated or handed off work: %q %v", body, err)
	}
}

func TestRegisteredCloseRunsUnderItsOwnOwner(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	result, _, origin := prepareRegisteredLaunch(t, root, "sdlc_close", "tele/work", conversation.StageTarget{Project: "tele", Run: "work"})
	if result.State != "launching" || mustLoad(t, root, "tele", "work").Status != run.StatusInProgress {
		t.Fatalf("close did not defer execution to its owner: %+v", result)
	}
	store := &conversation.Store{Root: root}
	id := conversation.LaunchID(origin)
	if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchDispatching, Host: "local-pty"}); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"conversation-launch", id}, &stdout, &stderr); code != 0 {
		t.Fatalf("close: %d %s %s", code, stdout.String(), stderr.String())
	}
	l, err := store.ReadLaunch(id)
	if err != nil || l.Report().State != "completed" || mustLoad(t, root, "tele", "work").Status != run.StatusClosed {
		t.Fatalf("ordinary close did not settle: %+v %v", l, err)
	}
}

func TestRegisteredExactShipUsesProjectRoute(t *testing.T) {
	f := routeFixture(t, "merge")
	t.Setenv("MOE_HOME", f.root)
	t.Setenv("NO_COLOR", "1")
	// Force the later build into the same timestamp tick as the old review.
	t.Setenv("GIT_COMMITTER_DATE", "2026-11-29T00:00:00Z")
	for _, stage := range []string{"design", "build", "review"} {
		stampParityGate(t, f, stage, "First pass.")
	}
	target := conversation.StageTarget{Project: f.projectID, Run: f.runID}
	ref := f.projectID + "/" + f.runID
	result, _, origin := prepareRegisteredLaunch(t, f.root, "sdlc_push", ref, target)
	if result.State != "launching" {
		t.Fatal(result)
	}
	stampParityGate(t, f, "build", "New build.")
	main := f.originHead()
	code, stdout, stderr := dispatchParityLaunch(t, f.root, origin)
	if code != exitParked || !strings.Contains(stderr, "review stage must follow the latest build") || f.originHead() != main {
		t.Fatalf("child shipped under stale review: %d %s %s", code, stdout, stderr)
	}
	store := &conversation.Store{Root: f.root}
	id := conversation.LaunchID(origin)
	launch, err := store.ReadLaunch(id)
	if err != nil || launchHas(launch, conversation.LaunchAdmitted) || launch.Report().State != "held" {
		t.Fatalf("child launch evidence: %+v %v", launch, err)
	}
	if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchExited, ExitCode: &code}); err != nil {
		t.Fatal(err)
	}
	result, _, origin = prepareRegisteredLaunch(t, f.root, "sdlc_push", ref, target)
	if result.State != "held" || !strings.Contains(result.Detail, "review stage must follow the latest build") {
		t.Fatalf("preparation admitted stale review: %+v", result)
	}
	if _, err := store.ReadLaunch(conversation.LaunchID(origin)); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("stale review wrote a launch receipt: %v", err)
	}
	stampParityGate(t, f, "review", "Reviewed the new build.")
	result, _, origin = prepareRegisteredLaunch(t, f.root, "sdlc_push", ref, target)
	if result.State != "launching" {
		t.Fatalf("new review did not permit shipment: %+v", result)
	}
	code, stdout, stderr = dispatchParityLaunch(t, f.root, origin)
	if code != 0 || f.reloadRun().Status != run.StatusMerged || f.originHead() != f.tipSHA || strings.Contains(stdout, "cascade: review") {
		t.Fatalf("exact push did not merge the requested revision: %d %s %s", code, stdout, stderr)
	}
}

func TestRegisteredExactShipRefreshesAnExistingPR(t *testing.T) {
	realStageSession := runStageSession
	f := routeFixture(t, "pr")
	t.Setenv("MOE_HOME", f.root)
	const url = "https://github.com/owner/repo/pull/77"
	fakeGhExistingPR(t, url)
	prev := runStageSession
	runStageSession = func(_, _, stage string, _ stageSessionOpts, _, _ io.Writer) int {
		if stage != "push" {
			t.Fatalf("unexpected stage %s", stage)
		}
		writeFile(t, filepath.Join(f.root, run.ContentPath(f.projectID, f.runID, stage)), "# Push\n\n## PR body\n\nRefresh the existing PR.\n")
		return 0
	}
	t.Cleanup(func() { runStageSession = prev })
	ref := f.projectID + "/" + f.runID
	if out, stderr, code := f.runInRoot("sdlc", "push", ref); code != 0 || !strings.Contains(out, "existing PR: "+url) {
		t.Fatalf("record initial PR: %d %s %s", code, out, stderr)
	}
	if f.reloadRun().Status != run.StatusPushed {
		t.Fatal("fixture is not a pushed run")
	}
	stampParityGate(t, f, "design", "Design for PR update.")
	gittest.WriteAndCommit(t, f.clonePath, "pr-update.txt", "Update the PR.\n", "Update the PR")
	assertTip := gittest.HeadSHA(t, f.clonePath)
	pushSession := runStageSession
	runStageSession = realStageSession
	store := &conversation.Store{Root: f.root}
	for _, stage := range []string{"build", "review"} {
		result, _, origin := prepareRegisteredLaunch(t, f.root, "sdlc_"+stage, ref, conversation.StageTarget{Project: f.projectID, Run: f.runID})
		if result.State != "launching" {
			t.Fatalf("prepare %s on pushed run: %+v", stage, result)
		}
		id := conversation.LaunchID(origin)
		calls := conversationLaunchBackend(t, f.root, id)
		code, stdout, stderr := dispatchParityLaunch(t, f.root, origin)
		if code != 0 {
			t.Fatalf("%s on pushed run: %d %s %s", stage, code, stdout, stderr)
		}
		if body, err := os.ReadFile(calls); err != nil || !strings.Contains(string(body), "/"+stage+"/") || strings.Count(string(body), "\n") != 1 {
			t.Fatalf("%s backend invocation: %q %v", stage, body, err)
		}
		if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchExited, ExitCode: &code}); err != nil {
			t.Fatal(err)
		}
	}
	runStageSession = pushSession
	result, _, origin := prepareRegisteredLaunch(t, f.root, "sdlc_push", ref, conversation.StageTarget{Project: f.projectID, Run: f.runID})
	if result.State != "launching" {
		t.Fatalf("prepare existing PR: %+v", result)
	}
	code, stdout, stderr := dispatchParityLaunch(t, f.root, origin)
	if code != 0 || !strings.Contains(stdout, "existing PR: "+url) || f.reloadRun().Status != run.StatusPushed {
		t.Fatalf("refresh existing PR: %d %s %s", code, stdout, stderr)
	}
	if got := gittest.Output(t, f.origin, "rev-parse", "refs/heads/"+f.branch); got != assertTip {
		t.Fatalf("PR branch is %s, want %s", got, assertTip)
	}
	idx, err := run.BuildJournalIndex(f.root)
	if err != nil || idx.PRURL[ref] != url {
		t.Fatalf("PR projection did not retain the same URL: %v %v", idx, err)
	}
}

func stampParityGate(t *testing.T, f *pushFixture, stage, text string) {
	t.Helper()
	body := "# Verified\n\n" + text + "\n\n## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n"
	paths := []string{run.ContentPath(f.projectID, f.runID, stage)}
	if stage == "build" {
		paths = []string{
			run.ContentFilePath(f.projectID, f.runID, stage, "code.md"),
			run.ContentFilePath(f.projectID, f.runID, stage, "test.md"),
		}
	}
	for _, rel := range paths {
		writeFile(t, filepath.Join(f.root, rel), body)
	}
	gittest.Run(t, f.root, append([]string{"add", "--"}, paths...)...)
	gittest.Commit(t, f.root, "Update "+stage+" for "+f.projectID+"/"+f.runID+
		"\n\nMoE-Project: "+f.projectID+"\nMoE-Run: "+f.runID+"\nMoE-Workflow: sdlc\nMoE-Document: "+stage+"\nMoE-Kind: turn")
}

func dispatchParityLaunch(t *testing.T, root string, origin *actionorigin.Origin) (int, string, string) {
	t.Helper()
	store := &conversation.Store{Root: root}
	id := conversation.LaunchID(origin)
	if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchDispatching, Host: "local-pty"}); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := Run([]string{"conversation-launch", id}, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestRegisteredPromotionRefusesCabinetOnBothSurfaces(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	var out, stderr bytes.Buffer
	target := project.RootID + "/backlog"
	if err := ensureRootProject(root, project.RootID); err != nil {
		t.Fatal(err)
	}
	if _, err := runopen.Open(root, project.RootID, run.Options{ID: "backlog", Workflow: "idea", SeedDocs: map[string]string{"idea": "# Idea\n\nKeep it open.\n"}}); err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, root)
	stderr.Reset()
	if code := Run([]string{"sdlc", "new", "--park", "--from-idea", target}, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "has no submodule") {
		t.Fatalf("CLI promotion: %d %q", code, &stderr)
	}
	a := conversation.Action{Kind: "idea_promote", Target: target, Arguments: contextRequest(t, runTargetRequest{project.RootID, "backlog"})}
	origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "message", Action: "promote"}
	result, err := testTool(mustCommandCatalog(root), a.Kind).Apply(t.Context(), a, origin)
	md, loadErr := run.Load(root, project.RootID, "backlog")
	if err != nil || result.State != "refused" || !strings.Contains(result.Detail, "has no submodule") || loadErr != nil || md.Status != run.StatusInProgress || gittest.HeadSHA(t, root) != head {
		t.Fatalf("cabinet promotion altered the journal or idea: %+v %v, %+v %v", result, err, md, loadErr)
	}
}

func TestCLIAndRegisteredWritersProduceEquivalentProjectRecords(t *testing.T) {
	terminal := conversationContextFixture(t)
	chat := conversationContextFixture(t)
	t.Setenv("MOE_HOME", terminal)
	stubEditor(t)
	commands := [][]string{
		{"idea", "new", "tele/idea-parity"},
		{"intent", "new", "tele/intent-parity"},
		{"sdlc", "new", "--park", "tele/run-parity"},
		{"chore", "new", "tele/chore-parity", "--cadence", "30d"},
	}
	for _, args := range commands {
		var stdout, stderr bytes.Buffer
		if code := Run(args, &stdout, &stderr); code != 0 {
			t.Fatalf("CLI %v: %d %s %s", args, code, stdout.String(), stderr.String())
		}
	}
	catalog := mustCommandCatalog(chat)
	for _, call := range []struct {
		Tool, Target string
		Arguments    any
	}{
		{"open_idea", "tele/idea-parity", openIdeaRequest{Project: "tele", Slug: "idea-parity", Body: "# idea-parity\n"}},
		{"intent_new", "tele/intent-parity", intentOpenRequest{Project: "tele", Slug: "intent-parity", Body: "# intent-parity\n"}},
		{"sdlc_new", "tele/run-parity", parkedRunRequest{Project: "tele", Slug: "run-parity"}},
		{"chore_new", "tele/chore-parity", choreSpecRequest{Project: "tele", Chore: "chore-parity", Spec: "cadence: 30d\n---\n# chore-parity\n"}},
	} {
		origin := &actionorigin.Origin{Conversation: "chat", Turn: "turn", Message: "message", Action: call.Tool}
		a := conversation.Action{Kind: call.Tool, Target: call.Target, Arguments: contextRequest(t, call.Arguments)}
		res, err := testTool(catalog, call.Tool).Apply(t.Context(), a, origin)
		if err != nil || res.State != "created" || res.Reference != call.Target {
			t.Fatalf("registered %s: %+v %v", call.Tool, res, err)
		}
	}
	for _, rel := range []string{
		run.ContentPath("tele", "idea-parity", "idea"),
		run.ContentPath("tele", "intent-parity", "intent"),
		filepath.Join(chore.Dir("tele", "chore-parity"), "chore.json"),
		filepath.Join(chore.Dir("tele", "chore-parity"), "prompt.md"),
	} {
		a, errA := os.ReadFile(filepath.Join(terminal, rel))
		b, errB := os.ReadFile(filepath.Join(chat, rel))
		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			t.Fatalf("%s: CLI %q (%v), MCP %q (%v)", rel, a, errA, b, errB)
		}
	}
	for _, root := range []string{terminal, chat} {
		md := mustLoad(t, root, "tele", "run-parity")
		if md.Status != run.StatusInProgress || len(md.Documents) != 0 {
			t.Fatalf("parked creation admitted execution: %+v", md)
		}
	}
}

func TestRegisteredWriteRollbackLeavesChoreDiscoveryAndIdeaRetryUsable(t *testing.T) {
	root := conversationContextFixture(t)
	trailerstest.SeedProject(t, root, "beta")
	if _, err := runopen.Open(root, "tele", run.Options{ID: "portable", Workflow: "idea", SeedDocs: map[string]string{"idea": "# Portable\n\nKeep this.\n"}}); err != nil {
		t.Fatal(err)
	}
	catalog := mustCommandCatalog(root)
	apply := func(name, target string, request any) (conversation.ActionResult, error) {
		t.Helper()
		origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: name + "-" + strings.ReplaceAll(target, "/", "-")}
		return testTool(catalog, name).Apply(t.Context(), conversation.Action{Kind: name, Target: target, Arguments: contextRequest(t, request)}, origin)
	}
	newChore := func(slug string) (conversation.ActionResult, error) {
		return apply("chore_new", "tele/"+slug, choreSpecRequest{Project: "tele", Chore: slug, Spec: "when: When requested.\n---\n"})
	}
	if result, err := newChore("present"); err != nil || result.State != "created" {
		t.Fatalf("seed chore: %+v %v", result, err)
	}
	hooks := t.TempDir()
	hook := filepath.Join(hooks, "pre-commit")
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nmkdir -p scratch\nprintf keep > scratch/operator-note\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, root)
	if got, err := newChore("rejected"); err == nil {
		t.Fatalf("hook failure returned success: %+v", got)
	}
	chores, err := chore.LoadAll(root)
	if err != nil || len(chores) != 1 {
		t.Fatalf("discovery after rejected chore: %+v %v", chores, err)
	}
	move := func() (conversation.ActionResult, error) {
		return apply("idea_move", "tele/portable", ideaMoveRequest{"tele", "portable", "beta"})
	}
	if got, err := move(); err == nil {
		t.Fatalf("hook failure returned success: %+v", got)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("rejected commits advanced HEAD")
	}
	if got, err := os.ReadFile(filepath.Join(root, "scratch", "operator-note")); err != nil || string(got) != "keep" {
		t.Fatalf("unrelated data lost: %q %v", got, err)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if got, err := move(); err != nil || got.State != "moved" {
		t.Fatalf("retry did not reach move: %+v %v", got, err)
	}
	if got, err := newChore("rejected"); err != nil || got.State != "created" {
		t.Fatalf("retry did not reach chore creation: %+v %v", got, err)
	}
}
