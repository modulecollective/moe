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
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// hideEdit replaces rel's bytes with a same-length edit whose stat Git has
// already cached, so neither `git status` nor an index flag reveals it. Only
// a writer that settles its target through internal/journal (raw object id
// against index and HEAD) can refuse it.
func hideEdit(t *testing.T, root, rel string) {
	t.Helper()
	path := filepath.Join(root, rel)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Upper-case the last lower-case letter: same length, still parseable.
	edited := bytes.Clone(body)
	i := bytes.LastIndexFunc(edited, func(r rune) bool { return r >= 'a' && r <= 'z' })
	if i < 0 {
		t.Fatalf("no letter to flip in %s", rel)
	}
	edited[i] -= 'a' - 'A'
	old := time.Unix(1600000000, 0)
	gittest.Run(t, root, "config", "core.trustctime", "false")
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "update-index", "--refresh")
	if err := os.WriteFile(path, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("edit visible to git status: %s", status)
	}
}

type journalWriterState struct{ head, index, checkout string }

func readJournalWriterState(t *testing.T, root, rel string) journalWriterState {
	t.Helper()
	body, _ := os.ReadFile(filepath.Join(root, rel))
	return journalWriterState{gittest.HeadSHA(t, root), gittest.Output(t, root, "ls-files", "-s"), string(body)}
}

// Every journal writer, from chat and from the CLI, reads and commits its
// target through internal/journal: an edit Git cannot see is refused by the
// journal itself, and HEAD, index and checkout are unchanged.
func TestJournalWritersRefuseUnsettledTargets(t *testing.T) {
	const ideaJSON = "projects/tele/runs/capture/run.json"
	ideaCanvas := run.ContentPath("tele", "capture", "idea")
	type writer struct {
		name, target string
		plant        func(t *testing.T, root string)
		cli          []string
		stdin        string
		kind, ref    string
		args         func(t *testing.T, root string) any
	}
	writers := []writer{
		{
			name: "input", target: "projects/tele/runs/capture/inputs.json",
			cli: []string{"input", "add", "tele/capture", "a later note"}, kind: "note_run", ref: "tele/capture",
			args: func(*testing.T, string) any {
				return runInputRequest{Project: "tele", Run: "capture", Text: "a later note"}
			},
		},
		{
			name: "lore", target: "lore/wire.md",
			cli: []string{"lore", "edit", "wire", "--revision", documentRevision([]byte("# Wire\n\nThe first fact.\n"))}, stdin: "# Wire\n\nReplaced.\n",
			kind: "lore_edit", ref: "lore/wire",
			args: func(*testing.T, string) any {
				return referenceWriteRequest{Slug: "wire", Revision: documentRevision([]byte("# Wire\n\nThe first fact.\n")), Body: "# Wire\n\nReplaced.\n"}
			},
		},
		{
			name: "chore", target: "projects/tele/chores/check/chore.json",
			cli: []string{"chore", "edit", "tele/check", "--cadence", "2d"}, kind: "chore_edit", ref: "tele/check",
			args: func(t *testing.T, root string) any {
				before, err := chore.LoadSpec(root, "tele", "check")
				if err != nil {
					t.Fatal(err)
				}
				next := before
				next.Cadence = "2d"
				return choreSpecRequest{Project: "tele", Chore: "check", Revision: chore.SpecRevision(before), Spec: next.Text()}
			},
		},
		{
			name: "idea move", target: ideaJSON,
			cli: []string{"idea", "move", "tele/capture", "beta"}, kind: "idea_move", ref: "tele/capture",
			args: func(*testing.T, string) any { return ideaMoveRequest{"tele", "capture", "beta"} },
		},
		{
			name: "run open", target: ".gitattributes",
			plant: func(t *testing.T, root string) {
				// No target exists yet: a clean filter that would rewrite the
				// new run's files is what only the journal refuses.
				gittest.Run(t, root, "config", "filter.up.clean", "tr a-z A-Z")
				gittest.WriteAndCommit(t, root, ".gitattributes", "projects/tele/runs/fresh/** filter=up\n", "Filter fresh runs")
			},
			cli: []string{"idea", "new", "tele/fresh"}, kind: "open_idea", ref: "tele/fresh",
			args: func(*testing.T, string) any {
				return openIdeaRequest{Project: "tele", Slug: "fresh", Body: "# Fresh\n"}
			},
		},
		{
			name: "capture edit", target: ideaCanvas,
			cli: []string{"idea", "edit", "tele/capture"}, kind: "idea_edit", ref: "tele/capture",
			args: func(*testing.T, string) any {
				return captureEditRequest{"tele", "capture", documentRevision([]byte("# Capture idea\n")), "# Rewritten\n"}
			},
		},
		{
			name: "capture metadata", target: ideaJSON,
			cli: []string{"idea", "tag", "tele/capture"}, kind: "idea_tag", ref: "tele/capture",
			args: func(*testing.T, string) any { return ideaTagRequest{Project: "tele", Run: "capture", Scope: "sdlc"} },
		},
		{
			name: "promote mark", target: ideaJSON,
			cli: []string{"sdlc", "new", "--park", "--from-idea=tele/capture"}, kind: "idea_promote", ref: "tele/capture",
			args: func(*testing.T, string) any { return runTargetRequest{"tele", "capture"} },
		},
	}
	for _, w := range writers {
		for _, caller := range []string{"cli", "chat"} {
			t.Run(w.name+"/"+caller, func(t *testing.T) {
				root := conversationContextFixture(t)
				t.Setenv("MOE_HOME", root)
				t.Setenv("VISUAL", "")
				t.Setenv("EDITOR", "sh -c 'printf \"# Edited\\n\" >> \"$1\"' editor")
				trailerstest.SeedProject(t, root, "beta")
				if _, err := runopen.Open(root, "tele", run.Options{ID: "capture", Workflow: "idea", SeedDocs: map[string]string{"idea": "# Capture idea\n"}}); err != nil {
					t.Fatal(err)
				}
				if _, err := input.Add(root, "tele", "capture", "first note"); err != nil {
					t.Fatal(err)
				}
				gittest.WriteAndCommit(t, root, "lore/wire.md", "# Wire\n\nThe first fact.\n", "Seed lore")
				if err := chore.Create(root, "tele", "check", chore.Spec{Cadence: "1d", Prompt: "# Check prompt\n"}); err != nil {
					t.Fatal(err)
				}
				if w.plant != nil {
					w.plant(t, root)
				} else {
					hideEdit(t, root, w.target)
				}
				var args any
				if w.args != nil {
					args = w.args(t, root)
				}
				before := readJournalWriterState(t, root, w.target)
				if caller == "cli" {
					var out, stderr bytes.Buffer
					var code int
					if w.stdin != "" {
						code = runCLIWithReferenceBody(t, w.cli, w.stdin, &out, &stderr)
					} else {
						code = Run(w.cli, &out, &stderr)
					}
					if code == 0 || !strings.Contains(stderr.String(), "journal: ") {
						t.Fatalf("CLI %v: %d %s %s", w.cli, code, &out, &stderr)
					}
				} else {
					a := conversation.Action{Kind: w.kind, Target: w.ref, Arguments: contextRequest(t, args)}
					origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "unsettled"}
					result, err := testTool(mustCommandCatalog(root), a.Kind).Apply(t.Context(), a, origin)
					if err != nil || result.State != "refused" || !strings.Contains(result.Detail, "journal: ") {
						t.Fatalf("chat %s: %+v %v", w.kind, result, err)
					}
				}
				if after := readJournalWriterState(t, root, w.target); after != before {
					t.Fatalf("refusal changed state:\n%+v\nwant\n%+v", after, before)
				}
				if _, err := os.Lstat(filepath.Join(root, run.Dir("tele", "fresh"))); !os.IsNotExist(err) {
					t.Fatalf("refused open reached the checkout: %v", err)
				}
			})
		}
	}
}
