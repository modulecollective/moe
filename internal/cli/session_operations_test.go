package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/session"
)

func TestScopedSessionRecoveryDiagnosisAndRetry(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	s, err := session.Open(root, "tele", "work", "design")
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteAndCommit(t, s.WorktreePath, run.ContentPath("tele", "work", "design"), "# Keep this canvas\n", "author design")
	writeDeadClaim(t, s, false)
	writeFile(t, filepath.Join(s.WorktreePath, "operator-scratch"), "retain")
	unrelated := "session/tele/unrelated/design"
	gittest.Run(t, root, "branch", unrelated)
	catalog := mustCommandCatalog(root)
	diagnosis, err := diagnoseRun(context.Background(), root, runTargetRequest{"tele", "work"})
	if err != nil || len(diagnosis.Sessions) != 1 || len(diagnosis.Sessions[0].Unlanded) != 1 || len(diagnosis.Sessions[0].Changes) != 1 {
		t.Fatalf("diagnosis: %+v %v", diagnosis, err)
	}
	seen := diagnosis.Sessions[0]
	guard, err := runowner.Acquire(root, "tele", "work")
	if err != nil {
		t.Fatal(err)
	}
	a := actionForSession(t, "session_resolve", seen)
	origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "message", Action: "resolve"}
	result, err := testTool(catalog, a.Kind).Apply(context.Background(), a, origin)
	if err != nil || result.State != "refused" {
		t.Fatalf("live owner: %+v %v", result, err)
	}
	if err := guard.Release(); err != nil {
		t.Fatal(err)
	}
	result, err = testTool(catalog, a.Kind).Apply(context.Background(), a, origin)
	if err != nil || result.State != "refused" || !strings.Contains(result.Detail, "local work") {
		t.Fatalf("resolve did not preserve dirty work: %+v %v", result, err)
	}
	if err := os.Remove(filepath.Join(s.WorktreePath, "operator-scratch")); err != nil {
		t.Fatal(err)
	}
	result, err = testTool(catalog, a.Kind).Apply(context.Background(), a, origin)
	if err != nil || result.State != "refused" || !strings.Contains(result.Detail, "changed") {
		t.Fatalf("stale inspection: %+v %v", result, err)
	}
	var out, stderr bytes.Buffer
	if code := Run([]string{"session", "resolve", s.Branch}, &out, &stderr); code != 0 {
		t.Fatalf("CLI resolve: %d %s", code, stderr.String())
	}
	if got := gittest.Output(t, root, "show", "HEAD:"+run.ContentPath("tele", "work", "design")); !strings.Contains(got, "Keep this canvas") {
		t.Fatalf("resolve lost canvas: %q", got)
	}

	replacement, err := session.Open(root, "tele", "work", "design")
	if err != nil {
		t.Fatal(err)
	}
	writeDeadClaim(t, replacement, false)
	oldDiscard := actionForSession(t, "session_abandon", seen)
	origin.Action = "discard"
	result, err = testTool(catalog, oldDiscard.Kind).Apply(context.Background(), oldDiscard, origin)
	if err != nil || result.State != "refused" || !strings.Contains(result.Detail, "changed") {
		t.Fatalf("replacement abandon: %+v %v", result, err)
	}
	writeFile(t, filepath.Join(replacement.WorktreePath, "discard-me"), "discard")
	newState, err := session.InspectRecovery(replacement, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	discard := actionForSession(t, "session_abandon", sessionEvidence{RecoveryState: newState})
	result, err = testTool(catalog, discard.Kind).Apply(context.Background(), discard, origin)
	if err != nil || result.State != "abandoned" {
		t.Fatalf("discard: %+v %v", result, err)
	}
	recovered, err := testTool(catalog, discard.Kind).Recover(context.Background(), discard, origin)
	if err != nil || recovered != result {
		t.Fatalf("lost reply: %+v %v; want %+v", recovered, err, result)
	}
	if git.HasRef(root, "refs/heads/"+replacement.Branch) {
		t.Fatal("discarded branch retained")
	}
	if _, err := os.Stat(replacement.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("discarded worktree retained: %v", err)
	}

	scoped := "session/tele/expired/design"
	gittest.Run(t, root, "branch", scoped)
	out.Reset()
	if code := Run([]string{"session", "gc", "tele/expired"}, &out, &stderr); code != 0 || !strings.Contains(out.String(), scoped) {
		t.Fatalf("scoped GC: %d %s %s", code, out.String(), stderr.String())
	}
	if git.HasRef(root, "refs/heads/"+scoped) || !git.HasRef(root, "refs/heads/"+unrelated) {
		t.Fatal("scoped GC removed the wrong branch")
	}
}

func actionForSession(t *testing.T, tool string, s sessionEvidence) conversation.Action {
	t.Helper()
	return conversation.Action{Kind: tool, Target: s.Branch, Arguments: contextRequest(t, sessionRecoveryRequest{Branch: s.Branch, Revision: s.Revision})}
}
