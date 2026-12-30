package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/activity"
	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

const outsideActivity = "outside-activity"

// shippedTemplateFile reads a template from the source tree, not through
// the code under test.
func shippedTemplateFile(t *testing.T, name, file string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "chore", "templates", name, file))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func installedChoreFile(t *testing.T, root, project, name, file string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, chore.Dir(project, name), file))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// untouchedChoreEditor saves the form exactly as it was handed over and
// records it.
func untouchedChoreEditor(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	script := filepath.Join(dir, "editor")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncp \"$1\" '"+seen+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", script)
	return seen
}

func choreState(t *testing.T, root, project, name string) chore.State {
	t.Helper()
	states, err := gatherChoreStates(root, project)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range states {
		if s.Definition.Name == name {
			return s
		}
	}
	t.Fatalf("chore %s/%s not found", project, name)
	return chore.State{}
}

func TestChoreNewPrefillsFromShippedTemplate(t *testing.T) {
	wantJSON := shippedTemplateFile(t, outsideActivity, "chore.json")
	wantPrompt := shippedTemplateFile(t, outsideActivity, "prompt.md")

	t.Run("untouched form installs the template", func(t *testing.T) {
		root := seedChoreRoot(t)
		seen := untouchedChoreEditor(t)
		var out, errb bytes.Buffer
		if code := runChoreNew([]string{"moe/" + outsideActivity}, &out, &errb); code != 0 {
			t.Fatalf("new = %d: %s", code, errb.String())
		}
		handed, _ := os.ReadFile(seen)
		if want := "trigger:\ncadence: 7d\ncooldown: 7d\nwhen:\nonce_if_missing:\nworkflow:\n---\n" + wantPrompt; string(handed) != want {
			t.Errorf("editor was handed %q", handed)
		}
		if got := installedChoreFile(t, root, "moe", outsideActivity, "chore.json"); got != wantJSON {
			t.Errorf("chore.json %q, template %q", got, wantJSON)
		}
		if got := installedChoreFile(t, root, "moe", outsideActivity, "prompt.md"); got != wantPrompt {
			t.Errorf("prompt.md differs from the template: %q", got)
		}
		for _, want := range []string{"chore new: prefilled from the shipped outside-activity template", "added chore moe/outside-activity"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("stdout %q lacks %q", out.String(), want)
			}
		}
		// Never completed, so the first band is due at once.
		st := choreState(t, root, "moe", outsideActivity)
		if !st.Due || !strings.Contains(st.ReasonString(), "cadence") {
			t.Fatalf("installed chore due=%v reasons=%q", st.Due, st.ReasonString())
		}
	})

	t.Run("a flag overrides one field", func(t *testing.T) {
		root := seedChoreRoot(t)
		untouchedChoreEditor(t)
		var out, errb bytes.Buffer
		if code := runChoreNew([]string{"moe/" + outsideActivity, "--cadence", "30d"}, &out, &errb); code != 0 {
			t.Fatalf("new = %d: %s", code, errb.String())
		}
		if got := installedChoreFile(t, root, "moe", outsideActivity, "chore.json"); got != "{\n  \"cadence\": \"30d\",\n  \"cooldown\": \"7d\",\n  \"template\": \"outside-activity\"\n}\n" {
			t.Errorf("chore.json %q", got)
		}
		if got := installedChoreFile(t, root, "moe", outsideActivity, "prompt.md"); got != wantPrompt {
			t.Errorf("prompt.md differs from the template: %q", got)
		}
	})

	t.Run("another name gets the blank form", func(t *testing.T) {
		seedChoreRoot(t)
		seen := untouchedChoreEditor(t)
		var out, errb bytes.Buffer
		// No family set, so the save is refused after the editor ran.
		if code := runChoreNew([]string{"moe/outside-activity-2"}, &out, &errb); code == 0 {
			t.Fatal("a blank form saved")
		}
		handed, _ := os.ReadFile(seen)
		if !strings.HasSuffix(string(handed), "---\n# outside-activity-2\n") || strings.Contains(out.String(), "prefilled") {
			t.Fatalf("handed %q, stdout %q", handed, out.String())
		}
	})
}

func TestServeNewChoreFormOffersShippedTemplate(t *testing.T) {
	root, h, _ := choreServer(t, "")
	wantPrompt := shippedTemplateFile(t, outsideActivity, "prompt.md")
	link := `href="/projects/moe/chores/new?template=outside-activity"`

	blank := do(t, h, "GET", "/projects/moe/chores/new", nil).Body.String()
	if !strings.Contains(blank, link) {
		t.Fatal("blank form does not offer the template")
	}
	// The review installs this one; the form never offers it.
	if strings.Contains(blank, "template="+chore.SeedDigitalTwin) {
		t.Fatal("form offers a review-only template")
	}
	if rr := do(t, h, "GET", "/projects/moe/chores/new?template="+chore.SeedDigitalTwin, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("review-only template: %d", rr.Code)
	}
	if rr := do(t, h, "GET", "/projects/moe/chores/new?template=no-such", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown template: %d", rr.Code)
	}

	before := headSHA(t, root)
	rr := do(t, h, "GET", "/projects/moe/chores/new?template=outside-activity", nil)
	body := rr.Body.String()
	if rr.Code != http.StatusOK {
		t.Fatalf("prefilled form: %d", rr.Code)
	}
	for _, want := range []string{`name="name" required autofocus value="outside-activity"`, `name="cadence" value="7d"`, `name="cooldown" value="7d"`,
		"Prefilled from the shipped <code>outside-activity</code> template.", "# Summarise outside activity"} {
		if !strings.Contains(body, want) {
			t.Errorf("prefilled form lacks %q", want)
		}
	}
	if headSHA(t, root) != before {
		t.Fatal("rendering the form committed")
	}

	// Submitting the prefill as a browser would (CRLF line ends) installs
	// the template's own bytes.
	form := url.Values{"template": {outsideActivity}, "name": {outsideActivity}, "cadence": {"7d"}, "cooldown": {"7d"}, "prompt": {strings.ReplaceAll(wantPrompt, "\n", "\r\n")}}
	if rr := do(t, h, "POST", "/projects/moe/chores/new", form); rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/projects/moe/activity?source=outside" {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	if got := installedChoreFile(t, root, "moe", outsideActivity, "chore.json"); got != shippedTemplateFile(t, outsideActivity, "chore.json") {
		t.Errorf("chore.json %q", got)
	}
	if got := installedChoreFile(t, root, "moe", outsideActivity, "prompt.md"); got != wantPrompt {
		t.Errorf("prompt.md differs from the template: %q", got)
	}

	// Defined now, so there is nothing left to offer.
	if strings.Contains(do(t, h, "GET", "/projects/moe/chores/new", nil).Body.String(), link) {
		t.Fatal("form still offers an installed template")
	}
	if rr := do(t, h, "GET", "/projects/moe/chores/new?template=outside-activity", nil); rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/chore/moe/outside-activity" {
		t.Fatalf("installed template: %d", rr.Code)
	}
}

// The fake agent executes the actual materialised skill command in its
// session snapshot before writing each Design turn.
func TestOutsideActivityBandClosesAtDesignKeepingTwinEdit(t *testing.T) {
	root := newMoeHome(t)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("NO_COLOR", "1")
	suppressNextStagePrompt(t)
	for _, doc := range []string{"vision", "architecture", "patterns", "operations", "glossary"} {
		gittest.WriteFile(t, filepath.Join(root, "projects/tele/digital-twin", doc+".md"), "# "+doc+"\n\nBefore the band.\n")
	}
	gittest.Commit(t, root, "seed twin")
	project, err := project.Load(root, "tele")
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "projects/tele/src")
	first := gittest.Output(t, source, "rev-list", "--max-parents=0", "HEAD")
	advanceSource := func(message string) string {
		t.Helper()
		gittest.WriteFile(t, filepath.Join(source, "README.md"), message+"\n")
		gittest.Commit(t, source, message)
		gittest.Run(t, source, "push", "origin", "HEAD:main")
		gittest.Commit(t, root, "move source pointer")
		return gittest.HeadSHA(t, source)
	}
	tip := advanceSource("An outside contribution")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	agenttest.FakeOnPath(t, "moe", fmt.Sprintf("#!/bin/sh\nexport MOE_TEST_ACTIVITY_COMMAND=1 GORACE=atexit_sleep_ms=0\nexec '%s' -test.run='^TestOutsideActivityLookupProcess$' -- \"$@\"\n", self))
	t.Setenv("MOE_ACTIVITY_SOURCE", project.Remote)
	evidence := filepath.Join(t.TempDir(), "lookup.json")
	t.Setenv("MOE_ACTIVITY_EVIDENCE", evidence)
	agenttest.FakeOnPath(t, "claude", `#!/bin/sh
set -eu
prompt=
next=0
for a in "$@"; do
 if [ "$next" = 1 ]; then prompt=$a; next=0; fi
 case "$a" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
session_root=$(printf '%s' "$canvas" | sed 's@/projects/.*@@')
skill="$session_root/.codex/skills/moe-context/SKILL.md"
lookup=$(sed -n '/^MOE_HOME=.* moe project activity .* --source outside$/p' "$skill")
grep -q 'moe-context' "$canvas"
test -n "$lookup"
if ! sh -c "$lookup" > "$MOE_ACTIVITY_EVIDENCE"; then
  printf '\nLookup failed.\n' >> "$canvas"
  exit 0
fi
from=$(sed -n 's/.*"to": "\([a-f0-9]*\)".*/\1/p' "$MOE_ACTIVITY_EVIDENCE" | head -n1)
if [ -z "$from" ]; then
  grep -q '"entries": \[\]' "$MOE_ACTIVITY_EVIDENCE"
  from=$(git --git-dir="$MOE_ACTIVITY_SOURCE" rev-list --max-parents=0 main)
fi
test "$from" = "$MOE_ACTIVITY_EXPECT_FROM"
to=$(git --git-dir="$MOE_ACTIVITY_SOURCE" rev-parse main)
from_date=$(git --git-dir="$MOE_ACTIVITY_SOURCE" show -s --format=%as "$from")
to_date=$(git --git-dir="$MOE_ACTIVITY_SOURCE" show -s --format=%as "$to")
printf '# %s\n\n## Gate\n\n`+"```"+`json\n{"status":"close"}\n`+"```"+`\n\n## Summary\n\nRange: %s..%s (%s to %s)\n\nReviewed the source history.\n' "$MOE_ACTIVITY_HEADLINE" "$from" "$to" "$from_date" "$to_date" > "$canvas"
printf '\nAfter the band.\n' >> "${canvas%%/runs/*}/digital-twin/vision.md"
`)
	command := func(args ...string) string {
		t.Helper()
		var out, errs bytes.Buffer
		if code := Run(args, &out, &errs); code != 0 {
			t.Fatalf("%v exit %d: %s %s", args, code, &out, &errs)
		}
		return out.String()
	}
	turn := func(slug, headline, expected string) activity.Result {
		t.Helper()
		t.Setenv("MOE_ACTIVITY_HEADLINE", headline)
		t.Setenv("MOE_ACTIVITY_EXPECT_FROM", expected)
		command("sdlc", "design", "--once", "tele/"+slug)
		md, err := run.Load(root, "tele", slug)
		if err != nil || md.Status != run.StatusClosed {
			t.Fatalf("after Design: %+v %v", md, err)
		}
		data, err := os.ReadFile(evidence)
		if err != nil {
			t.Fatal(err)
		}
		var result activity.Result
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}

	untouchedChoreEditor(t)
	command("chore", "new", "tele/"+outsideActivity)
	if st := choreState(t, root, "tele", outsideActivity); !st.Due || st.OpenRun != "" {
		t.Fatalf("after install: %+v", st)
	}
	command("chore", "open", "tele/"+outsideActivity)
	if st := choreState(t, root, "tele", outsideActivity); st.OpenRun != outsideActivity {
		t.Fatalf("first band did not use the bare slug: %+v", st)
	}
	if got := turn(outsideActivity, "Bring outside work into view", first); len(got.Entries) != 0 {
		t.Fatalf("initial lookup: %+v", got)
	}
	read := activityCLI(t, "tele", "outside")
	if len(read.Entries) != 1 || read.Entries[0].Range.From != first || read.Entries[0].Range.To != tip {
		t.Fatalf("first publication: %+v", read)
	}
	if got := gittest.Output(t, root, "show", "main:projects/tele/digital-twin/vision.md"); !strings.Contains(got, "Before the band.") || !strings.Contains(got, "After the band.") {
		t.Fatalf("twin edit not on main: %q", got)
	}
	st := choreState(t, root, "tele", outsideActivity)
	if st.LastCompleted.IsZero() || st.Due || st.OpenRun != "" || !st.CooldownBlocking {
		t.Fatalf("first completion: %+v", st)
	}
	if left := time.Until(st.NextEligible); left < 6*24*time.Hour || left > 7*24*time.Hour {
		t.Fatalf("next eligible in %s, want about a week", left)
	}
	var out, errs bytes.Buffer
	if code := Run([]string{"chore", "open", "tele/" + outsideActivity}, &out, &errs); code == 0 || !strings.Contains(errs.String(), "cooling down") {
		t.Fatalf("second open exit %d: %s", code, &errs)
	}

	command("chore", "rm", "tele/"+outsideActivity)
	ordinary := chore.Spec{Cadence: "7d", Prompt: shippedTemplateFile(t, outsideActivity, "prompt.md")}
	if err := chore.Create(root, "tele", outsideActivity, ordinary); err != nil {
		t.Fatal(err)
	}
	command("chore", "open", "tele/"+outsideActivity, "--now")
	plain := choreState(t, root, "tele", outsideActivity).OpenRun
	md, err := run.Load(root, "tele", plain)
	if err != nil {
		t.Fatal(err)
	}
	activityBand(t, root, md, "# Unmarked lookalike"+activityGate+"\n## Summary\n\nCopied prompt, ordinary history.")
	activityReceipt(t, root, md, run.StatusClosed, trailers.Block{Closed: "operator"})
	command("chore", "rm", "tele/"+outsideActivity)

	const newName = "weekly-brief"
	for _, slug := range []string{newName, newName + "-" + time.Now().Local().Format(time.DateOnly)} {
		md := activityRun(t, root, "tele", slug, trailers.Block{})
		activityReceipt(t, root, md, run.StatusClosed, trailers.Block{Closed: "operator"})
	}
	quietTip := advanceSource("A commit landed by MoE")
	activityMerge(t, root, "tele", "moe-landed", "Land the second commit", "")
	command("chore", "new", "tele/"+newName, "--template", outsideActivity)
	command("chore", "open", "tele/"+newName)
	secondRun := choreState(t, root, "tele", newName).OpenRun
	if secondRun == "" || secondRun == newName || !strings.HasSuffix(secondRun, "-2") {
		t.Fatalf("second band did not avoid occupied slugs: %q", secondRun)
	}
	if got := turn(secondRun, "No outside changes", tip); len(got.Entries) != 1 || got.Entries[0].Run != "tele/"+outsideActivity {
		t.Fatalf("second lookup: %+v", got)
	}
	activityMerge(t, root, "tele", "newer-merge", "Land another MoE change", "")
	all := activityCLI(t, "tele", "all")
	if len(all.Entries) != 4 || all.Entries[0].Run != "tele/newer-merge" || all.Entries[1].Run != "tele/"+secondRun || all.Entries[1].Range.To != quietTip || !all.Entries[1].Quiet {
		t.Fatalf("mixed read: %+v", all.Entries)
	}
	command("chore", "open", "tele/"+newName, "--now")
	third := choreState(t, root, "tele", newName).OpenRun
	command("chore", "rm", "tele/"+newName)
	if got := turn(third, "Check the latest source", quietTip); len(got.Entries) != 2 || got.Entries[0].Run != "tele/"+secondRun || got.Entries[0].Range.To != quietTip {
		t.Fatalf("third lookup after removal: %+v", got)
	}
	after := activityCLI(t, "tele", "outside")
	page := do(t, activityHandler(t, root), "GET", "/projects/tele/activity?source=outside", nil).Body.String()
	if len(after.Entries) != 3 || !strings.Contains(page, "Continue from the last summary") || strings.Count(page, `class="activity-item`) != 3 {
		t.Fatal("page and CLI disagreed after removing the definition")
	}
	if dirty := gittest.Output(t, root, "status", "--porcelain"); dirty != "" {
		t.Fatalf("close or lookup left the journal dirty: %s", dirty)
	}
	t.Log("three actual closes at Design; materialised command read no range then the first and quiet tips, including after removal; source and twin changes were committed")
}

func TestOutsideActivityLookupProcess(t *testing.T) {
	if os.Getenv("MOE_TEST_ACTIVITY_COMMAND") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Exit(Run(os.Args[i+1:], os.Stdout, os.Stderr))
		}
	}
	os.Exit(2)
}

func TestOutsideActivityExplicitTemplateAndEditor(t *testing.T) {
	root := seedChoreRoot(t)
	original := headSHA(t, root)
	editorMustNotRun(t)
	for _, args := range [][]string{
		{"moe/weekly-brief", "--template", "outside-activity", "--blank"},
		{"moe/weekly-brief", "--template", "seed-digital-twin"},
		{"moe/weekly-brief", "--template", "unknown"},
		{"moe/weekly-brief", "--template", ""},
	} {
		var out, errs bytes.Buffer
		if code := runChoreNew(args, &out, &errs); code != 2 || headSHA(t, root) != original {
			t.Fatalf("runChoreNew %v = %d %s", args, code, &errs)
		}
	}
	runCmd := func(args ...string) string {
		t.Helper()
		var out, errs bytes.Buffer
		if code := Run(args, &out, &errs); code != 0 {
			t.Fatalf("%v = %d: %s", args, code, &errs)
		}
		return out.String()
	}
	seen := fakeChoreEditor(t, "cadence: 20d\ncooldown: 2d\n---\n# Edited summary prompt\n")
	out := runCmd("chore", "new", "moe/weekly-brief", "--template", outsideActivity, "--cadence", "14d")
	handed, _ := os.ReadFile(seen)
	if !strings.Contains(string(handed), "cadence: 14d\ncooldown: 7d") || !strings.Contains(out, "template for moe/weekly-brief") {
		t.Fatalf("editor got %q. CLI gave %q", handed, out)
	}
	spec, err := chore.LoadSpec(root, "moe", "weekly-brief")
	if err != nil || spec.Template != outsideActivity || spec.Cadence != "20d" || spec.Prompt != "# Edited summary prompt\n" {
		t.Fatalf("saved: %+v %v", spec, err)
	}
	ordinary := spec
	ordinary.Template = ""
	if chore.SpecRevision(ordinary) == chore.SpecRevision(spec) {
		t.Fatal("association missing from revision")
	}
	runCmd("chore", "edit", "moe/weekly-brief", "--cadence", "21d")
	fakeChoreEditor(t, "cadence: 21d\ncooldown: 2d\n---\n# Editor update\n")
	runCmd("chore", "edit", "moe/weekly-brief")
	after, err := chore.LoadSpec(root, "moe", "weekly-brief")
	if err != nil || after.Template != outsideActivity || after.Prompt != "# Editor update\n" {
		t.Fatalf("after both edits: %+v %v", after, err)
	}
	before := headSHA(t, root)
	untouchedChoreEditor(t)
	if got := runCmd("chore", "edit", "moe/weekly-brief"); !strings.Contains(got, "unchanged") || headSHA(t, root) != before {
		t.Fatalf("no-op: %q", got)
	}
	runCmd("chore", "new", "moe/outside-activity", "--blank", "--cadence", "2d")
	blank, _ := chore.LoadSpec(root, "moe", outsideActivity)
	if blank.Template != "" || blank.Prompt != "# outside-activity\n" {
		t.Fatalf("blank: %+v", blank)
	}
	idx, err := run.BuildJournalIndex(root)
	if err != nil || len(idx.ChoreOpens) != 0 {
		t.Fatalf("setup opened a run: %v %v", idx, err)
	}
	t.Log("editor saw flag precedence and saved its own values; flag and editor updates kept association; unchanged edit and refused choices left HEAD unchanged")
}

func TestOutsideActivitySetupRecovery(t *testing.T) {
	root, h, _ := choreServer(t, "")
	gittest.WriteAndCommit(t, root, "projects/moe/project.json", `{"id":"moe","remote":"/source","default_branch":"main"}`, "Register project for Activity")
	newURL := "/projects/moe/chores/new"
	templateURL := newURL + "?template=outside-activity"
	outsideURL := "/projects/moe/activity?source=outside"
	post := func(path string, form url.Values, want int) string {
		t.Helper()
		rr := do(t, h, "POST", path, form)
		if rr.Code != want {
			t.Fatalf("POST %s: %d %s", path, rr.Code, rr.Body.String())
		}
		return rr.Body.String()
	}
	post(newURL, url.Values{"name": {outsideActivity}, "cadence": {"2d"}, "prompt": {shippedTemplateFile(t, outsideActivity, "prompt.md")}}, http.StatusSeeOther)
	blank, _ := chore.LoadSpec(root, "moe", outsideActivity)
	if blank.Template != "" {
		t.Fatal("a blank form implicitly associated its name")
	}
	before := headSHA(t, root)
	form := do(t, h, "GET", templateURL, nil).Body.String()
	for _, want := range []string{`autofocus value=""`, "This name is already in use", `href="` + outsideURL + `">Cancel`, `<details><summary>Other chore settings`} {
		if !strings.Contains(form, want) {
			t.Errorf("colliding setup lacks %q", want)
		}
	}
	_ = do(t, h, "GET", outsideURL, nil)
	if headSHA(t, root) != before {
		t.Fatal("GET or Cancel wrote a definition")
	}
	values := url.Values{"template": {outsideActivity}, "name": {"weekly-brief"}, "cadence": {"3d"}, "cooldown": {"4d"}, "prompt": {"\r\n# Kept\r\n\r\nSecond line.\r\n"}}
	body := post(newURL, values, http.StatusUnprocessableEntity)
	for _, want := range []string{`name="template" value="outside-activity"`, `value="weekly-brief"`, `value="3d"`, `value="4d"`, "rows=\"14\">\n\n# Kept", "Second line.", "cadence", "<details open>"} {
		if !strings.Contains(body, want) {
			t.Errorf("refused setup lacks %q", want)
		}
	}
	for _, choice := range []string{"unknown", chore.SeedDigitalTwin} {
		values.Set("template", choice)
		if got := post(newURL, values, http.StatusUnprocessableEntity); !strings.Contains(got, `value="`+choice+`"`) {
			t.Errorf("selection lost on refusal: %s", choice)
		}
	}
	if headSHA(t, root) != before {
		t.Fatal("a refused POST changed HEAD")
	}
	values.Set("template", outsideActivity)
	values.Set("cadence", "18d")
	rr := do(t, h, "POST", newURL, values)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != outsideURL {
		t.Fatalf("retry: %d %q", rr.Code, rr.Header().Get("Location"))
	}
	spec, _ := chore.LoadSpec(root, "moe", "weekly-brief")
	if spec.Template != outsideActivity || spec.Cadence != "18d" || spec.Prompt != "\n# Kept\n\nSecond line.\n" {
		t.Fatalf("retry saved %+v", spec)
	}
	page := do(t, h, "GET", outsideURL, nil).Body.String()
	if !strings.Contains(page, "weekly-brief") || !strings.Contains(page, "A docket ride can queue this chore when project and chore settings are readable across the register") {
		t.Fatalf("saved chore state: %s", page)
	}
	rev := chore.SpecRevision(spec)
	edit := url.Values{"revision": {rev}, "cadence": {spec.Cadence}, "cooldown": {spec.Cooldown}, "prompt": {spec.Prompt}}
	before = headSHA(t, root)
	post("/chore/moe/weekly-brief/edit", edit, http.StatusSeeOther)
	if headSHA(t, root) != before {
		t.Fatal("no-op web edit committed")
	}
	edit.Set("prompt", "# Web edit\n")
	post("/chore/moe/weekly-brief/edit", edit, http.StatusSeeOther)
	before = headSHA(t, root)
	edit.Set("prompt", "# Stale edit\n")
	if page := post("/chore/moe/weekly-brief/edit", edit, http.StatusUnprocessableEntity); !strings.Contains(page, "changed since it was opened") {
		t.Fatalf("wrong stale response: %s", page)
	}
	spec, _ = chore.LoadSpec(root, "moe", "weekly-brief")
	if spec.Template != outsideActivity || spec.Prompt != "# Web edit\n" || headSHA(t, root) != before {
		t.Fatalf("stale save changed the definition: %+v", spec)
	}
	t.Log("web collision and validation kept edits; corrected CRLF submission installed the marker; no-op and stale edit left HEAD unchanged")
}
