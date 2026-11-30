package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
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
		origin.Action = name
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
	act("chore_rm", "tele/due", choreSpecRequest{Project: "tele", Chore: "due", Revision: chore.SpecRevision(current)}, "removed")
	if _, err := os.Stat(filepath.Join(root, chore.Dir("tele", "due"), "chore.json")); !os.IsNotExist(err) {
		t.Fatalf("deleted definition remains: %v", err)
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
