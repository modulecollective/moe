package serve

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/modulecollective/moe/internal/agent/claude"
	_ "github.com/modulecollective/moe/internal/agent/codex"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/project"
)

func TestAgentControlAndRefreshWithoutArming(t *testing.T) {
	root := gittest.InitSeeded(t)
	s := newTestServer(t, Options{Root: root, GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return nil, 0, 0, nil, nil }})
	setting := func() string {
		t.Helper()
		return htmlSection(t, getBody(t, s, "/serve"), `<div class="setting" id="agent-default">`, "</div>")
	}
	body := setting()
	for _, want := range []string{`aria-pressed="true" title="Use each stage&#39;s model stylesheet.">Stylesheet<`, `name="agent" value="codex"`, `name="agent" value="claude"`, `name="revision" value="0"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s in %s", want, body)
		}
	}
	if r := postForm(t, s, "/agent", "agent=codex&revision=0"); r.Code != http.StatusSeeOther || r.Header().Get("Location") != "/serve" {
		t.Fatalf("set %d %s", r.Code, r.Body.String())
	}
	head := gittest.HeadSHA(t, root)
	if r := postForm(t, s, "/agent", "agent=codex&revision=0"); r.Code != http.StatusSeeOther || gittest.HeadSHA(t, root) != head {
		t.Fatal("duplicate committed")
	}
	if r := postForm(t, s, "/agent", "agent=claude&revision=0"); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), `aria-pressed="true" title="Use Codex for every stage.">Codex<`) || !strings.Contains(r.Body.String(), `value="1"`) {
		t.Fatalf("stale %d %s", r.Code, r.Body.String())
	}
	if r := postForm(t, s, "/agent", "agent=reset&revision=1"); r.Code != http.StatusSeeOther {
		t.Fatalf("reset %d %s", r.Code, r.Body.String())
	}
	state, err := overrides.SetAgent(root, "claude", nil)
	if err != nil {
		t.Fatal(err)
	}
	head = gittest.HeadSHA(t, root)
	// A remote write reads as set at its latest revision, and reading it
	// commits nothing.
	if body := setting(); !strings.Contains(body, `aria-pressed="true" title="Use Claude for every stage.">Claude<`) || !strings.Contains(body, `name="revision" value="3"`) || state.Revision != 3 {
		t.Fatalf("remote write: %s", body)
	}
	getBody(t, s, "/")
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("read committed")
	}
	if err := os.WriteFile(filepath.Join(root, overrides.FileName), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if body := setting(); !strings.Contains(body, "overrides.json") {
		t.Fatalf("malformed record hidden: %s", body)
	}
	if c, _ := s.children.get("heartbeat:_cabinet"); c != nil {
		t.Fatal("setting spawned a child")
	}
}

func TestAgentBadRequests(t *testing.T) {
	s := newTestServer(t, Options{Root: gittest.InitSeeded(t)})
	for _, form := range []string{"agent=codex", "agent=codex&revision=x", "agent=other&revision=0", "agent=&revision=0", "agent=reset&revision=-1", "agent=%20codex%20&revision=0"} {
		if r := postForm(t, s, "/agent", form); r.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", form, r.Code, r.Body.String())
		}
	}
}

func TestTemporaryAgentDoesNotFreezeRexLaunchArguments(t *testing.T) {
	root := gittest.InitSeeded(t)
	if _, err := overrides.SetAgent(root, "codex", nil); err != nil {
		t.Fatal(err)
	}
	fake := newFakeRex(t)
	fake.reply("run", `{"block_ids":["block:A"]}`, 0)
	fake.reply("wait", `{"exit_code":0}`, 0)
	s := rexServer(t, fake, Options{Root: root, MoeBin: "/bin/true", Heartbeat: &fakeHeartbeat{due: []string{"_cabinet"}}})
	s.heartbeatTick()
	c, ok := s.children.get("heartbeat:_cabinet")
	if !ok {
		t.Fatal("Rex child missing")
	}
	waitFor(t, "Rex settlement", c.isSettled)
	launches := 0
	for _, call := range fake.calls() {
		if strings.HasPrefix(call, "run ") {
			launches++
			if strings.Contains(call, "--agent") || strings.Contains(call, "MOE_FORCE_AGENT=") {
				t.Fatalf("temporary choice frozen into host arguments: %s", call)
			}
			if !strings.Contains(call, " pulse new --dynamic --heartbeat --emit-run ") {
				t.Fatalf("wrong child: %s", call)
			}
		}
	}
	if launches != 1 {
		t.Fatalf("Rex launches=%d", launches)
	}
}

func TestAgentMenuStatesAndConflictRecovery(t *testing.T) {
	root := gittest.InitSeeded(t)
	s := newTestServer(t, Options{Root: root, GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return nil, 0, 0, nil, nil }})
	t.Setenv("MOE_FORCE_AGENT", "claude")
	for _, name := range []string{"", "codex", "claude", ""} {
		if _, err := overrides.SetAgent(root, name, nil); err != nil {
			t.Fatal(err)
		}
		body := getBody(t, s, "/serve")
		setting := htmlSection(t, body, `<div class="setting" id="agent-default">`, "\n</div>")
		for _, want := range []string{"Agent default", "This process forces claude.", `method="post" action="/agent"`, ">Stylesheet<", ">Claude<", ">Codex<"} {
			if !strings.Contains(setting, want) {
				t.Fatalf("setting missing %q: %s", want, setting)
			}
		}
		if n := strings.Count(setting, `aria-pressed="true"`); n != 1 {
			t.Fatalf("%d current segments", n)
		}
		current := "Stylesheet"
		if name != "" {
			current = strings.ToUpper(name[:1]) + name[1:]
		}
		if !strings.Contains(setting, `aria-pressed="true" title="`) || !strings.Contains(setting[strings.Index(setting, `aria-pressed="true"`):], ">"+current+"<") {
			t.Fatalf("current segment is not %s: %s", current, setting)
		}
		// The setting lives on /serve and nowhere else.
		if strings.Contains(getBody(t, s, "/"), `action="/agent"`) {
			t.Fatal("agent setting rendered off /serve")
		}
	}
	state, err := overrides.SetAgent(root, "codex", nil)
	if err != nil {
		t.Fatal(err)
	}
	r := postForm(t, s, "/agent", "agent=claude&revision=0")
	body := r.Body.String()
	for _, want := range []string{"<!doctype html>", `/static/style.css`, "Agent default changed", fmt.Sprintf(`name="revision" value="%d"`, state.Revision), `href="/serve"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("conflict missing %q: %s", want, body)
		}
	}
	if r.Code != http.StatusConflict {
		t.Fatalf("conflict status %d", r.Code)
	}
	revision := htmlSection(t, body[strings.Index(body, "<main"):], `name="revision" value="`, `"`)
	if revision != fmt.Sprint(state.Revision) {
		t.Fatalf("retry showed revision %s, want %d", revision, state.Revision)
	}
	if r := postForm(t, s, "/agent", "agent=claude&revision="+revision); r.Code != http.StatusSeeOther {
		t.Fatal(r.Body.String())
	}
}

func TestHeaderObservationTracksExceptions(t *testing.T) {
	for _, armed := range []bool{false, true} {
		t.Run(fmt.Sprint(armed), func(t *testing.T) {
			root, _ := pusherFixture(t)
			seedProject(t, root, "alpha")
			gittest.Run(t, root, "add", "-A")
			gittest.Commit(t, root, "project")
			gittest.Run(t, root, "push", "origin", "main")
			s := newTestServer(t, Options{Root: root, Dynamic: armed, GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return nil, 1, 0, nil, nil }})
			getBody(t, s, "/")
			// The nav's serve status is observed on every live refresh.
			observe := func() string {
				t.Helper()
				head := gittest.HeadSHA(t, root)
				body := getBody(t, s, "/serve?live=1")
				if gittest.HeadSHA(t, root) != head {
					t.Fatal("observation wrote")
				}
				return htmlSection(t, body, `<div id="nav-status" data-live>`, "</div>")
			}
			if err := project.SetMode(root, "alpha", project.ModePaused); err != nil {
				t.Fatal(err)
			}
			if got := observe(); !strings.Contains(got, "1 paused · 1 unpushed") {
				t.Fatal(got)
			}
			if err := project.SetMode(root, "alpha", project.ModeAuto); err != nil {
				t.Fatal(err)
			}
			if got := observe(); strings.Contains(got, "paused") || !strings.Contains(got, "2 unpushed") {
				t.Fatal(got)
			}
			now := time.Now()
			s.activity.recordPushFail(now.Add(-12*time.Minute), fmt.Errorf("refused"), now.Add(time.Minute))
			if got := observe(); !strings.Contains(got, "Push failing 12m · 2 unpushed") {
				t.Fatal(got)
			}
			// A manual sync empties the queue before activity has recorded recovery.
			gittest.Run(t, root, "push", "origin", "main")
			if got := observe(); strings.Contains(strings.ToLower(got), "push") {
				t.Fatal(got)
			}
			s.activity.recordPush(now, 2)
			if got := observe(); strings.Contains(strings.ToLower(got), "push") {
				t.Fatal(got)
			}
		})
	}
}

// Neither setting carries a clock: in every state the serve page and the nav
// status on another page show no duration or deadline, and each reads back
// what was last committed.
func TestOverridesRenderWithoutDeadline(t *testing.T) {
	root := gittest.InitSeeded(t)
	t.Setenv("MOE_FORCE_AGENT", "")
	s := newTestServer(t, Options{Root: root, GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return nil, 0, 0, nil, nil }})
	clockless := func(label, body string) {
		t.Helper()
		for _, bad := range []string{"24 hours", "24h", "Until", "until"} {
			if strings.Contains(body, bad) {
				i := strings.Index(body, bad)
				t.Fatalf("%s: %q at %q", label, bad, body[max(0, i-80):min(len(body), i+80)])
			}
		}
	}
	navStatus := func() string {
		t.Helper()
		return htmlSection(t, getBody(t, s, "/"), `<div id="nav-status" data-live>`, "</div>")
	}
	settings := func() (string, string, string) {
		t.Helper()
		body := getBody(t, s, "/serve")
		clockless("/serve", body)
		return body,
			htmlSection(t, body, `<div class="setting" id="serve-pause">`, "\n</div>"),
			htmlSection(t, body, `<div class="setting" id="agent-default">`, "\n</div>")
	}
	revision := 0
	post := func(path, form string) {
		t.Helper()
		if r := postForm(t, s, path, fmt.Sprintf("%s&revision=%d", form, revision)); r.Code != http.StatusSeeOther {
			t.Fatalf("%s %s: %d %s", path, form, r.Code, r.Body.String())
		}
		revision++
	}

	// Sweeps on, stylesheet agent.
	_, sweeps, agentSeg := settings()
	if !strings.Contains(sweeps, `aria-checked="true"`) || !strings.Contains(sweeps, "Serve starts a sweep when a project has new work.") || !strings.Contains(sweeps, `title="Stop starting new sweeps."`) {
		t.Fatalf("on: %s", sweeps)
	}
	if !strings.Contains(agentSeg, `aria-pressed="true" title="Use each stage&#39;s model stylesheet.">Stylesheet<`) || strings.Contains(agentSeg, `class="setting-help"`) {
		t.Fatalf("stylesheet: %s", agentSeg)
	}
	if nav := navStatus(); strings.Contains(nav, "Sweeps paused") || strings.Contains(nav, " default") {
		t.Fatalf("clear nav: %s", nav)
	}

	// Paused: the switch turns off and stays off.
	post("/serve/pause", "")
	_, sweeps, _ = settings()
	if !strings.Contains(sweeps, `aria-checked="false"`) || !strings.Contains(sweeps, "Paused. A sweep that had already started still finishes.") || !strings.Contains(sweeps, `title="Start sweeping again."`) {
		t.Fatalf("paused: %s", sweeps)
	}

	// Codex: selected, with an empty help line.
	post("/agent", "agent=codex")
	_, sweeps, agentSeg = settings()
	if !strings.Contains(agentSeg, `aria-pressed="true" title="Use Codex for every stage.">Codex<`) || strings.Contains(agentSeg, `class="setting-help"`) {
		t.Fatalf("codex: %s", agentSeg)
	}
	if !strings.Contains(sweeps, `aria-checked="false"`) {
		t.Fatalf("agent change released the pause: %s", sweeps)
	}
	nav := navStatus()
	clockless("nav", nav)
	if !strings.Contains(nav, "Sweeps paused") || !strings.Contains(nav, "Codex default") {
		t.Fatalf("set nav: %s", nav)
	}

	// Back to on and stylesheet; the nav lines go.
	post("/serve/unpause", "")
	post("/agent", "agent=reset")
	if nav := navStatus(); strings.Contains(nav, "Sweeps paused") || strings.Contains(nav, " default") {
		t.Fatalf("cleared nav: %s", nav)
	}
	_, sweeps, agentSeg = settings()
	if !strings.Contains(sweeps, `aria-checked="true"`) || !strings.Contains(agentSeg, `aria-pressed="true" title="Use each stage&#39;s model stylesheet.">Stylesheet<`) {
		t.Fatalf("cleared: %s %s", sweeps, agentSeg)
	}
}
