package cli

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers"
	"github.com/modulecollective/moe/internal/twin"
)

func reviewChoreCommand(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if code := Run(append([]string{"--no-cooldown"}, args...), &out, &out); code != 0 {
		t.Fatalf("%v: exit %d\n%s", args, code, out.String())
	}
	return out.String()
}

func expectReviewDocket(t *testing.T, root, want string) {
	t.Helper()
	doc, err := docket.Read(root)
	if err != nil || string(doc.Body) != want {
		t.Fatalf("docket = %q, %v; want %q", doc.Body, err, want)
	}
}

func TestReviewBootstrapPresence(t *testing.T) {
	for _, state := range []string{"absent", "empty", "partial", "complete", "note", "file", "symlink"} {
		t.Run(state, func(t *testing.T) {
			root, md := reviewFixture(t)
			commitReview(t, root, md, `{"status":"ready","chores":["seed-digital-twin"]}`)
			path := filepath.Join(root, "projects", md.Project, twin.DirRel)
			switch state {
			case "empty":
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
			case "partial":
				gittest.WriteAndCommit(t, root, "projects/moe/digital-twin/vision.md", "# Preserve this\n", "start a twin")
			case "complete":
				seedTwin(t, root, md.Project)
				gittest.Run(t, root, "add", "projects/moe/digital-twin")
				gittest.Run(t, root, "commit", "-m", "existing twin")
			case "note":
				writeFile(t, filepath.Join(path, "note"), "an untracked note\n")
			case "file":
				writeFile(t, path, "operator file\n")
			case "symlink":
				if err := os.Symlink(t.TempDir(), path); err != nil {
					t.Fatal(err)
				}
			}

			head := gittest.HeadSHA(t, root)
			applyReviewChores(root, md, io.Discard)
			if state == "absent" || state == "empty" {
				expectReviewDocket(t, root, "moe/seed-digital-twin\n")
			} else {
				expectReviewDocket(t, root, "")
				if got := gittest.HeadSHA(t, root); got != head {
					t.Fatalf("%s target allowed a write: %s -> %s", state, head, got)
				}
				if state == "note" {
					body, err := os.ReadFile(filepath.Join(path, "note"))
					if err != nil || string(body) != "an untracked note\n" {
						t.Fatalf("untracked note changed: %q, %v", body, err)
					}
				}
			}
		})
	}
}

func TestReviewBootstrapRespectsOperatorHistory(t *testing.T) {
	for _, action := range []string{"edited", "removed", "skipped", "terminal"} {
		t.Run(action, func(t *testing.T) {
			root, md := reviewFixture(t)
			commitReview(t, root, md, `{"status":"ready"}`)
			name := chore.SeedDigitalTwin
			spec := chore.Spec{OnceIfMissing: "other-tree", Prompt: "# Operator seed\n"}
			if err := chore.Create(root, md.Project, name, spec); err != nil {
				t.Fatal(err)
			}
			switch action {
			case "edited":
				reviewChoreCommand(t, "chore", "edit", "moe/seed-digital-twin", "--once-if-missing", "local context")
				spec.OnceIfMissing = "local context"
				writeFile(t, filepath.Join(root, "projects/moe/local context/operator-note.md"), "local\n")
			case "removed":
				reviewChoreCommand(t, "chore", "rm", "moe/seed-digital-twin")
			case "skipped":
				reviewChoreCommand(t, "chore", "skip", "moe/seed-digital-twin")
			case "terminal":
				opened, err := openChoreInProcess(root, md.Project, name, choreOpenForced)
				if err != nil {
					t.Fatal(err)
				}
				setRunStatus(t, root, md.Project, opened.Metadata.ID, run.StatusClosed)
			}
			head := gittest.HeadSHA(t, root)
			applyReviewChores(root, md, io.Discard)
			expectReviewDocket(t, root, "")
			if got := gittest.HeadSHA(t, root); got != head {
				t.Fatalf("%s did not survive the next review", action)
			}
			if action != "removed" {
				got, err := chore.LoadSpec(root, md.Project, name)
				if err != nil || got != spec {
					t.Fatalf("operator definition changed: %+v, %v", got, err)
				}
			}
			if action == "edited" {
				if err := os.Remove(filepath.Join(root, "projects/moe/local context/operator-note.md")); err != nil {
					t.Fatal(err)
				}
				applyReviewChores(root, md, io.Discard)
				got, err := os.ReadFile(filepath.Join(root, run.ContentPath("moe", name, "design")))
				if err != nil || string(got) != spec.Prompt {
					t.Fatalf("operator prompt lost: %q, %v", got, err)
				}
			}
		})
	}
}

func TestReviewBootstrapLegacyOwners(t *testing.T) {
	const base = "seed-digital-twin"
	for _, scenario := range []string{"idea", "promoted", "partial promotion", "queued partial promotion", "removed partial promotion", "pushed", "queued", "undocketed", "unrecorded docket history", "ambiguous", "missing history", "unrelated"} {
		t.Run(scenario, func(t *testing.T) {
			root, md := reviewFixture(t)
			docketRuns(t, root, "moe/work")
			commitReview(t, root, md, `{"status":"ready"}`)
			want := "moe/work\n"
			owner := base
			if scenario == "unrelated" {
				seedGitHubProject(t, root, "beta")
				if _, err := run.New(root, "beta", run.Options{ID: base, Workflow: sdlcWorkflow}); err != nil {
					t.Fatal(err)
				}
				if _, err := run.New(root, "moe", run.Options{ID: base + "-guide", Workflow: sdlcWorkflow}); err != nil {
					t.Fatal(err)
				}
			} else {
				legacyWorkflow, doc := "idea", "idea"
				// An unconverted idea cannot ride the docket, so the
				// docket-history scenarios start from what `moe idea
				// convert` leaves: a parked sdlc run under the slug.
				if scenario == "pushed" || scenario == "undocketed" || scenario == "unrecorded docket history" {
					legacyWorkflow, doc = sdlcWorkflow, "design"
				}
				if _, err := run.New(root, "moe", run.Options{ID: base, Workflow: legacyWorkflow,
					SeedDocs: map[string]string{doc: "# Legacy seed\n\nOriginal canvas.\n"}}); err != nil {
					t.Fatal(err)
				}
				switch scenario {
				case "promoted":
					owner = legacyPromote(t, root, "moe", base)
				case "partial promotion", "queued partial promotion", "removed partial promotion":
					if scenario != "partial promotion" {
						line := "moe/" + base + ""
						docketRuns(t, root, line, "moe/work")
						if scenario == "queued partial promotion" {
							want = line + "\n" + want
						} else {
							reviewChoreCommand(t, "docket", "rm", "moe/"+base)
						}
					}
					owner = base + "-2026-12-02-2026-12-03-2"
					if _, err := run.New(root, "moe", run.Options{ID: owner, Workflow: sdlcWorkflow, Trailers: trailers.Block{Idea: base}}); err != nil {
						t.Fatal(err)
					}
				case "pushed":
					setRunStatus(t, root, "moe", base, run.StatusPushed)
				case "queued":
					docketRuns(t, root, "moe/"+base+"", "moe/work")
					want = "moe/" + base + "\n" + want
				case "undocketed":
					reviewChoreCommand(t, "docket", "add", "moe/"+base)
					reviewChoreCommand(t, "docket", "rm", "moe/"+base)
				case "unrecorded docket history":
					gittest.WriteAndCommit(t, root, docket.FileName, want+"moe/"+base+"\n", "Old unrecorded docket add")
					gittest.WriteAndCommit(t, root, docket.FileName, want, "Old unrecorded docket removal")
				case "ambiguous":
					if _, err := run.New(root, "moe", run.Options{ID: base + "-2026-12-02", Workflow: sdlcWorkflow}); err != nil {
						t.Fatal(err)
					}
				case "missing history":
					gittest.Run(t, root, "rm", filepath.Join(run.Dir("moe", base), "run.json"))
					gittest.Run(t, root, "commit", "-m", "remove metadata")
				}
			}
			before := gittest.Output(t, root, "log", "--format=%H", "--grep=^MoE-Kind: open$")
			var out bytes.Buffer
			applyReviewChores(root, md, &out)
			t.Log(strings.TrimSpace(out.String()))
			switch scenario {
			case "ambiguous":
				if !strings.Contains(out.String(), "ambiguous owners") {
					t.Fatal(out.String())
				}
			case "missing history":
				if !strings.Contains(out.String(), "cannot verify chore owner") {
					t.Fatal(out.String())
				}
			case "idea":
				// An open idea from before ideas became runs is refused
				// at the docket with the conversion named.
				if !strings.Contains(out.String(), "moe idea convert") {
					t.Fatal(out.String())
				}
			case "queued", "undocketed", "queued partial promotion", "removed partial promotion":
			default:
				want += "moe/" + owner + "\n"
			}
			expectReviewDocket(t, root, want)
			if scenario != "unrelated" && gittest.Output(t, root, "log", "--format=%H", "--grep=^MoE-Kind: open$") != before {
				t.Fatal("adoption created an open record")
			}
			if scenario == "idea" || scenario == "promoted" || scenario == "pushed" {
				doc := "design"
				if scenario == "idea" {
					doc = "idea"
				}
				got := gittest.Output(t, root, "show", "HEAD:"+run.ContentPath("moe", owner, doc))
				if got != "# Legacy seed\n\nOriginal canvas." {
					t.Fatalf("legacy canvas changed: %q", got)
				}
			}
			applyReviewChores(root, md, io.Discard)
			expectReviewDocket(t, root, want)
		})
	}
}

func TestReviewDocketRemovalSurvivesPromotion(t *testing.T) {
	root, md := reviewFixture(t)
	const slug = chore.SeedDigitalTwin
	const key = "moe/" + slug
	seedIdea(t, root, "moe", slug)
	commitReview(t, root, md, `{"status":"ready"}`)
	// The idea was docketed and taken off before ideas became runs; an
	// open idea can no longer be docketed, so the history is written as
	// the docket verbs wrote it.
	gittest.WriteAndCommit(t, root, docket.FileName, key+"\n", "Add "+key+" to the docket\n\n"+trailers.Block{DocketAdded: []string{key}}.String())
	gittest.WriteAndCommit(t, root, docket.FileName, "", "Remove "+key+" from the docket\n\n"+trailers.Block{DocketRemoved: []string{key}}.String())
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Removed: "+key)

	checkRetry := func() {
		t.Helper()
		head := gittest.HeadSHA(t, root)
		applyReviewChores(root, md, io.Discard)
		expectReviewDocket(t, root, "")
		if gittest.HeadSHA(t, root) != head {
			t.Fatal("retry after a recorded removal wrote a commit")
		}
	}
	checkRetry()
	legacyPromote(t, root, "moe", slug)
	idx, err := run.BuildJournalIndex(root)
	if err != nil || idx.PromotedTo[key] == "" || idx.DocketEvents[key] != trailers.DocketRemoved {
		t.Fatalf("missing promotion or removal receipt: %v, %v", idx, err)
	}
	checkRetry()
	if _, err := os.Stat(filepath.Join(root, chore.Dir("moe", slug))); !os.IsNotExist(err) {
		t.Fatalf("retry installed the default: %v", err)
	}
}

func TestReviewChoreRefusesDanglingDocketEntries(t *testing.T) {
	root, md := reviewFixture(t)
	commitReview(t, root, md, `{"status":"ready","chores":["judged"]}`)
	if err := chore.Create(root, "moe", "judged", chore.Spec{When: "a command changed"}); err != nil {
		t.Fatal(err)
	}
	// Hand-edited entries can outlive missing metadata. The blank line
	// also makes Rewrite report changed bytes without adding an entry.
	body := "\nmoe/judged\nmoe/seed-digital-twin\n"
	head := gittest.WriteAndCommit(t, root, docket.FileName, body, "operator docket edit")
	var out bytes.Buffer
	applyReviewChores(root, md, &out)
	for _, want := range []string{"moe/judged", "already on the docket", "seed-digital-twin has no verifiable chore owner"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in refusal: %s", want, &out)
		}
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatalf("a dangling entry allowed an admission: %s", &out)
	}
	expectReviewDocket(t, root, body)
}

func TestReviewChoreCommitFailureAndConcurrentRetry(t *testing.T) {
	root, md := reviewFixture(t)
	other := mustLoad(t, root, "moe", "other")
	commitReview(t, root, md, `{"status":"ready","chores":["judged","judged"]}`)
	commitReview(t, root, other, `{"status":"ready","chores":["judged"]}`)
	writeChoreJSON(t, root, "judged", `{"when":"a command changed"}`)
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "judged definition")

	hook := filepath.Join(t.TempDir(), "pre-commit")
	writeFile(t, hook, "#!/bin/sh\nif git diff --cached --name-only | grep -qx docket.txt; then echo 'admission refused by test hook' >&2; exit 1; fi\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", filepath.Dir(hook))
	var out bytes.Buffer
	applyReviewChores(root, md, &out)
	if got := strings.Count(out.String(), "journal: commit failed, nothing recorded"); got != 2 {
		t.Fatalf("two commit refusals expected, got %d:\n%s", got, &out)
	}
	t.Log(strings.TrimSpace(out.String()))
	if pass, err := reviewStageGate(root, md); err != nil || !pass {
		t.Fatalf("source verdict changed: %v, %v", pass, err)
	}
	expectReviewDocket(t, root, "")
	if got := gittest.Output(t, root, "status", "--porcelain"); got != "" {
		t.Fatalf("failed commit left residue: %s", got)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}

	commands := make([]*exec.Cmd, 0, 2)
	outputs := make([]bytes.Buffer, 2)
	for i, reviewer := range []*run.Metadata{md, other} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReviewChoreRetryWorker$")
		cmd.Env = append(os.Environ(), "TEST_REVIEW_RETRY="+reviewer.ID)
		cmd.Stdout, cmd.Stderr = &outputs[i], &outputs[i]
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		commands = append(commands, cmd)
	}
	for i, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("review retry: %v: %s", err, &outputs[i])
		}
		t.Log(strings.TrimSpace(outputs[i].String()))
	}
	expectReviewDocket(t, root, "moe/judged\nmoe/seed-digital-twin\n")
	for _, name := range []string{"judged", chore.SeedDigitalTwin} {
		sha := gittest.Output(t, root, "log", "--format=%H", "--grep=^MoE-Chore: moe/"+name+"$")
		msg := gittest.Output(t, root, "show", "-s", "--format=%B", sha)
		files := gittest.Output(t, root, "show", "--format=", "--name-only", sha)
		t.Logf("%s: %s\n%s", name, msg, files)
		for _, want := range []string{docket.FileName, filepath.Join(run.Dir("moe", name), "run.json"), run.ContentPath("moe", name, "design")} {
			if !strings.Contains(files, want) || !strings.Contains(msg, "MoE-Kind: open") ||
				!strings.Contains(msg, "MoE-Consent: none") || !strings.Contains(msg, "MoE-Docket-Added: moe/"+name) {
				t.Fatalf("admission for %s lacks %q or trailers:\n%s\n%s", name, want, msg, files)
			}
		}
	}
	reviewChoreCommand(t, "docket", "rm", "moe/seed-digital-twin")
	assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Removed: moe/seed-digital-twin")
	head := gittest.HeadSHA(t, root)
	applyReviewChores(root, md, io.Discard)
	expectReviewDocket(t, root, "moe/judged\n")
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("replay after removal committed")
	}
}

// Separate processes exercise the same flock boundary as simultaneous reviews.
func TestReviewChoreRetryWorker(t *testing.T) {
	id := os.Getenv("TEST_REVIEW_RETRY")
	if id == "" {
		return
	}
	root := os.Getenv("MOE_HOME")
	md := mustLoad(t, root, "moe", id)
	applyReviewChores(root, md, os.Stdout)
}

func TestReviewChoreOwnershipControls(t *testing.T) {
	const name = chore.SeedDigitalTwin
	const key = "moe/" + name
	root, reviewed := reviewFixture(t)
	// The operator parked a run under the chore's own name: review adopts
	// it as the owner rather than opening another.
	owner, err := run.New(root, "moe", parkedRunOptions(name, "# Operator seed\n"))
	if err != nil {
		t.Fatal(err)
	}
	commitReview(t, root, reviewed, `{"status":"ready"}`)
	applyReviewChores(root, reviewed, io.Discard)
	expectReviewDocket(t, root, key+"\n")
	dst := owner.ID
	dstKey := "moe/" + dst

	if got := reviewChoreCommand(t, "chore", "check", key); !strings.Contains(got, "open: "+dstKey) {
		t.Fatal(got)
	}
	server, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	handler := server.Handler()
	route := "/chore/" + key
	if rr := do(t, handler, "GET", route, nil); !strings.Contains(rr.Body.String(), `href="/run/`+dstKey+`"`) {
		t.Fatalf("web page missed promoted owner: %s", rr.Body)
	}
	head := gittest.HeadSHA(t, root)
	for _, args := range [][]string{{"chore", "skip", key}, {"chore", "open", "--now", key}} {
		var out bytes.Buffer
		if code := Run(args, &out, &out); code == 0 || !strings.Contains(out.String(), dstKey) {
			t.Fatalf("%v: exit %d, %s", args, code, &out)
		}
	}
	if rr := do(t, handler, "POST", route+"/open", url.Values{}); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), dstKey) {
		t.Fatalf("web open: %d %s", rr.Code, rr.Body)
	}
	catalog := mustCommandCatalog(root)
	for _, call := range []struct {
		name string
		args any
	}{
		{"chore_skip", choreTargetRequest{"moe", name}},
		{"chore_open", choreOpenRequest{"moe", name, "force"}},
	} {
		action := conversation.Action{Kind: call.name, Target: key, Arguments: contextRequest(t, call.args)}
		origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: call.name}
		result, err := testTool(catalog, call.name).Apply(t.Context(), action, origin)
		if err != nil || result.State != "refused" || !strings.Contains(result.Detail, dstKey) {
			t.Fatalf("registered %s: %+v %v", call.name, result, err)
		}
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("refusing an open owner wrote to the journal")
	}
	setRunStatus(t, root, "moe", dst, run.StatusClosed)
	for i := 0; i < 3; i++ {
		reviewChoreCommand(t, "chore", "open", "--now", key)
		states, err := gatherChoreStates(root, "moe")
		if err != nil || len(states) != 1 || states[0].OpenRun == "" {
			t.Fatalf("open %d: %+v %v", i+1, states, err)
		}
		setRunStatus(t, root, "moe", states[0].OpenRun, run.StatusClosed)
	}
	if got := reviewChoreCommand(t, "chore", "check", key); !strings.Contains(got, "admission spent") {
		t.Fatal(got)
	}
	reviewChoreCommand(t, "docket", "rm", dstKey)
	head = gittest.HeadSHA(t, root)
	applyReviewChores(root, reviewed, io.Discard)
	expectReviewDocket(t, root, "")
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("finished history allowed another automatic admission")
	}
}

func TestReviewChoreAdoptionPreservesProvenance(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("kindless=%v", legacy), func(t *testing.T) {
			const id = chore.SeedDigitalTwin
			root, reviewed := reviewFixture(t)
			md, err := run.New(root, "moe", run.Options{ID: id, Workflow: sdlcWorkflow})
			if err != nil {
				t.Fatal(err)
			}
			before, err := runProvenance(root, md.Project, md.ID)
			if err != nil || len(before) == 0 {
				t.Fatalf("operator provenance: %+v %v", before, err)
			}
			if legacy {
				if err := chore.Create(root, "moe", id, chore.Spec{OnceIfMissing: "digital-twin"}); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(root, docket.FileName), "moe/"+id+"\n")
				gittest.Run(t, root, "add", docket.FileName)
				gittest.Run(t, root, "commit", "-m", "Docket existing owner\n\n"+(trailers.Block{Project: "moe", Run: id, Chore: "moe/" + id, Consent: "none"}).String())
			} else {
				commitReview(t, root, reviewed, `{"status":"ready"}`)
				applyReviewChores(root, reviewed, io.Discard)
				assertDocketTrailers(t, root, "HEAD", "MoE-Docket-Added: moe/"+id)
			}
			expectReviewDocket(t, root, "moe/"+id+"\n")
			after, err := runProvenance(root, md.Project, md.ID)
			if err != nil || !reflect.DeepEqual(after, before) {
				t.Fatalf("adoption changed provenance from %+v to %+v: %v", before, after, err)
			}
			reviewChoreCommand(t, "chore", "rm", "moe/"+id)
			got := oneTimeChorePrompt(root, md)
			if legacy && got != "" {
				t.Fatalf("kindless adoption inferred a target: %s", got)
			}
			if !legacy && !strings.Contains(got, `"digital-twin": path absent`) {
				t.Fatalf("adoption did not pin its target: %s", got)
			}
		})
	}
}

func TestReviewChoreEditorSurfaces(t *testing.T) {
	root, handler, _ := choreServer(t, "")
	form := url.Values{"name": {"one-time"}, "once_if_missing": {"context/reference "}, "prompt": {"# One time\n"}}
	if rr := do(t, handler, "POST", "/projects/moe/chores/new", form); rr.Code != http.StatusSeeOther {
		t.Fatalf("web create %d: %s", rr.Code, rr.Body)
	}
	if rr := do(t, handler, "GET", "/chore/moe/one-time/edit", nil); !strings.Contains(rr.Body.String(), `name="once_if_missing" value="context/reference "`) {
		t.Fatalf("web edit did not round-trip: %s", rr.Body)
	}
	for _, path := range []string{"/chore/moe/one-time", "/projects/moe"} {
		if rr := do(t, handler, "GET", path, nil); !strings.Contains(rr.Body.String(), "context/reference") {
			t.Fatalf("missing condition at %s: %s", path, rr.Body)
		}
	}
	reviewChoreCommand(t, "chore", "edit", "--once-if-missing", " reference with space ", "moe/one-time")
	got := reviewChoreCommand(t, "chore", "check", "moe/one-time")
	if !strings.Contains(got, "once_if_missing= reference with space \n") {
		t.Fatal(got)
	}
	spec, err := chore.LoadSpec(root, "moe", "one-time")
	if err != nil {
		t.Fatal(err)
	}
	text, err := chore.ParseSpecText(spec.Text())
	if err != nil || text != spec || spec.OnceIfMissing != " reference with space " {
		t.Fatalf("editor round trip: loaded %+v, parsed %+v, err %v", spec, text, err)
	}
	edited := spec
	edited.Prompt = "# Edit through chat\n"
	action := conversation.Action{Kind: "chore_edit", Target: "moe/one-time", Arguments: contextRequest(t, choreSpecRequest{
		Project: "moe", Chore: "one-time", Revision: chore.SpecRevision(spec), Spec: edited.Text(),
	})}
	origin := &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "edit"}
	result, err := testTool(mustCommandCatalog(root), action.Kind).Apply(t.Context(), action, origin)
	if err != nil || result.State != "edited" {
		t.Fatalf("registered chore edit: %+v %v", result, err)
	}
	if got, err := chore.LoadSpec(root, "moe", "one-time"); err != nil || got != edited {
		t.Fatalf("registered edit changed literal path: %+v %v", got, err)
	}
	md, err := run.New(root, "moe", run.Options{ID: "reviewed", Workflow: sdlcWorkflow})
	if err != nil {
		t.Fatal(err)
	}
	commitReview(t, root, md, `{"status":"ready","chores":["one-time"]}`)
	writeFile(t, filepath.Join(root, "projects/moe", spec.OnceIfMissing, "operator-note"), "keep this\n")
	writeFile(t, filepath.Join(root, "projects/moe/digital-twin/operator-note"), "keep this too\n")
	head := gittest.HeadSHA(t, root)
	applyReviewChores(root, md, io.Discard)
	expectReviewDocket(t, root, "")
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("review admitted a chore with a populated literal target")
	}
}

func TestReviewBootstrapThroughStages(t *testing.T) {
	for _, scenario := range []string{"ready", "superseded", "removed before build", "blocked", "wrong intent", "malformed", "null member", "null serves", "null chores", "null final status", "misspelled serves", "malformed design ready", "malformed design close", "malformed build ready", "malformed build close", "agent failed", "late note", "provisional"} {
		t.Run(scenario, func(t *testing.T) {
			root := newTestBureaucracy(t)
			markBureaucracy(t, root)
			t.Setenv("MOE_HOME", root)
			if scenario == "ready" {
				t.Setenv("GIT_ALLOW_PROTOCOL", "file")
				remote := filepath.Join(t.TempDir(), "moe")
				gittest.Run(t, "", "init", "-b", "main", remote)
				gittest.WriteAndCommit(t, remote, "README.md", "# Source\n", "seed source")
				t.Log(reviewChoreCommand(t, "project", "add", remote))
			} else {
				seedSdlcOneShotProject(t, root, "moe")
			}
			t.Setenv("MOE_FORCE_AGENT", "claude")
			t.Setenv("MOE_SERVE_AGENT", "1")
			t.Setenv("TEST_AGENT_LOG", filepath.Join(t.TempDir(), "calls"))
			t.Setenv("TEST_TWIN_CANONICAL", filepath.Join(root, "projects/moe/digital-twin"))
			t.Setenv("TEST_REVIEW_SCENARIO", scenario)
			t.Chdir(root)

			md, err := run.New(root, "moe", run.Options{ID: "reviewed", Workflow: sdlcWorkflow})
			if err != nil {
				t.Fatal(err)
			}
			writeStampedBuild(t, root, md)
			gittest.Run(t, root, "add", "-A")
			gittest.Run(t, root, "commit", "-m", "prior build")
			fakeClaudeOnPath(t, bootstrapClaudeScript())
			before := gittest.HeadSHA(t, root)
			reviewChoreCommand(t, "docket", "list")
			decisions := newHeartbeatGate(root).Due(io.Discard)
			if len(decisions) == 0 || decisions[0].Ride || gittest.HeadSHA(t, root) != before {
				t.Fatalf("idle tick created work: %+v", decisions)
			}
			_, err = os.Stat(filepath.Join(root, chore.Dir("moe", chore.SeedDigitalTwin)))
			if !os.IsNotExist(err) {
				t.Fatalf("definition before review: %v", err)
			}

			if strings.HasPrefix(scenario, "null ") || scenario == "misspelled serves" {
				if err := chore.Create(root, "moe", "judged", chore.Spec{When: "this change affects docs"}); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "ready" {
				if err := chore.Create(root, "moe", "custom-once", chore.Spec{OnceIfMissing: "catalogue", Prompt: "# Custom seed\n"}); err != nil {
					t.Fatal(err)
				}
				if err := chore.Create(root, "moe", "present", chore.Spec{OnceIfMissing: "existing-context"}); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(root, "projects/moe/existing-context/note"), "existing content\n")
				if err := chore.Create(root, "moe", "judged", chore.Spec{When: "this change affects docs", Prompt: "# Judged seed\n"}); err != nil {
					t.Fatal(err)
				}
				docketRuns(t, root, "moe/reviewed")
			}

			var out bytes.Buffer
			var code int
			if scenario == "provisional" {
				defer cooldownSkipped.Store(cooldownSkipped.Swap(true))
				code = openSdlcReview("moe", "reviewed", true, "", &out, &out)
			} else {
				code = Run([]string{"--no-cooldown", "sdlc", "review", "moe/reviewed"}, &out, &out)
			}
			t.Log(strings.TrimSpace(out.String()))
			if (code != 0) != (scenario == "agent failed" || scenario == "provisional") {
				t.Fatalf("review exit %d", code)
			}
			calls := readBootstrapCalls(t)
			wantCalls := 1
			if scenario == "provisional" {
				wantCalls = 2
				if !strings.Contains(out.String(), "findings survived the fix turn") {
					t.Fatal("did not drive the provisional fix turn")
				}
			}
			if strings.Count(calls, "turn ") != wantCalls || !strings.Contains(calls, "turn reviewed/review") {
				t.Fatalf("review started other stages: %s", calls)
			}
			if !strings.Contains(calls, "`seed-digital-twin` — `digital-twin`") {
				t.Fatalf("review prompt omitted default: %s", calls)
			}
			badDesign := strings.HasPrefix(scenario, "malformed design ")
			badBuild := strings.HasPrefix(scenario, "malformed build ")
			if scenario != "ready" && scenario != "superseded" && scenario != "removed before build" && !badDesign && !badBuild {
				expectReviewDocket(t, root, "")
				if _, err := os.Stat(filepath.Join(root, chore.Dir("moe", chore.SeedDigitalTwin))); !os.IsNotExist(err) {
					t.Fatalf("installed on %s: %v", scenario, err)
				}
				return
			}
			if scenario == "ready" {
				expectReviewDocket(t, root, "moe/reviewed\nmoe/judged\nmoe/custom-once\nmoe/seed-digital-twin\n")
				if !strings.Contains(calls, "`custom-once` — `catalogue`") || !strings.Contains(calls, "`judged` — when this change affects docs") {
					t.Fatalf("review prompt omitted installed conditions: %s", calls)
				}
				if !strings.Contains(calls, "`present` — `existing-context`: one-time — directory has content") {
					t.Fatalf("review prompt missed canonical untracked content: %s", calls)
				}
				setRunStatus(t, root, "moe", "reviewed", run.StatusPushed)
				gittest.Run(t, root, "commit", "--allow-empty", "-m", "record open PR\n\n"+(trailers.Block{
					Project: "moe", Run: "reviewed", Workflow: sdlcWorkflow, Document: "push", PR: heldPRURL,
				}).String())
				fakeGh(t, map[string]string{heldPRURL: `{"state":"OPEN","url":"` + heldPRURL + `","headRefOid":"1234567"}`})
				held := reviewChoreCommand(t, "docket", "ride")
				t.Log(strings.TrimSpace(held))
				if !strings.Contains(held, "awaits merge") || readBootstrapCalls(t) != calls {
					t.Fatalf("the reviewed run's PR failed to hold the seed: %s", held)
				}
				setRunStatus(t, root, "moe", "reviewed", run.StatusMerged)
				for _, ref := range []string{"moe/reviewed", "moe/judged", "moe/custom-once"} {
					reviewChoreCommand(t, "docket", "rm", ref)
				}
			} else {
				expectReviewDocket(t, root, "moe/seed-digital-twin\n")
			}
			seed := "moe/" + chore.SeedDigitalTwin
			if scenario == "superseded" {
				reviewChoreCommand(t, "chore", "edit", "--once-if-missing", "new-target", seed)
				writeFile(t, filepath.Join(root, "projects/moe/digital-twin/operator-note"), "keep this\n")
			}
			if scenario == "removed before build" {
				// One headless stage settles design while the target is absent.
				t.Log(reviewChoreCommand(t, "--no-cooldown", "sdlc", "design", "--once", seed))
				calls = readBootstrapCalls(t)
				if !strings.Contains(calls, "turn seed-digital-twin/design") ||
					strings.Contains(calls, "turn seed-digital-twin/build") {
					t.Fatalf("one stage did not stop after design: %s", calls)
				}
				reviewChoreCommand(t, "chore", "edit", "--once-if-missing", "new-target", seed)
				reviewChoreCommand(t, "chore", "rm", seed)
				writeFile(t, filepath.Join(root, "projects/moe/digital-twin/operator-note"), "keep this\n")
				expectReviewDocket(t, root, seed+"\n")
			}
			reviewChoreCommand(t, "control", "pause", seed)
			reviewChoreCommand(t, "docket", "ride")
			if got := readBootstrapCalls(t); got != calls {
				t.Fatalf("held seed ran: %s", got)
			}
			reviewChoreCommand(t, "control", "resume", seed)
			ride := reviewChoreCommand(t, "docket", "ride")
			t.Log(ride)
			if badDesign || badBuild {
				wantStage := "design"
				unstarted := "build"
				if badBuild {
					wantStage, unstarted = "build", "review"
				}
				calls = readBootstrapCalls(t)
				if !strings.Contains(ride, "parked at "+wantStage) ||
					!strings.Contains(calls, "turn seed-digital-twin/"+wantStage) ||
					strings.Contains(calls, "turn seed-digital-twin/"+unstarted) ||
					mustLoad(t, root, "moe", chore.SeedDigitalTwin).Status != run.StatusInProgress {
					t.Fatalf("malformed gate advanced or closed the seed: %s\n%s", ride, calls)
				}
				expectReviewDocket(t, root, seed+"\n")
				return
			}
			if md := mustLoad(t, root, "moe", chore.SeedDigitalTwin); md.Status != run.StatusClosed {
				t.Fatalf("seed did not close: %+v", md)
			}
			calls = readBootstrapCalls(t)
			if scenario == "ready" {
				if findings, err := twin.Scan(filepath.Join(root, "projects/moe/digital-twin")); err != nil || findings.HasBlocking() {
					t.Fatalf("twin scan: %v, %v", findings, err)
				}
				if !strings.Contains(calls, "turn seed-digital-twin/build") ||
					!strings.Contains(calls, "turn seed-digital-twin/review") ||
					!strings.Contains(calls, "Project digital twin") ||
					!strings.Contains(gittest.Output(t, root, "log", "--format=%s", "--grep=no ship: no project change"), "no ship: no project change") {
					t.Fatalf("seed did not use build, review, twin prompt and no-ship close:\n%s", calls)
				}
			} else {
				body, err := os.ReadFile(filepath.Join(root, "projects/moe/digital-twin/operator-note"))
				if err != nil || string(body) != "keep this\n" ||
					strings.Contains(calls, "turn seed-digital-twin/build") != (scenario == "removed before build") ||
					strings.Contains(calls, "new-target") || strings.Contains(calls, "turn seed-digital-twin/review") {
					t.Fatalf("superseded run changed the twin or continued: %q, %v\n%s", body, err, calls)
				}
			}
		})
	}
}

func readBootstrapCalls(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(os.Getenv("TEST_AGENT_LOG"))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func bootstrapClaudeScript() string {
	fence := "```"
	return fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$@" | grep -E 'One-time chores|seed-digital-twin.*digital-twin|custom-once.*catalogue|present.*existing-context|judged.*when|Project digital twin' >> "$TEST_AGENT_LOG" || :
next=0
for arg do
  if [ "$next" = 1 ]; then prompt=$arg; next=0; fi
  [ "$arg" != --append-system-prompt ] || next=1
done
canvas=$(printf '%%s\n' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
stamp() {
  printf '# Test turn\n\n## Gate\n\n%sjson\n%%s\n%s\n\n## Evidence\n\nReached the stage.\n' "$2" > "$1"
}
case "$canvas" in
  */reviewed/documents/review/content.md)
    echo 'turn reviewed/review' >> "$TEST_AGENT_LOG"
    gate='{"status":"ready"}'
    case "$TEST_REVIEW_SCENARIO" in
      ready) gate='{"status":"ready","chores":["judged","judged","custom-once","present"]}' ;;
      blocked) gate='{"status":"blocked"}' ;;
      'wrong intent') gate='{"status":"ready","serves":"missing-intent"}' ;;
      malformed) gate='{"status":"ready","chores":2}' ;;
      'null member') gate='{"status":"ready","chores":["judged",null]}' ;;
      'null serves') gate='{"status":"ready","serves":null,"chores":["judged"]}' ;;
      'null final status') gate='{"status":"ready","status":null,"chores":["judged"]}' ;;
      'misspelled serves') gate='{"status":"ready","sevres":"moe/missing-intent"}' ;;
      'null chores') gate='{"status":"ready","chores":null}' ;;
      'agent failed') stamp "$canvas" "$gate"; exit 3 ;;
      'late note') mkdir -p "$TEST_TWIN_CANONICAL"; printf 'keep this\n' > "$TEST_TWIN_CANONICAL/operator-note" ;;
      provisional)
        kb="${canvas%%%%/runs/*}/knowledge"
        mkdir -p "$kb/topics"
        echo '# Missing topic' > "$kb/index.md"
        echo '[Missing](topics/missing.md)' >> "$kb/index.md"
        ;;
    esac
    stamp "$canvas" "$gate"
    if [ "$TEST_REVIEW_SCENARIO" = provisional ]; then
      wc -l < "$TEST_AGENT_LOG" >> "$canvas"
    fi
    ;;
  */seed-digital-twin/documents/design/content.md)
    echo 'turn seed-digital-twin/design' >> "$TEST_AGENT_LOG"
    grep -q 'vision.md' "$canvas"
    case "$TEST_REVIEW_SCENARIO" in
      'malformed design ready') stamp "$canvas" '{"status":"ready","sevres":"moe/missing-intent"}'; exit 0 ;;
      'malformed design close') stamp "$canvas" '{"status":"close","Status":"close"}'; exit 0 ;;
    esac
    if printf '%%s\n' "$prompt" | grep -Fq '"digital-twin": directory has content'; then
      stamp "$canvas" '{"status":"close"}'
    else
      printf '%%s\n' "$prompt" | grep -Fq '"digital-twin": path absent'
      stamp "$canvas" '{"status":"ready"}'
    fi
    ;;
  */seed-digital-twin/documents/review/content.md)
    echo 'turn seed-digital-twin/review' >> "$TEST_AGENT_LOG"
    stamp "$canvas" '{"status":"ready"}'
    ;;
  *)
    echo 'turn seed-digital-twin/build' >> "$TEST_AGENT_LOG"
    files=$(printf '%%s\n' "$prompt" | awk '/Your canvases for this document are these files, all writable:/ {f=1; next} f && /^ +\// {gsub(/^ +| +$/, ""); print; next} f {exit}')
    for file in $files; do
      case "$file" in
        */code.md)
          case "$TEST_REVIEW_SCENARIO" in
            'malformed build ready') stamp "$file" '{"status":"ready","status":null}'; continue ;;
            'malformed build close') stamp "$file" '{"status":"close","ship":"none"}'; continue ;;
          esac
          if [ "$TEST_REVIEW_SCENARIO" = 'removed before build' ]; then
            printf '%%s\n' "$prompt" | grep -Fq '"digital-twin": directory has content'
            test ! -e "${file%%%%/runs/*}/digital-twin/operator-note"
            stamp "$file" '{"status":"close"}'
            continue
          fi
          twin_dir="${file%%%%/runs/*}/digital-twin"
          mkdir -p "$twin_dir"
          for doc in vision architecture patterns operations glossary; do
            printf '# %%s\n\nObserved project context.\n' "$doc" > "$twin_dir/$doc.md"
          done
          stamp "$file" '{"status":"ready"}'
          ;;
        */test.md) stamp "$file" '{"status":"ready","ship":"none"}' ;;
      esac
    done
    ;;
esac
`, fence, fence)
}
