package cli

import (
	"bytes"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	moe "github.com/modulecollective/moe"
	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff"
	"github.com/modulecollective/moe/internal/rundiff/rundifftest"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/session"
)

func reviewFilesCanvas(payload string) string {
	return "# Package review\n\n## Gate\n\n```json\n" + payload + "\n```\n\n## Notes\n\nReview the current package.\n"
}

func TestReviewFilesGateGrammar(t *testing.T) {
	for _, canvas := range []struct{ stage, file string }{{"design", ""}, {"build", "code.md"}, {"review", ""}} {
		prompt := moe.Stage("sdlc", canvas.stage)
		_, example, _ := strings.Cut(prompt, "`\"review_files\":")
		example, _, _ = strings.Cut(example, "`")
		body := reviewFilesCanvas(`{"status":"ready","review_files":` + example + "}")
		gate, err := parseStageGate(body, canvas.stage, canvas.file)
		if err != nil || len(gate.ReviewFiles) != 1 || gate.ReviewFiles[0].Path != "internal/example.go" {
			t.Fatalf("%s prompt example = %+v, %v", canvas.stage, gate, err)
		}
	}
	for _, value := range []string{`[]`, `[{"path":"src/(literal)*.go","reason":"Lives at the base."}]`} {
		gate, err := parseStageGate(reviewFilesCanvas(`{"status":"blocked","review_files":`+value+"}"), "design", "")
		if err != nil || gate.Status != "blocked" {
			t.Fatalf("%s = %+v, %v", value, gate, err)
		}
	}
	for _, value := range []string{
		`null`, `{}`, `"file"`, `[null]`, `[[]]`, `[{"path":"p"}]`,
		`[{"path":null,"reason":"r"}]`, `[{"path":"p","reason":null}]`,
		`[{"path":"p","reason":"r","unknown":"x"}]`,
		`[{"path":"p","path":"q","reason":"r"}]`,
		`[{"path":"p","reason":"r","reason":"q"}]`,
		`[{"path":"p","reason":"  "}]`, `[{"path":"p","reason":"two\nlines"}]`,
		`[{"path":"/p","reason":"r"}]`, `[{"path":"../p","reason":"r"}]`,
	} {
		if _, err := parseStageGate(reviewFilesCanvas(`{"status":"blocked","review_files":`+value+"}"), "design", ""); err == nil {
			t.Errorf("accepted malformed list %s", value)
		}
	}
	for _, canvas := range []struct{ stage, file string }{{"build", "test.md"}, {"build", "extra.md"}, {"review", "other.md"}, {"push", ""}} {
		if _, err := parseStageGate(reviewFilesCanvas(`{"status":"blocked","review_files":[]}`), canvas.stage, canvas.file); err == nil {
			t.Errorf("accepted review_files in %s/%s", canvas.stage, canvas.file)
		}
	}
	first := reviewFilesCanvas(`{"status":"blocked"}`)
	later := reviewFilesCanvas(`{"status":"ready","review_files":[{"path":"a","reason":"later"}]}`)
	gate, err := parseStageGate(first+"\n~~~md\n"+later+"\n~~~\n", "design", "")
	if err != nil || gate.Status != "blocked" || len(gate.ReviewFiles) != 0 {
		t.Fatalf("first gate lost binding: %+v %v", gate, err)
	}
}

func TestReviewFilesResetAndPrerequisite(t *testing.T) {
	root := conversationContextFixture(t)
	md, err := run.Load(root, "tele", "work")
	if err != nil {
		t.Fatal(err)
	}
	body := reviewFilesCanvas("{\"status\":\"blocked\",\"review_files\":[{\"path\":\"file.go\",\"reason\":\"See `unrelated`.\"}]}")
	body = strings.Replace(body, "\n## Notes", "\nWait for `real-prerequisite`.\n\n## Notes", 1)
	writeStageCanvas(t, root, md, "design", body)
	blocked, names := stageGateSection(root, md, "design")
	if !blocked || names["unrelated"] || !names["real-prerequisite"] {
		t.Fatalf("prerequisite discovery = %t %v", blocked, names)
	}
	for _, stage := range []string{"design", "build"} {
		name := ""
		path := run.ContentPath(md.Project, md.ID, stage)
		if stage == "design" {
			writeStageCanvas(t, root, md, stage, strings.Replace(body, `"blocked"`, `"ready"`, 1))
		} else {
			name = "code.md"
			path = run.ContentFilePath(md.Project, md.ID, stage, name)
			writeBuildCanvas(t, root, md, name, strings.Replace(body, `"blocked"`, `"ready"`, 1))
			writeBuildCanvas(t, root, md, "test.md", reviewFilesCanvas(`{"status":"ready","ship":"none"}`))
		}
		for range 2 {
			if err := resetCanvasGates(root, md, stage); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(root, path))
			if err != nil {
				t.Fatal(err)
			}
			gate, err := parseStageGate(string(got), stage, name)
			if err != nil || gate.Status != "blocked" || len(gate.ReviewFiles) != 1 || gate.ReviewFiles[0].Path != "file.go" || !strings.Contains(string(got), "`real-prerequisite`") {
				t.Fatalf("%s reset = %s, %v", stage, got, err)
			}
		}
	}
	test, err := os.ReadFile(filepath.Join(root, run.ContentFilePath(md.Project, md.ID, "build", "test.md")))
	if err != nil || strings.Contains(string(test), "ship") {
		t.Fatalf("test gate reset = %s, %v", test, err)
	}
}

func TestReviewFilesServeTracksLiveCanvas(t *testing.T) {
	root := conversationContextFixture(t)
	src := rundifftest.Repo(t)
	clone := sandbox.Path(root, "tele", "work")
	if err := os.MkdirAll(filepath.Dir(clone), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, filepath.Dir(clone), "clone", "-q", src.Dir, clone)
	gittest.Run(t, clone, "checkout", "-qb", "moe/work", "origin/"+src.Branch)
	md, err := run.Load(root, "tele", "work")
	if err != nil {
		t.Fatal(err)
	}
	writeStageCanvas(t, root, md, "design", reviewFilesCanvas(`{"status":"blocked","review_files":[{"path":"old name.txt","reason":"Design old path"},{"path":"old name.txt","reason":"Design old path"},{"path":"missing.txt","reason":"Design stale"}]}`))
	writeBuildCanvas(t, root, md, "code.md", reviewFilesCanvas(`{"status":"ready","review_files":[{"path":"new name.txt","reason":"Build new path"}]}`))
	writeStageCanvas(t, root, md, "review", reviewFilesCanvas(`{"status":"ready","review_files":[{"path":"old name.txt","reason":"Review old path"}]}`))
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "settled nominations")
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	get := func(p string) string { return reviewFilesHTTP(t, srv.Handler(), "GET", p, nil) }
	const page = "/run/tele/work/canvas/build/diff"
	first := html.UnescapeString(get(page))
	for _, want := range []string{"Design old path", "Build new path", "Review old path", "Design stale", "3 nominated", "file=old+name.txt"} {
		if !strings.Contains(first, want) {
			t.Errorf("diff missing %q", want)
		}
	}
	if strings.Count(first, "Design old path") != 1 ||
		!(strings.Index(first, "Design old path") < strings.Index(first, "Build new path") &&
			strings.Index(first, "Build new path") < strings.Index(first, "Review old path") &&
			strings.Index(first, "Review old path") < strings.Index(first, "Design stale")) {
		t.Fatal("wrong nomination order or duplicate")
	}
	if design := get("/run/tele/work/canvas/design"); !strings.Contains(design, "Review 2 files") {
		t.Fatal("Design canvas lacks review link")
	}
	head := gittest.HeadSHA(t, clone)
	live, err := session.Open(root, "tele", "work", "review")
	if err != nil {
		t.Fatal(err)
	}
	writeStageCanvas(t, live.WorktreePath, md, "review", reviewFilesCanvas(`{"status":"blocked","review_files":[{"path":"noeol.txt","reason":"Live replacement"}]}`))
	refreshed := get(page + "?live=1")
	if !strings.Contains(refreshed, "Live replacement") || strings.Contains(refreshed, "Review old path") || gittest.HeadSHA(t, clone) != head {
		t.Fatal("live nominations did not replace the previous list at the same source HEAD")
	}
	if got := get(page + "?file=missing.txt"); !strings.Contains(got, "no such file at the base") || !strings.Contains(got, "Find file") {
		t.Fatal("stale nomination removed the finder")
	}
}

func reviewFilesHTTP(t *testing.T, h http.Handler, method, path string, values url.Values) string {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(values.Encode()))
	if method == "POST" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://example.com")
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("%s %s: %d %s", method, path, rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

func TestReviewOnlyRunSendsBaseFeedbackAndCloses(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	stubEditor(t)
	suppressNextStagePrompt(t)
	dump := filepath.Join(t.TempDir(), "prompt")
	t.Setenv("MOE_TEST_PROMPT_DUMP", dump)
	agenttest.FakeOnPath(t, "claude", `#!/bin/sh
prompt=
next=0
for a in "$@"; do
  if [ "$next" = 1 ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
printf '%s\n' "$prompt" > "$MOE_TEST_PROMPT_DUMP"
design=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
if [ -n "$design" ]; then
  cat > "$design" <<'DESIGN'
`+reviewFilesCanvas(`{"status":"ready","review_files":[{"path":"README.md","reason":"Review the package before changing it."}]}`)+`
DESIGN
  exit 0
fi
code=$(printf '%s' "$prompt" | awk '/documents\/build\/content\/code\.md$/ {gsub(/^ +| +$/, ""); print; exit}')
test=$(printf '%s' "$prompt" | awk '/documents\/build\/content\/test\.md$/ {gsub(/^ +| +$/, ""); print; exit}')
replies=$(printf '%s' "$prompt" | awk '/feedback\/replies\.md$/ {gsub(/^ +| +$/, ""); print; exit}')
cat > "$code" <<'CODE'
`+reviewFilesCanvas(`{"status":"ready"}`)+`
CODE
cat > "$test" <<'TEST'
`+reviewFilesCanvas(`{"status":"ready","ship":"none"}`)+`
TEST
mkdir -p "$(dirname "$replies")"
printf '%s\n' '- [ ] `+"`1`"+` — Confirmed the seed.' > "$replies"
mkdir -p "$(dirname "$code")/../../../../review-seed-followup/documents/design"
printf '# Followup\n\nInvestigate a separately scoped package change.\n' > "$(dirname "$code")/../../../../review-seed-followup/documents/design/content.md"
`)
	var out, errOut bytes.Buffer
	if code := runNew("sdlc", []string{"--seed", "tele/work"}, &out, &errOut); code != 0 {
		t.Fatalf("new = %d %s", code, errOut.String())
	}
	if code := openSdlcDesign("tele", "work", true, "", &out, &errOut); code != 0 {
		t.Fatalf("design = %d %s\n%s", code, out.String(), errOut.String())
	}
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	const prefix = "/run/tele/work"
	const diff = prefix + "/canvas/build/diff"
	get := func(p string) string { return reviewFilesHTTP(t, h, "GET", p, nil) }
	if !strings.Contains(get(prefix+"/canvas/design"), "Review 1 file") {
		t.Fatal("review link was missing from Design")
	}
	// cards is the run page's Stages, one entry per card: its stage link
	// target and label, its highlight and the card's HTML.
	type card struct {
		href, stage, html string
		current           bool
	}
	cards := func() []card {
		t.Helper()
		_, region, ok := strings.Cut(get(prefix), `id="run-stages"`)
		if !ok {
			t.Fatal("run page has no Stages region")
		}
		region, _, _ = strings.Cut(region, "</section>")
		var out []card
		for i, li := range strings.Split(region, `<li class="canvas-card`) {
			if i == 0 {
				continue
			}
			_, link, _ := strings.Cut(li, `class="stage" href="`)
			href, rest, _ := strings.Cut(link, `">`)
			stage, _, _ := strings.Cut(rest, "</a>")
			out = append(out, card{href, stage, li, strings.HasPrefix(li, " is-current")})
		}
		return out
	}
	buildCard := func(label string, current bool) card {
		t.Helper()
		got := cards()
		if len(got) != 2 || got[0].stage != "Design" || got[1].stage != "Build" || got[1].current != current || got[0].current == current {
			t.Fatalf("%s: stages %+v", label, got)
		}
		return got[1]
	}
	journal, err := git.HEAD(root)
	if err != nil {
		t.Fatal(err)
	}
	buildCode := filepath.Join(root, run.ContentFilePath("tele", "work", "build", "code.md"))
	// Build's early card opens the review from the run page, before and
	// after Advance: Design keeps the highlight until Build is next.
	for _, advance := range []bool{false, true} {
		if advance {
			req := httptest.NewRequest("POST", prefix+"/advance", nil)
			req.Header.Set("Origin", "http://example.com")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusSeeOther {
				t.Fatalf("advance: %d %s", rr.Code, rr.Body.String())
			}
			if journal, err = git.HEAD(root); err != nil {
				t.Fatal(err)
			}
		}
		build := buildCard(fmt.Sprintf("advanced=%t", advance), advance)
		if build.href != diff || !strings.Contains(build.html, `<a class="canvas-card-file" href="`+diff+`">Diff · Review 1 file</a>`) ||
			strings.Contains(build.html, "/canvas/build/code.md") || strings.Contains(build.html, "<time") {
			t.Fatalf("early Build card:\n%s", build.html)
		}
		review := get(build.href)
		for _, want := range []string{"No changes yet", `README.md</span>`, "Review the package before changing it.", `data-read="`} {
			if !strings.Contains(review, want) {
				t.Fatalf("Build card's Diff lacks %q", want)
			}
		}
		if page := get(diff + "?file=README.md"); !strings.Contains(page, "Back to files") || !strings.Contains(page, "seed") {
			t.Fatal("expected the base file of an equal-base branch")
		}
		if head, err := git.HEAD(root); err != nil || head != journal {
			t.Fatalf("reading the review moved the journal: %s %v", head, err)
		}
		if _, err := os.Stat(buildCode); !os.IsNotExist(err) {
			t.Fatalf("reading the review created a Build canvas: %v", err)
		}
	}
	post := func(path string, values url.Values) string { return reviewFilesHTTP(t, h, "POST", prefix+path, values) }
	for i, fields := range []url.Values{
		{"path": {"README.md"}, "side": {"base"}, "start": {"1"}, "end": {"1"}, "text": {"Review the first line."}},
		{"path": {"README.md"}, "side": {"base"}, "start": {"0"}, "end": {"0"}, "text": {"Review the whole file."}},
		{"stage": {"design"}, "start": {"1"}, "end": {"1"}, "text": {"Review this plan."}},
	} {
		if body := post("/comments", fields); !strings.Contains(body, fmt.Sprintf(`"id":%d`, i+1)) {
			t.Fatalf("held save: %s", body)
		}
	}
	if count, err := input.Load(root, "tele", "work"); err != nil || len(count.Held()) != 3 {
		t.Fatalf("held before send: %+v %v", count, err)
	}
	if got := cards(); !strings.Contains(got[0].html, "1 comment · 1 saved, not sent") || !strings.Contains(got[1].html, "2 comments · 2 saved, not sent") {
		t.Fatalf("held counts: %+v", got)
	}
	if body := post("/comments/send", nil); !strings.Contains(body, `"sent":[1,2,3]`) {
		t.Fatalf("run-wide Send: %s", body)
	}
	if got := buildCard("sent", true); !strings.Contains(got.html, "2 comments · 2 unread") || strings.Contains(got.html, "saved") {
		t.Fatalf("sent counts:\n%s", got.html)
	}
	if code := openSdlcBuild("tele", "work", true, "", &out, &errOut); code != 0 {
		t.Fatalf("build = %d %s\n%s", code, out.String(), errOut.String())
	}
	args, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Review the first line.", "Review the whole file.", "Review this plan.", "seed"} {
		if !bytes.Contains(args, []byte(want)) {
			t.Errorf("Build prompt missing %q", want)
		}
	}
	record, err := input.Load(root, "tele", "work")
	if err != nil || record.Notes[0].Reply != "Confirmed the seed." || record.Notes[0].DeliveredTo != "build" {
		t.Fatalf("Build delivery/reply = %+v %v", record, err)
	}
	if got := cards(); len(got) != 2 || got[1].href != prefix+"/canvas/build" || !strings.Contains(got[1].html, prefix+"/canvas/build/code.md") ||
		strings.Contains(got[1].html, "Review 1 file") || strings.Count(get(prefix), `">Build</a>`) != 1 {
		t.Fatalf("after Build, want its one ordinary card: %+v", got)
	}
	if _, err := run.Load(root, "tele", "review-seed-followup"); err != nil {
		t.Fatalf("Build followup was not opened: %v", err)
	}
	src, err := runSource(root, "tele", "work")
	if err != nil {
		t.Fatal(err)
	}
	base, head, err := rundiff.Ends(src)
	if err != nil || head != base {
		t.Fatalf("review created source commits: %s..%s %v", base, head, err)
	}
	md, err := run.Load(root, "tele", "work")
	if err != nil {
		t.Fatal(err)
	}
	if code := dispatchCascade("!!", "push", root, md, &out, &errOut); code != 0 || !strings.Contains(out.String(), "run closed (no project change to ship)") {
		t.Fatalf("close = %d %s\n%s", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(src.Dir); !os.IsNotExist(err) {
		t.Fatalf("closed run clone remains available: %v", err)
	}
	pinned := get(diff + "?at=" + head + "&comment=1&file=README.md")
	if !strings.Contains(pinned, "seed") || strings.Contains(pinned, "Send to agent") {
		t.Fatal("pinned comment view was not readable after closure")
	}
	t.Log("Design and the early Build card linked to an empty Diff before and after Advance, Build received and replied to all released feedback, and verified ship:none closed the run.")
}

func TestReviewBaseCommentsCLIAndSharedWriter(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	clone := sandbox.Path(root, "tele", "work")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.InitAt(t, clone)
	gittest.WriteFile(t, filepath.Join(clone, "README.md"), "original\n")
	gittest.WriteFile(t, filepath.Join(clone, "README.md "), "different blob\n")
	prefix := strings.Repeat("x", 1998)
	gittest.WriteFile(t, filepath.Join(clone, "passage.txt"), prefix+"— tail\n/ continued\n")
	gittest.Commit(t, clone, "literal filenames")
	gittest.Run(t, clone, "branch", "moe/work")
	var out, errOut bytes.Buffer
	if code := runInputAdd([]string{"tele/work", "--at", "base:README.md:1", "CLI feedback"}, &out, &errOut); code != 0 {
		t.Fatalf("input add = %d %s", code, errOut.String())
	}
	operation := testTool(mustCommandCatalog(root), "note_run")
	note := func(spec, text string) conversation.ActionResult {
		t.Helper()
		action := conversation.Action{Kind: "note_run", Target: "tele/work",
			Arguments: contextRequest(t, runInputRequest{Project: "tele", Run: "work", Text: text, At: spec})}
		result, err := operation.Apply(t.Context(), action, nil)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if result := note("base:README.md", "Shared feedback"); !strings.HasPrefix(result.State, "held") {
		t.Fatalf("note_run = %+v, want a held comment", result)
	}
	for _, spec := range []string{"base:README.md:0", "base:README.md:0-0", "base:README.md:1-0"} {
		errOut.Reset()
		if code := runInputAdd([]string{"tele/work", "--at", spec, "Invalid CLI feedback"}, &out, &errOut); code == 0 || !strings.Contains(errOut.String(), "invalid line range") {
			t.Errorf("input add --at %q = %d, %s", spec, code, errOut.String())
		}
		if result := note(spec, "Invalid shared feedback"); result.State != "refused" || !strings.Contains(result.Detail, "invalid line range") {
			t.Errorf("note_run at %q = %+v, want a range refusal", spec, result)
		}
	}
	if code := runInputAdd([]string{"tele/work", "--at", "base:README.md ", "Literal CLI feedback"}, &out, &errOut); code != 0 {
		t.Fatal(errOut.String())
	}
	for _, spec := range []string{"base:README.md ", "base:README.md :1"} {
		if result := note(spec, "Literal shared feedback"); !strings.HasPrefix(result.State, "held") {
			t.Fatalf("note_run at %q = %+v, want a held comment", spec, result)
		}
	}

	f, err := input.Load(root, "tele", "work")
	if err != nil || len(f.Held()) != 5 || f.Notes[0].Anchor.Quote != "original" || !f.Notes[1].Anchor.IsWholeFile() {
		t.Fatalf("held base anchors = %+v, %v", f, err)
	}
	wantBlob := gittest.Output(t, clone, "rev-parse", "HEAD:README.md ")
	for _, e := range f.Notes[2:] {
		if a := e.Anchor; a.Path != "README.md " || a.Blob != wantBlob {
			t.Errorf("literal address resolved to %+v, want README.md with a trailing space at %s", a, wantBlob)
		}
	}
	if !f.Notes[2].Anchor.IsWholeFile() || !f.Notes[3].Anchor.IsWholeFile() || f.Notes[4].Anchor.Quote != "different blob" {
		t.Fatal("literal whole-file and line addresses lost their shape")
	}

	const passage = "base:passage.txt:1-2"
	if code := runInputAdd([]string{"tele/work", "--at", passage, "CLI passage"}, &out, &errOut); code != 0 {
		t.Fatal(errOut.String())
	}
	if result := note(passage, "Shared passage"); !strings.HasPrefix(result.State, "held") {
		t.Fatalf("note_run at %q = %+v, want a held comment", passage, result)
	}
	f, err = input.Load(root, "tele", "work")
	if err != nil || len(f.Held()) != 7 {
		t.Fatalf("held base anchors = %+v, %v", f, err)
	}
	for _, entry := range f.Notes[5:] {
		if a := entry.Anchor; a.Address() != passage || a.Quote != prefix {
			t.Errorf("%s saved %s with a %d-byte quote, want %s with the contiguous %d-byte prefix",
				entry.Text, a.Address(), len(a.Quote), passage, len(prefix))
		}
	}
}
