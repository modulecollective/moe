package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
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
	gittest.WriteFile(t, filepath.Join(s.WorktreePath, "operator-scratch"), "retain")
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
	fresh, err := session.InspectRecovery(s, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := Run([]string{"session", "resolve", s.Branch, "--revision", fresh.Revision}, &out, &stderr); code != 0 {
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
	gittest.WriteFile(t, filepath.Join(replacement.WorktreePath, "discard-me"), "discard")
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

// Keep both adapters on the same locked inspection contract. A byte edit and a
// substituted checkout below leave the ref, claim and Git status unchanged.
func TestSessionAbandonPreservesChangesAndUncertainOwners(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	s, err := session.Open(root, "tele", "work", "design")
	if err != nil {
		t.Fatal(err)
	}
	tip := gittest.Output(t, root, "rev-parse", s.Branch)
	scratch := filepath.Join(s.WorktreePath, "scratch")
	gittest.WriteFile(t, scratch, "first bytes")
	inspect := func() session.RecoveryState {
		t.Helper()
		state, err := session.InspectRecovery(s, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	catalog := mustCommandCatalog(root)
	origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "message", Action: "discard"}
	assertRefused := func(state session.RecoveryState, reason, wantContents string) {
		t.Helper()
		args := []string{"session", "abandon", s.Branch}
		if state.Revision != "" {
			args = append(args, "--revision", state.Revision)
		}
		var out, stderr bytes.Buffer
		if code := Run(args, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), reason) {
			t.Fatalf("CLI: exit=%d stdout=%q stderr=%q", code, &out, &stderr)
		}
		if state.Revision != "" {
			a := actionForSession(t, "session_abandon", sessionEvidence{RecoveryState: state})
			result, err := testTool(catalog, a.Kind).Apply(t.Context(), a, origin)
			if err != nil || result.State != "refused" || !strings.Contains(result.Detail, reason) {
				t.Fatalf("registered abandon: %+v %v", result, err)
			}
		}
		if got := gittest.Output(t, root, "rev-parse", s.Branch); got != tip {
			t.Fatalf("discard refusal changed branch: %s -> %s", tip, got)
		}
		if got, err := os.ReadFile(scratch); err != nil || string(got) != wantContents {
			t.Fatalf("discard refusal lost local work: %q %v", got, err)
		}
	}

	assertRefused(inspect(), "no recorded claim", "first bytes")
	uncertainGCClaim(t, s, "live")
	assertRefused(inspect(), "recorded owner is live", "first bytes")
	writeDeadClaim(t, s, false)
	assertRefused(session.RecoveryState{}, "requires --revision", "first bytes")
	seen := inspect()
	gittest.WriteFile(t, scratch, "other bytes")
	current := inspect()
	if len(seen.Changes) != 1 || len(current.Changes) != 1 || seen.Changes[0] != current.Changes[0] {
		t.Fatalf("fixture changed Git status: %+v -> %+v", seen.Changes, current.Changes)
	}
	assertRefused(seen, "changed since inspection", "other bytes")

	original := filepath.Join(t.TempDir(), "original")
	if err := os.Rename(s.WorktreePath, original); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(s.WorktreePath, os.DirFS(original)); err != nil {
		t.Fatal(err)
	}
	assertRefused(current, "changed since inspection", "other bytes")
}

func TestResolveRequiresStoppedOwnerAndPreservesHiddenWork(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	s, err := session.Open(root, "tele", "work", "design")
	if err != nil {
		t.Fatal(err)
	}
	rel := run.ContentPath("tele", "work", "design")
	tip := gittest.WriteAndCommit(t, s.WorktreePath, rel, "# Authored turn\n", "Author design")
	head := gittest.HeadSHA(t, root)
	tool := testTool(mustCommandCatalog(root), "session_resolve")
	origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "resolve"}
	refuse := func(reason string) {
		t.Helper()
		state, err := session.InspectRecovery(s, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		a := actionForSession(t, "session_resolve", sessionEvidence{RecoveryState: state})
		got, err := tool.Apply(t.Context(), a, origin)
		if err != nil || got.State != "refused" || !strings.Contains(got.Detail, reason) {
			t.Fatalf("registered resolve: %+v %v", got, err)
		}
		var out, stderr bytes.Buffer
		if code := Run([]string{"session", "resolve", s.Branch, "--revision", state.Revision}, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), reason) {
			t.Fatalf("CLI resolve: %d %q %q", code, &out, &stderr)
		}
		if gittest.HeadSHA(t, root) != head || gittest.Output(t, root, "rev-parse", s.Branch) != tip {
			t.Fatal("refusal moved a ref")
		}
	}
	refuse("no recorded claim")
	writeDeadClaim(t, s, false)
	var out, stderr bytes.Buffer
	if code := Run([]string{"session", "resolve", s.Branch}, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "requires --revision") {
		t.Fatalf("CLI resolve accepted missing revision: %d %q %q", code, &out, &stderr)
	}
	exclude := gittest.Output(t, s.WorktreePath, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
	gittest.WriteFile(t, exclude, "operator-draft\n")
	draft := filepath.Join(s.WorktreePath, "operator-draft")
	gittest.WriteFile(t, draft, "ignored operator draft")
	refuse("operator-draft")
	if got, err := os.ReadFile(draft); err != nil || string(got) != "ignored operator draft" {
		t.Fatalf("ignored work lost: %q %v", got, err)
	}
	if err := os.Remove(draft); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, s.WorktreePath, "update-index", "--assume-unchanged", "--", rel)
	path := filepath.Join(s.WorktreePath, rel)
	gittest.WriteFile(t, path, "# Hidden edit\n")
	refuse(rel)
	if got, err := os.ReadFile(path); err != nil || string(got) != "# Hidden edit\n" {
		t.Fatalf("hidden tracked work lost: %q %v", got, err)
	}
}

func TestResolveAfterStageSkillMaterialization(t *testing.T) {
	for _, caller := range []string{"cli", "registered"} {
		t.Run(caller, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			gittest.Run(t, root, "config", "core.autocrlf", "true")
			s, err := session.Open(root, "tele", "work", "design")
			if err != nil {
				t.Fatal(err)
			}
			runJSON := filepath.Join(run.Dir("tele", "work"), "run.json")
			runPath := filepath.Join(s.WorktreePath, runJSON)
			rawRun, err := os.ReadFile(runPath)
			if err != nil {
				t.Fatal(err)
			}
			indexRun, err := git.Output(s.WorktreePath, "show", "HEAD:"+runJSON)
			if err != nil || !bytes.Contains(rawRun, []byte("\r\n")) || strings.ReplaceAll(string(rawRun), "\r\n", "\n") != indexRun {
				t.Fatalf("expected CRLF from Git's checkout: %q %v", rawRun, err)
			}
			stage := stageSession{md: mustLoad(t, root, "tele", "work")}
			if err := stage.materializeSkills(s.WorktreePath, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			rel := run.ContentPath("tele", "work", "design")
			tip := gittest.WriteAndCommit(t, s.WorktreePath, rel, "# Authored turn\n", "Author design")
			writeDeadClaim(t, s, false)
			const skill = "skills/moe-context/SKILL.md"
			before, err := os.ReadFile(filepath.Join(s.WorktreePath, ".codex", skill))
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{skill: string(before), ".gitignore": "*\n"}
			if caller == "registered" {
				want[skill] += "\nLocal skill edit.\n"
				want["skills/moe-context/draft.md"] = "Keep ignored local work.\n"
				for path, body := range want {
					gittest.WriteFile(t, filepath.Join(s.WorktreePath, ".codex", path), body)
				}
			}
			if files := gittest.Output(t, s.WorktreePath, "status", "--porcelain"); files != "" {
				t.Fatalf("ignored generated files show in Git status: %q", files)
			}
			rows, err := readSessionEvidence(t.Context(), root, sessionListRequest{Target: "tele/work"})
			if err != nil || len(rows) != 1 || rows[0].Ownership != "stopped" || len(rows[0].Changes) < 5 {
				t.Fatalf("session inspection: %+v %v", rows, err)
			}
			for _, change := range rows[0].Changes {
				if !strings.HasPrefix(change.Path, ".codex/") {
					t.Fatalf("clean translated file reported as local work: %+v", change)
				}
			}
			main := gittest.HeadSHA(t, root)
			edited := string(rawRun) + "\r\n"
			gittest.WriteFile(t, runPath, edited)
			var kept string
			if caller == "cli" {
				var out, stderr bytes.Buffer
				args := []string{"session", "resolve", s.Branch, "--revision", rows[0].Revision}
				if code := Run(args, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "changed since inspection") || gittest.HeadSHA(t, root) != main {
					t.Fatalf("stale CLI resolve: %d %s %s", code, &out, &stderr)
				}
				if got, err := os.ReadFile(runPath); err != nil || string(got) != edited {
					t.Fatalf("stale CLI resolve changed the edit: %q %v", got, err)
				}
				gittest.WriteFile(t, runPath, string(rawRun))
				stderr.Reset()
				if code := Run(args, &out, &stderr); code != 0 || !strings.Contains(out.String(), "resolved "+s.Branch) {
					t.Fatalf("CLI resolve: %d %s %s", code, &out, &stderr)
				}
				var ok bool
				kept, ok = strings.CutPrefix(strings.TrimSpace(stderr.String()), "session: residual files preserved at ")
				if !ok {
					t.Fatalf("missing recovery path: %s", &stderr)
				}
			} else {
				a := actionForSession(t, "session_resolve", rows[0])
				tool := testTool(mustCommandCatalog(root), a.Kind)
				origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "stale"}
				if result, err := tool.Apply(t.Context(), a, origin); err != nil || result.State != "refused" || !strings.Contains(result.Detail, "changed since inspection") || gittest.HeadSHA(t, root) != main {
					t.Fatalf("stale registered resolve: %+v %v", result, err)
				}
				if got, err := os.ReadFile(runPath); err != nil || string(got) != edited {
					t.Fatalf("stale registered resolve changed the edit: %q %v", got, err)
				}
				gittest.WriteFile(t, runPath, string(rawRun))
				origin.Action = "resolve"
				result, err := tool.Apply(t.Context(), a, origin)
				if err != nil || result.State != "resolved" {
					t.Fatalf("registered resolve: %+v %v", result, err)
				}
				again, err := tool.Recover(t.Context(), a, origin)
				if err != nil || again != result {
					t.Fatalf("registered resolve retry: %+v %v", again, err)
				}
				kept = result.Detail
			}
			if gittest.HeadSHA(t, root) != tip || git.HasRef(root, "refs/heads/"+s.Branch) {
				t.Fatal("resolve did not land the authored commit and retire its branch")
			}
			if _, err := os.Lstat(s.WorktreePath); !os.IsNotExist(err) {
				t.Fatalf("session worktree still exists: %v", err)
			}
			if !strings.HasPrefix(kept, filepath.Join(root, ".moe", "session-recovery")+string(filepath.Separator)) {
				t.Fatalf("invalid recovery path %q", kept)
			}
			for path, wantBody := range want {
				got, err := os.ReadFile(filepath.Join(kept, path))
				if err != nil || string(got) != wantBody {
					t.Fatalf("preserved %s: %q %v", path, got, err)
				}
			}
		})
	}
}

func TestResolvePreservesHiddenTrackedDeletionAndMode(t *testing.T) {
	for _, tc := range []struct {
		name, status, flag string
		change             func(string) error
	}{
		{"deletion", " D", "--assume-unchanged", os.Remove},
		{"skip-worktree deletion", " D", "--skip-worktree", os.Remove},
		{"executable bit", " M", "--assume-unchanged", func(path string) error { return os.Chmod(path, 0755) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			kept := "tracked.txt"
			omitted := run.ThreadPathFor("codex", "tele", "other", "design")
			gittest.WriteAndCommit(t, root, kept, "tracked text\n", "Add tracked file")
			gittest.WriteAndCommit(t, root, omitted, "preserved archive\n", "Seed sparse archive")
			s, err := session.Open(root, "tele", "work", "design")
			if err != nil {
				t.Fatal(err)
			}
			rel := run.ContentPath("tele", "work", "design")
			tip := gittest.WriteAndCommit(t, s.WorktreePath, rel, "# Authored design\n", "Author design")
			main := gittest.HeadSHA(t, root)
			writeDeadClaim(t, s, false)
			gittest.Run(t, s.WorktreePath, "update-index", tc.flag, "--", kept)
			if _, err := os.Lstat(filepath.Join(s.WorktreePath, omitted)); !os.IsNotExist(err) {
				t.Fatalf("archive should be omitted by sparse checkout: %v", err)
			}
			file := filepath.Join(s.WorktreePath, kept)
			if err := tc.change(file); err != nil {
				t.Fatal(err)
			}
			if got := gittest.Output(t, s.WorktreePath, "status", "--porcelain"); got != "" {
				t.Fatalf("index flag did not hide the change: %q", got)
			}
			rows, err := readSessionEvidence(t.Context(), root, sessionListRequest{Target: "tele/work"})
			if err != nil || len(rows) != 1 || !slices.Equal(rows[0].Changes, []git.StatusEntry{{Path: kept, XY: tc.status}}) {
				t.Fatalf("inspection did not identify the hidden change alone: %+v %v", rows, err)
			}
			args := []string{"session", "resolve", s.Branch, "--revision", rows[0].Revision}
			var out, stderr bytes.Buffer
			if code := Run(args, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), kept) {
				t.Fatalf("CLI resolve: %d %s %s", code, &out, &stderr)
			}
			a := actionForSession(t, "session_resolve", rows[0])
			origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "resolve"}
			result, err := testTool(mustCommandCatalog(root), a.Kind).Apply(t.Context(), a, origin)
			if err != nil || result.State != "refused" || !strings.Contains(result.Detail, kept) {
				t.Fatalf("registered resolve: %+v %v", result, err)
			}
			if gittest.HeadSHA(t, root) != main || gittest.Output(t, root, "rev-parse", s.Branch) != tip {
				t.Fatal("refusal moved a ref")
			}
			info, err := os.Lstat(file)
			if tc.status == " D" && !os.IsNotExist(err) || tc.status == " M" && (err != nil || info.Mode().Perm() != 0755) {
				t.Fatalf("refusal changed local work: %v %v", info, err)
			}
			if body, err := os.ReadFile(filepath.Join(s.WorktreePath, rel)); err != nil || string(body) != "# Authored design\n" {
				t.Fatalf("refusal lost authored checkout: %q %v", body, err)
			}
			gittest.WriteFile(t, file, "tracked text\n")
			if err := os.Chmod(file, 0644); err != nil {
				t.Fatal(err)
			}
			rows, err = readSessionEvidence(t.Context(), root, sessionListRequest{Target: "tele/work"})
			if err != nil || len(rows) != 1 || len(rows[0].Changes) != 0 {
				t.Fatalf("clean sparse checkout: %+v %v", rows, err)
			}
			args[len(args)-1] = rows[0].Revision
			if code := Run(args, &out, &stderr); code != 0 {
				t.Fatalf("CLI resolve after restoring the path: %d %s %s", code, &out, &stderr)
			}
			if got := gittest.Output(t, root, "show", "HEAD:"+omitted); got != "preserved archive" {
				t.Fatalf("resolve lost archived data: %q", got)
			}
		})
	}
}
