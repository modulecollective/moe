package cli

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/stylesheet"
)

func TestProjectStylesheetStageAdmissions(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("MOE_FORCE_AGENT", "")
	t.Setenv("MOE_SERVE_AGENT", "1")
	for _, id := range []string{"tele", "sibling"} {
		seedSdlcOneShotProject(t, root, id)
	}
	for _, tc := range []struct{ project, id, workflow, binding, doc string }{
		{"tele", "design", "sdlc", "", "design"},
		{"tele", "bound", "sdlc", "claude", "design"},
		{"tele", "ride", "sdlc", "", "design"},
		{"tele", "aim", "intent", "", "intent"},
		{"sibling", "design", "sdlc", "", "design"},
	} {
		if _, err := run.New(root, tc.project, run.Options{ID: tc.id, Workflow: tc.workflow, Agent: tc.binding, SeedDocs: map[string]string{tc.doc: "# Seed\n"}}); err != nil {
			t.Fatal(err)
		}
	}

	fakes := make(map[string]*fakeAgent)
	for _, name := range []string{"claude", "codex"} {
		original, err := agent.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		fake := &fakeAgent{}
		fakes[name] = fake
		agent.Unregister(name)
		agent.Register(name, fake)
		t.Cleanup(func() {
			agent.Unregister(name)
			agent.Register(name, original)
		})
	}
	turn := func(key, stage, backend, model, gate string, args ...string) {
		t.Helper()
		projectID, runID, _ := strings.Cut(key, "/")
		before := make(map[string]int)
		for name, fake := range fakes {
			fake.canvasRel = run.ContentPath(projectID, runID, stage)
			fake.canvasSuffix = gate
			before[name] = len(fake.execCalls)
		}
		var out bytes.Buffer
		if code := Run(append([]string{"--no-cooldown"}, args...), &out, &out); code != 0 {
			t.Fatalf("moe %v: exit %d\n%s", args, code, &out)
		}
		for name, fake := range fakes {
			calls := fake.execCalls[before[name]:]
			if name == backend {
				if len(calls) != 1 || calls[0].model != model {
					t.Fatalf("moe %v: %s dispatches %+v, want %s", args, name, calls, model)
				}
			} else if len(calls) != 0 {
				t.Fatalf("moe %v: unexpected %s dispatches %+v", args, name, calls)
			}
		}
		t.Logf("moe %s dispatched %s/%s", strings.Join(args, " "), backend, model)
	}

	const rootPolicy = "* { agent: claude; model-claude: shared-c; model-codex: shared-x; }\n" +
		"sdlc.design { model-claude: design-c; model-codex: design-x; }\n" +
		"conversation.turn { model-claude: reply-c; }\n"
	projectPath := filepath.Join(project.Dir("tele"), stylesheet.FileName)
	gittest.WriteAndCommit(t, root, stylesheet.FileName, rootPolicy, "shared policy")
	gittest.WriteAndCommit(t, root, projectPath, "* { agent: codex; model-codex: local-x; }\n", "tele policy")

	const ready = "\n## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n"
	const blocked = "\n## Gate\n\n```json\n{\"status\":\"blocked\"}\n```\n"
	design := func(key, backend, model string) {
		t.Helper()
		turn(key, "design", backend, model, ready, "sdlc", "design", "--once", key)
	}
	design("tele/design", "codex", "design-x")
	design("sibling/design", "claude", "design-c")
	design("tele/bound", "claude", "design-c")
	if md := loadRun(t, root, "tele", "bound"); md.Agent != "claude" {
		t.Fatalf("saved binding = %q, want claude", md.Agent)
	}
	turn("tele/aim", "intent", "codex", "local-x", "", "intent", "edit", "--chat", "tele/aim")
	gittest.WriteAndCommit(t, root, docket.FileName, "- tele/ride\n", "docket the ride")
	turn("tele/ride", "design", "codex", "design-x", blocked, "docket", "ride")

	server, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	setDefault := func(value string, revision int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/agent", strings.NewReader(fmt.Sprintf("agent=%s&revision=%d", value, revision)))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/serve" {
			t.Fatalf("POST /agent %s: %d %s", value, w.Code, w.Body.String())
		}
		t.Logf("POST /agent %s at revision %d: %d", value, revision, w.Code)
	}
	setDefault("claude", 0)
	design("tele/design", "claude", "design-c")
	setDefault("reset", 1)
	design("tele/design", "codex", "design-x")
	if md := loadRun(t, root, "tele", "design"); md.Agent != "" {
		t.Fatalf("default persisted as binding %q", md.Agent)
	}

	refuse := func(key, path, diagnostic string) {
		t.Helper()
		before := len(fakes["claude"].execCalls) + len(fakes["codex"].execCalls)
		var out bytes.Buffer
		code := Run([]string{"--no-cooldown", "sdlc", "design", "--once", key}, &out, &out)
		if code != 1 || !strings.Contains(out.String(), filepath.Join(root, path)+": "+diagnostic) {
			t.Fatalf("moe sdlc design --once %s: exit %d, output %s; want %s: %s", key, code, &out, path, diagnostic)
		}
		if len(fakes["claude"].execCalls)+len(fakes["codex"].execCalls) != before {
			t.Fatalf("moe sdlc design --once %s dispatched despite invalid policy", key)
		}
		t.Logf("moe sdlc design --once %s refused before dispatch: %s: %s", key, path, diagnostic)
	}

	for _, tc := range []struct{ body, diagnostic string }{
		{"\n* { agent: codex;\n", "line 2: block"},
		{"* {\n  agent: unknown; agent: codex;\n}\n", "line 2: unknown agent \"unknown\""},
		{"* { agent: unknown; }\nsdlc.design { agent: codex; }\n", "line 1: unknown agent \"unknown\""},
		{"\nconversation.turn { agent: codex; }\n", "line 2: conversation.turn is only allowed in the root model-stylesheet.css"},
	} {
		gittest.WriteAndCommit(t, root, projectPath, tc.body, "invalid project policy")
		refuse("tele/design", projectPath, tc.diagnostic)
		design("sibling/design", "claude", "design-c")
		if name, model, err := conversationSelection(root); err != nil || name != "claude" || model != "reply-c" {
			t.Fatalf("shared conversation: %s/%s, %v", name, model, err)
		}
	}

	gittest.WriteAndCommit(t, root, projectPath, "* { agent: codex; }\n", "restore valid project policy")
	gittest.WriteAndCommit(t, root, stylesheet.FileName, "\n* { agent: unknown; }\n", "invalid root policy")
	refuse("tele/design", stylesheet.FileName, "line 2: unknown agent \"unknown\"")
	refuse("sibling/design", stylesheet.FileName, "line 2: unknown agent \"unknown\"")
	if _, _, err := conversationSelection(root); err == nil || !strings.Contains(err.Error(), filepath.Join(root, stylesheet.FileName)+": line 2:") {
		t.Fatalf("shared conversation accepted invalid root: %v", err)
	}

	gittest.WriteAndCommit(t, root, stylesheet.FileName, rootPolicy, "restore shared policy")
	design("tele/design", "codex", "design-x")
	gittest.Run(t, root, "rm", "--", projectPath)
	gittest.Run(t, root, "commit", "-m", "remove tele policy")
	design("tele/design", "claude", "design-c")
}
