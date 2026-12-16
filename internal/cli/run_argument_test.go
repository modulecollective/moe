package cli

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/runsock"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// seedSecondRuns opens runs beside the fixture's tele/work, then
// registers each project the way the fixture registers tele.
func seedSecondRuns(t *testing.T, root string, runs ...[3]string) {
	t.Helper()
	projects := map[string]bool{}
	for _, r := range runs {
		trailerstest.SeedRun(t, root, r[0], r[1], r[2], run.StatusInProgress)
		projects[r[0]] = true
	}
	for id := range projects {
		body := contextRequest(t, project.Metadata{ID: id, Remote: "fixture.invalid/" + id, Submodule: project.SubmoduleDir(id), DefaultBranch: "main"})
		gittest.WriteAndCommit(t, root, filepath.Join(project.Dir(id), "project.json"), string(body), "Register fixture project "+id)
	}
}

// publicArguments is a request in the tool grammar: its project and run
// or slug fields become one `run` address. The coordinator takes this
// form; Apply and Recover take the request itself.
func publicArguments(t *testing.T, request any) json.RawMessage {
	t.Helper()
	var args map[string]any
	if err := json.Unmarshal(contextRequest(t, request), &args); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"run", "slug"} {
		if name, ok := args[field].(string); ok {
			delete(args, field)
			args["run"] = args["project"].(string) + "/" + name
			delete(args, "project")
		}
	}
	return contextRequest(t, args)
}

// requiredRunTools is the design's table: every tool that selects or
// names one run, and so requires `run` as `<project>/<run>`.
var requiredRunTools = []string{
	"open_run", "intent_new", "start_run",
	"note_run", "send_comments", "docket_add", "docket_rm", "run_move", "run_advance", "session_gc",
	"control_show", "control_pause", "control_handoff", "control_finish", "control_resume", "control_hold_merge", "control_release_merge",
	"sdlc_edit", "sdlc_design", "sdlc_build", "sdlc_review", "sdlc_push", "sdlc_close", "sdlc_reopen", "sdlc_cat", "sdlc_log",
	"intent_edit", "intent_close", "intent_reopen", "intent_runs", "intent_cat", "intent_log", "chat_cat", "chat_log", "chat_close",
	"run_diagnose", "read_review",
}

func TestRunArgumentCatalogContract(t *testing.T) {
	if len(requiredRunTools) != 37 {
		t.Fatalf("table lists %d tools", len(requiredRunTools))
	}
	catalog := mustCommandCatalog(conversationContextFixture(t))
	if err := catalog.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, name := range requiredRunTools {
		testTool(catalog, name)
	}
	for _, tool := range catalog {
		d := tool.Definition
		props, required := d.InputSchema.Properties, d.InputSchema.Required
		property, hasRun := props["run"]
		switch {
		case slices.Contains(requiredRunTools, d.Name):
			if !slices.Contains(required, "run") || property.Type != "string" || !strings.Contains(property.Description, "<project>/<run>") {
				t.Errorf("%s: run not required as <project>/<run>: %+v %v", d.Name, property, required)
			}
			for _, split := range []string{"project", "slug", "target"} {
				if _, found := props[split]; found {
					t.Errorf("%s still takes %s", d.Name, split)
				}
			}
		case d.Name == "read_journal", d.Name == "session_list":
			if !hasRun || slices.Contains(required, "run") || !strings.Contains(property.Description, "<project>/<run>") {
				t.Errorf("%s: run is not an optional exact filter: %+v %v", d.Name, property, required)
			}
		case hasRun:
			t.Errorf("%s takes run outside the table", d.Name)
		}
		if d.InputSchema.AdditionalProperties {
			t.Errorf("%s schema is open", d.Name)
		}
		if tool.Apply != nil && (!slices.Contains(required, "action_id") || !slices.Contains(required, "message_id")) {
			t.Errorf("%s lost its mutation authority fields", d.Name)
		}
	}
	if before := testTool(catalog, "docket_add").Definition.InputSchema.Properties["before"]; !strings.Contains(before.Description, "<project>/<run>") {
		t.Errorf("docket_add before is not described as a run address: %+v", before)
	}
	if _, found := testTool(catalog, "session_list").Definition.InputSchema.Properties["target"]; found {
		t.Error("session_list still takes target")
	}
	// Project, chore, knowledge and lore addresses, and project filters,
	// keep their schemas.
	for name, want := range map[string][]string{
		"read_journal":   {"before", "limit", "project", "run"},
		"run_move":       {"action_id", "destination", "message_id", "run"},
		"run_list":       {"all", "backlog", "project", "workflow"},
		"read_state":     {"limit", "offset", "project"},
		"input_list":     {"project"},
		"usage":          {"project", "since"},
		"context_use":    {"project", "since", "view"},
		"chore_check":    {"chore", "project"},
		"chore_open":     {"action_id", "chore", "message_id", "now", "project"},
		"knowledge_read": {"project", "slug"},
		"knowledge_add":  {"action_id", "body", "index", "index_revision", "message_id", "project", "slug"},
		"knowledge_edit": {"action_id", "body", "index", "index_revision", "message_id", "project", "revision", "slug"},
		"lore_read":      {"slug"},
		"project_ship":   {"project"},
		"read_context":   {"area", "limit", "offset", "path", "project"},
	} {
		if got := slices.Sorted(maps.Keys(testTool(catalog, name).Definition.InputSchema.Properties)); !slices.Equal(got, want) {
			t.Errorf("%s properties = %v, want %v", name, got, want)
		}
	}

	// A registration through a shared factory inherits the contract under
	// whatever name it is given.
	for _, tool := range []conversation.Tool{
		sharedRunInput("any_probe_name", "Probe.")(""),
		singleStageOperation("design")(""),
		canvasReadOperation("sdlc", "")(""),
	} {
		props := tool.Definition.InputSchema.Properties
		if _, found := props["project"]; found || !slices.Contains(tool.Definition.InputSchema.Required, "run") || props["run"].Description != runAddressDescription {
			t.Errorf("factory registration %q missed the run contract: %+v", tool.Definition.Name, tool.Definition.InputSchema)
		}
	}
}

func TestRunArgumentRejectsEveryOtherShape(t *testing.T) {
	root := conversationContextFixture(t)
	catalog := mustCommandCatalog(root)
	note := testTool(catalog, "note_run")
	diagnose := testTool(catalog, "run_diagnose")
	open := testTool(catalog, "open_run")
	bad := []string{
		`{"project":"tele","run":"work","text":"x"}`,
		`{"run":"tele/work","project":"tele","text":"x"}`,
		`{"run":"tele/work","project":"elsewhere","text":"x"}`,
		`{"text":"x"}`,
		`{"run":"","text":"x"}`,
		`{"run":null,"text":"x"}`,
		`{"run":5,"text":"x"}`,
		`{"run":" tele/work","text":"x"}`,
		`{"run":"tele/work ","text":"x"}`,
		`{"run":"tele / work","text":"x"}`,
		`{"run":"work","text":"x"}`,
		`{"run":"tele/work/x","text":"x"}`,
		`{"run":"/work","text":"x"}`,
		`{"run":"tele/","text":"x"}`,
		`{"run":"tele/@latest","text":"x"}`,
		`{"run":"tele/Work","text":"x"}`,
		`{"run":"tele/../work","text":"x"}`,
	}
	for _, raw := range bad {
		if ref, operation, err := note.Target(json.RawMessage(raw)); err == nil {
			t.Errorf("note_run admitted %s as %q %s", raw, ref, operation)
		} else if !strings.Contains(err.Error(), "<project>/<run>") && !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("note_run %s: unhelpful error %v", raw, err)
		}
		read := strings.Replace(raw, `,"text":"x"`, "", 1)
		read = strings.Replace(read, `{"text":"x"}`, `{}`, 1)
		if _, err := diagnose.Read(t.Context(), conversation.ReadScope{}, json.RawMessage(read)); err == nil {
			t.Errorf("run_diagnose admitted %s", read)
		}
	}
	for _, raw := range []string{
		`{"project":"tele","slug":"fresh","brief":"b"}`,
		`{"run":"tele/fresh","slug":"fresh","brief":"b"}`,
		`{"run":"tele/fresh","project":"tele","brief":"b"}`,
		`{"run":"tele/@latest","brief":"b"}`,
	} {
		if _, _, err := open.Target(json.RawMessage(raw)); err == nil {
			t.Errorf("open_run admitted %s", raw)
		}
	}
	if _, err := diagnose.Read(t.Context(), conversation.ReadScope{}, json.RawMessage(`{"run":"tele/work"}`)); err != nil {
		t.Fatal(err)
	}
	ref, operation, err := note.Target(json.RawMessage(`{"run":"tele/work","text":"x","at":"design:1"}`))
	if err != nil || ref != "tele/work" || string(operation) != `{"at":"design:1","project":"tele","run":"work","text":"x"}` {
		t.Fatalf("note_run conversion: %q %s %v", ref, operation, err)
	}
	ref, operation, err = open.Target(json.RawMessage(`{"run":"tele/fresh","brief":"b"}`))
	if err != nil || ref != "tele/fresh" || string(operation) != `{"brief":"b","project":"tele","slug":"fresh"}` {
		t.Fatalf("open_run conversion: %q %s %v", ref, operation, err)
	}
	docket := testTool(catalog, "docket_add")
	for _, before := range []string{`""`, `"work"`, `"tele/@latest"`, `7`} {
		if _, _, err := docket.Target(json.RawMessage(`{"run":"tele/work","before":` + before + `}`)); err == nil {
			t.Errorf("docket_add admitted before %s", before)
		}
	}
	if ref, operation, err := docket.Target(json.RawMessage(`{"run":"tele/work","before":"beta/other"}`)); err != nil || ref != "tele/work" || string(operation) != `{"before":"beta/other","project":"tele","run":"work"}` {
		t.Fatalf("docket_add cross-project before: %q %s %v", ref, operation, err)
	}
	for _, raw := range []string{`{"run":"","limit":5}`, `{"project":"tele","run":"tele/work","limit":5}`, `{"run":"tele","limit":5}`} {
		if _, err := testCatalogRead(root, "read_journal")(t.Context(), json.RawMessage(raw)); err == nil {
			t.Errorf("read_journal admitted %s", raw)
		}
	}
	for _, raw := range []string{`{"run":""}`, `{"target":"tele/work"}`, `{"run":"tele/@latest"}`} {
		if _, err := testCatalogRead(root, "session_list")(t.Context(), json.RawMessage(raw)); err == nil {
			t.Errorf("session_list admitted %s", raw)
		}
	}
}

func TestRunArgumentJournalScopesAndSessionFilter(t *testing.T) {
	root := conversationContextFixture(t)
	seedSecondRuns(t, root, [3]string{"beta", "work", "sdlc"}, [3]string{"tele", "other", "sdlc"})
	read := testCatalogRead(root, "read_journal")
	page := func(raw string) conversationJournalPage {
		t.Helper()
		got, err := read(t.Context(), json.RawMessage(raw))
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		return got.(conversationJournalPage)
	}
	all, tele, exact := page(`{"limit":20}`), page(`{"project":"tele","limit":20}`), page(`{"run":"tele/work","limit":20}`)
	if !(len(exact.Entries) > 0 && len(exact.Entries) < len(tele.Entries) && len(tele.Entries) < len(all.Entries)) {
		t.Fatalf("scopes did not narrow: all %d, project %d, run %d", len(all.Entries), len(tele.Entries), len(exact.Entries))
	}
	for _, e := range exact.Entries {
		// Both trailers match, and the body is the commit's own.
		if !strings.Contains(e.Body, "MoE-Project: tele") || !strings.Contains(e.Body, "MoE-Run: work") {
			t.Fatalf("exact run scope admitted %q", e.Body)
		}
	}
	first := page(`{"run":"tele/work","limit":1}`)
	if first.Before == "" || len(first.Entries) != 1 {
		t.Fatalf("no cursor: %+v", first)
	}
	next := page(`{"run":"tele/work","limit":1,"before":"` + first.Before + `"}`)
	if len(exact.Entries) > 1 && (len(next.Entries) != 1 || next.Entries[0].Commit != exact.Entries[1].Commit) {
		t.Fatalf("cursor page: %+v want %s", next, exact.Entries[1].Commit)
	}

	sessions := testCatalogRead(root, "session_list")
	for _, raw := range []string{`{}`, `{"run":"tele/work"}`, `{"run":"beta/work"}`} {
		if _, err := sessions(t.Context(), json.RawMessage(raw)); err != nil {
			t.Fatalf("session_list %s: %v", raw, err)
		}
	}
}

func TestRunArgumentRepliesQualifyKnownRuns(t *testing.T) {
	root := conversationContextFixture(t)
	if _, err := input.Add(root, "tele", "work", "Keep the API."); err != nil {
		t.Fatal(err)
	}
	if _, err := runopen.Open(root, "tele", run.Options{ID: "goal", Workflow: "intent"}); err != nil {
		t.Fatal(err)
	}
	md := mustLoad(t, root, "tele", "work")
	md.Intent = "tele/goal"
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	reply := func(name, raw string) string {
		t.Helper()
		scope := conversation.ReadScope{Status: func() conversation.CoordinatorStatus { return conversation.CoordinatorStatus{} }}
		got, err := testTool(mustCommandCatalog(root), name).Read(t.Context(), scope, json.RawMessage(raw))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		body, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	for name, raw := range map[string]string{
		"run_list":     `{}`,
		"read_state":   `{"offset":0,"limit":100}`,
		"input_list":   `{"project":"tele"}`,
		"read_review":  `{"run":"tele/work"}`,
		"run_diagnose": `{"run":"tele/work"}`,
		"control_show": `{"run":"tele/work"}`,
		"intent_runs":  `{"run":"tele/goal"}`,
	} {
		body := reply(name, raw)
		if !strings.Contains(body, `"run":"tele/work"`) {
			t.Errorf("%s does not name tele/work: %s", name, body)
		}
		for _, split := range []string{`"Project":"tele"`, `"Run":"work"`, `"project":"tele"`, `"run":"work"`, `"id":"work"`, `"ID":"work"`} {
			if strings.Contains(body, split) {
				t.Errorf("%s still reports %s: %s", name, split, body)
			}
		}
	}
	diagnosis := reply("run_diagnose", `{"run":"tele/work"}`)
	if !strings.Contains(diagnosis, `"metadata":{`) || !strings.Contains(diagnosis, `"workflow":"sdlc"`) {
		t.Errorf("diagnosis lost the run record: %s", diagnosis)
	}
	// The CLI keeps its own record.
	var out, errb strings.Builder
	t.Setenv("MOE_HOME", root)
	if code := Run([]string{"run", "review", "--project", "tele", "--run", "work"}, &out, &errb); code != 0 ||
		!strings.Contains(out.String(), `"project": "tele"`) || !strings.Contains(out.String(), `"run": "work"`) {
		t.Fatalf("moe run review output changed: %d %s %s", code, out.String(), errb.String())
	}
}

func TestRunArgumentViews(t *testing.T) {
	marshal := func(v any) string {
		t.Helper()
		body, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	runRow := marshal(boardRow(dash.Row{Project: "tele", Run: "work", Workflow: "sdlc", Bucket: dash.BucketActiveRuns}))
	choreRow := marshal(boardRow(dash.Row{Project: "tele", Run: "tidy", Bucket: dash.BucketChores}))
	if !strings.Contains(runRow, `"run":"tele/work"`) || strings.Contains(runRow, `"Project"`) || strings.Contains(runRow, `"Run"`) {
		t.Errorf("run row: %s", runRow)
	}
	if !strings.Contains(choreRow, `"project":"tele"`) || !strings.Contains(choreRow, `"chore":"tidy"`) || strings.Contains(choreRow, `"run"`) || strings.Contains(choreRow, `"Run"`) {
		t.Errorf("chore row: %s", choreRow)
	}
	md := marshal(metadataView(&run.Metadata{ID: "work-2", Project: "tele", Workflow: "sdlc", ReopenOf: "work", Intent: "tele/goal"}))
	for _, want := range []string{`"run":"tele/work-2"`, `"reopen_of":"tele/work"`, `"intent":"tele/goal"`} {
		if !strings.Contains(md, want) {
			t.Errorf("metadata %s missing %s", md, want)
		}
	}
	if strings.Contains(md, `"id"`) || strings.Contains(md, `"project"`) {
		t.Errorf("metadata keeps split identity: %s", md)
	}
	states := marshal(choreStates([]chore.State{{Definition: chore.Definition{Project: "tele", Name: "tidy"}, OpenRun: "tidy-2026-12-16"}}))
	if !strings.Contains(states, `"OpenRun":"tele/tidy-2026-12-16"`) {
		t.Errorf("chore state: %s", states)
	}
	launch := conversation.Launch{ID: "l1", Origin: actionorigin.Origin{Conversation: "c1", Action: "a1"}, Target: "tele/fresh-2026-12-16", Scope: "design",
		Action: conversation.Action{Kind: "start_run", Target: "tele/fresh", Arguments: json.RawMessage(`{"project":"tele","slug":"fresh","source":"new","scope":"design"}`)}}
	d := marshal(diagnosisOf(runDiagnosis{
		Run:      &run.Metadata{ID: "work", Project: "tele", Workflow: "sdlc"},
		Live:     &runsock.Status{Identity: runsock.Identity{Root: "/r", Project: "tele", Run: "work"}},
		Quota:    []run.QuotaRetry{{Project: "tele", Targets: []run.QuotaTarget{{Project: "tele", Run: "work", Stage: "build"}}}},
		Launches: []conversation.Launch{launch},
	}))
	for _, want := range []string{`"run":"tele/work"`, `"identity":{"root":"/r","run":"tele/work"}`, `"targets":[{"stage":"build"`, `"requested":"tele/fresh"`, `"target":"tele/fresh-2026-12-16"`, `"origin":{"Conversation":"c1","Turn":"","Action":"a1","Message":""}`} {
		if !strings.Contains(d, want) {
			t.Errorf("diagnosis %s missing %s", d, want)
		}
	}
	if strings.Contains(d, `"slug"`) || strings.Contains(d, `"arguments"`) || strings.Count(d, `"run":"tele/work"`) != 3 {
		t.Errorf("diagnosis exposes split identity: %s", d)
	}
}

// TestRunArgumentCrossProjectRoundTrip copies a run address out of a
// read into a note, with the same slug open in two projects.
func TestRunArgumentCrossProjectRoundTrip(t *testing.T) {
	root := conversationContextFixture(t)
	seedSecondRuns(t, root, [3]string{"beta", "work", "sdlc"})
	client, generation, message := openRegisteredToolTurn(t, root, "Note on beta/work: keep the API.")
	var rows []map[string]any
	if err := client.Call(t.Context(), "read_tool", conversation.ReadToolRequest{Generation: generation, Name: "run_list", Arguments: json.RawMessage(`{}`)}, &rows); err != nil {
		t.Fatal(err)
	}
	var addresses []string
	for _, row := range rows {
		addresses = append(addresses, row["run"].(string))
	}
	if !slices.Contains(addresses, "beta/work") || !slices.Contains(addresses, "tele/work") {
		t.Fatalf("run_list rows: %v", addresses)
	}
	var diagnosis map[string]any
	if err := client.Call(t.Context(), "read_tool", conversation.ReadToolRequest{Generation: generation, Name: "run_diagnose", Arguments: json.RawMessage(`{"run":"beta/work"}`)}, &diagnosis); err != nil || diagnosis["run"] != "beta/work" {
		t.Fatalf("diagnose beta/work: %v %v", diagnosis["run"], err)
	}
	act := func(id, args string) (conversation.ActionResult, error) {
		var result conversation.ActionResult
		err := client.Call(t.Context(), "action", conversation.ActionRequest{Generation: generation, Action: conversation.Action{
			ID: id, MessageID: message, Kind: "note_run", Target: "beta/work", Arguments: json.RawMessage(args)}}, &result)
		return result, err
	}
	// Invalid calls leave no intent: the same action ID then lands once.
	for _, args := range []string{`{"project":"beta","run":"work","text":"Keep the API."}`, `{"run":"work","text":"Keep the API."}`, `{"run":"beta/work","project":"beta","text":"Keep the API."}`} {
		if result, err := act("note", args); err == nil {
			t.Fatalf("admitted %s: %+v", args, result)
		}
	}
	first, err := act("note", `{"run":"beta/work","text":"Keep the API."}`)
	if err != nil || first.State != "pending delivery" || !strings.HasPrefix(first.Reference, "beta/work#") {
		t.Fatalf("note: %+v %v", first, err)
	}
	if again, err := act("note", `{"run":"beta/work","text":"Keep the API."}`); err != nil || again != first {
		t.Fatalf("retry: %+v %v", again, err)
	}
	for _, args := range []string{`{"run":"beta/work","text":"Changed."}`, `{"run":"beta/work","text":"Keep the API.","at":"design:1"}`} {
		if result, err := act("note", args); err == nil {
			t.Fatalf("changed arguments under one action ID: %s %+v", args, result)
		}
	}
	var result conversation.ActionResult
	err = client.Call(t.Context(), "action", conversation.ActionRequest{Generation: generation, Action: conversation.Action{
		ID: "note", MessageID: message, Kind: "note_run", Target: "tele/work", Arguments: json.RawMessage(`{"run":"tele/work","text":"Keep the API."}`)}}, &result)
	if err == nil {
		t.Fatalf("changed target under one action ID: %+v", result)
	}
	err = client.Call(t.Context(), "action", conversation.ActionRequest{Generation: generation, Action: conversation.Action{
		ID: "mismatch", MessageID: message, Kind: "note_run", Target: "tele/work", Arguments: json.RawMessage(`{"run":"beta/work","text":"Keep the API."}`)}}, &result)
	if err == nil {
		t.Fatalf("target that disagrees with run admitted: %+v", result)
	}
	beta, err := input.Load(root, "beta", "work")
	if err != nil || len(beta.Notes) != 1 || beta.Notes[0].Text != "Keep the API." {
		t.Fatalf("beta/work notes: %+v %v", beta, err)
	}
	tele, err := input.Load(root, "tele", "work")
	if err != nil || len(tele.Notes) != 0 {
		t.Fatalf("tele/work changed: %+v %v", tele, err)
	}
}

// TestRunArgumentLaunchStoresOperationArguments drives stage and close
// launches with the public address to their stored records, which keep
// the operation fields every earlier launch record has.
func TestRunArgumentLaunchStoresOperationArguments(t *testing.T) {
	root := conversationContextFixture(t)
	seedSecondRuns(t, root, [3]string{"beta", "work", "sdlc"}, [3]string{"beta", "talk", "chat"})
	client, generation, message := openRegisteredToolTurn(t, root, "Design beta/work and close beta/talk.")
	for _, call := range []struct{ id, kind, target string }{
		{"design", "sdlc_design", "beta/work"},
		{"close", "chat_close", "beta/talk"},
	} {
		var result conversation.ActionResult
		err := client.Call(t.Context(), "action", conversation.ActionRequest{Generation: generation, Action: conversation.Action{
			ID: call.id, MessageID: message, Kind: call.kind, Target: call.target, Arguments: json.RawMessage(`{"run":"` + call.target + `"}`)}}, &result)
		if err != nil || result.Reference != call.target {
			t.Fatalf("%s: %+v %v", call.kind, result, err)
		}
	}
	files, err := filepath.Glob(filepath.Join(root, "conversation", "launches", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	store := &conversation.Store{Root: root}
	found := map[string]string{}
	for _, file := range files {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var l conversation.Launch
		if err := json.Unmarshal(body, &l); err != nil {
			t.Fatal(err)
		}
		// Reading validates the record the way startup does.
		if _, err := store.ReadLaunch(l.ID); err != nil {
			t.Fatalf("stored launch %s: %v", l.ID, err)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, l.Action.Arguments); err != nil {
			t.Fatal(err)
		}
		found[l.Action.Kind] = l.Target + " " + compact.String()
	}
	want := map[string]string{
		"sdlc_design": `beta/work {"project":"beta","run":"work"}`,
		"chat_close":  `beta/talk {"project":"beta","run":"talk"}`,
	}
	if !maps.Equal(found, want) {
		t.Fatalf("stored launches %v, want %v", found, want)
	}
}
