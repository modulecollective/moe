package cli

import (
	"bytes"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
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
		if got := installedChoreFile(t, root, "moe", outsideActivity, "chore.json"); got != "{\n  \"cadence\": \"30d\",\n  \"cooldown\": \"7d\"\n}\n" {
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
	form := url.Values{"name": {outsideActivity}, "cadence": {"7d"}, "cooldown": {"7d"}, "prompt": {strings.ReplaceAll(wantPrompt, "\n", "\r\n")}}
	if rr := do(t, h, "POST", "/projects/moe/chores/new", form); rr.Code != http.StatusSeeOther {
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
	if rr := do(t, h, "GET", "/projects/moe/chores/new?template=outside-activity", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("installed template: %d", rr.Code)
	}
}

// The band design leans on one thing no other test drives: a design turn
// that edits the twin and stamps close lands both the canvas and the
// twin edit, and the close is the completion that starts the next
// cadence.
func TestOutsideActivityBandClosesAtDesignKeepingTwinEdit(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	suppressNextStagePrompt(t)
	for _, doc := range []string{"vision", "architecture", "patterns", "operations", "glossary"} {
		gittest.WriteFile(t, filepath.Join(root, "projects/tele/digital-twin", doc+".md"), "# "+doc+"\n\nBefore the band.\n")
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "seed twin")

	untouchedChoreEditor(t)
	var out, errs bytes.Buffer
	if code := Run([]string{"chore", "new", "tele/" + outsideActivity}, &out, &errs); code != 0 {
		t.Fatalf("chore new exit %d: %s", code, &errs)
	}
	if code := Run([]string{"chore", "open", "tele/" + outsideActivity}, &out, &errs); code != 0 {
		t.Fatalf("chore open exit %d: %s", code, &errs)
	}
	canvasRel := run.ContentPath("tele", outsideActivity, "design")
	seeded, err := os.ReadFile(filepath.Join(root, canvasRel))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(seeded), "# Summarise outside activity") {
		t.Fatalf("run not seeded from the template prompt: %s", seeded)
	}
	if st := choreState(t, root, "tele", outsideActivity); st.OpenRun != outsideActivity || !st.LastCompleted.IsZero() {
		t.Fatalf("after open: %+v", st)
	}

	agenttest.FakeOnPath(t, "claude", `#!/bin/sh
set -eu
prompt=
next=0
for a in "$@"; do
 if [ "$next" = 1 ]; then prompt=$a; next=0; fi
 case "$a" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
sed -i '0,/"status":"blocked"/s//"status":"close"/' "$canvas"
printf '\n## Band\n\nRange 1111..2222. Nothing landed outside MoE.\n' >> "$canvas"
printf '\nAfter the band.\n' >> "${canvas%%/runs/*}/digital-twin/vision.md"
`)
	out.Reset()
	errs.Reset()
	if code := Run([]string{"sdlc", "design", "--once", "tele/" + outsideActivity}, &out, &errs); code != 0 {
		t.Fatalf("design --once exit %d: %s %s", code, &out, &errs)
	}

	md, err := run.Load(root, "tele", outsideActivity)
	if err != nil {
		t.Fatal(err)
	}
	if md.Status != run.StatusClosed {
		t.Fatalf("run status %s: %s %s", md.Status, &out, &errs)
	}
	// Committed on bureaucracy main, not only present in the checkout.
	if got := gittest.Output(t, root, "show", "main:"+canvasRel); !strings.Contains(got, "Range 1111..2222") || !strings.Contains(got, `"status":"close"`) {
		t.Fatalf("band canvas not on main: %s", got)
	}
	if got := gittest.Output(t, root, "show", "main:projects/tele/digital-twin/vision.md"); !strings.Contains(got, "Before the band.") || !strings.Contains(got, "After the band.") {
		t.Fatalf("twin edit not on main: %q", got)
	}
	if dirty := gittest.Output(t, root, "status", "--porcelain"); strings.TrimSpace(dirty) != "" {
		t.Fatalf("close left the journal dirty: %s", dirty)
	}

	st := choreState(t, root, "tele", outsideActivity)
	if st.LastCompleted.IsZero() || st.OpenRun != "" || st.Due || !st.CooldownBlocking {
		t.Fatalf("after close: %+v", st)
	}
	if left := time.Until(st.NextEligible); left < 6*24*time.Hour || left > 7*24*time.Hour {
		t.Fatalf("next eligible in %s, want about a week", left)
	}
	// The clock, not a second open, brings the next band.
	out.Reset()
	errs.Reset()
	if code := Run([]string{"chore", "open", "tele/" + outsideActivity}, &out, &errs); code == 0 || !strings.Contains(errs.String(), "cooling down") {
		t.Fatalf("second open exit %d: %s", code, &errs)
	}
}
