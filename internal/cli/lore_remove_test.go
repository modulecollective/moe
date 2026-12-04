package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
)

const retiredLorePath = "lore/retired.md"
const retiredLore = "---\ntitle: Retired lore title\napplies-when: checking lore retirement\ndiscovered-in: tele/runs/original\n---\n\n# Retired lore title\n\nShared marker for the retired entry.\r\n"
const retainedLore = "---\ntitle: Retained lore title\napplies-when: checking lore retirement\n---\n\n# Retained lore title\n\nShared marker for the retained entry.\n"

func loreRemovalFixture(t *testing.T) string {
	t.Helper()
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	gittest.WriteAndCommit(t, root, retiredLorePath, retiredLore, "Seed target lore")
	gittest.WriteAndCommit(t, root, "lore/retained.md", retainedLore, "Seed surviving lore")
	return root
}

func runLoreCommand(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := Run(append([]string{"lore"}, args...), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func requireLoreCLI(t *testing.T, args ...string) string {
	t.Helper()
	code, out, err := runLoreCommand(args...)
	if code != 0 {
		t.Fatalf("lore %q: exit %d, stdout %q, stderr %q", args, code, out, err)
	}
	return out
}

func decodeLoreReply[T any](t *testing.T, raw string) T {
	t.Helper()
	var value T
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	return value
}

func requireLoreDeletion(t *testing.T, root, commit string) {
	t.Helper()
	if got := gittest.Output(t, root, "diff-tree", "--no-commit-id", "--name-status", "-r", commit); got != "D\t"+retiredLorePath {
		t.Fatalf("removal commit touched unexpected paths: %q", got)
	}
	assertGitFile(t, root, commit+"^:"+retiredLorePath, retiredLore)
	assertGitFile(t, root, commit+":lore/retained.md", retainedLore)
}

func TestLoreRemoveCLIUpdatesReferenceReadersAndStagePrompt(t *testing.T) {
	root := loreRemovalFixture(t)
	server, err := serve.New(serve.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response
	}
	checkCatalogs := func(want []string) {
		t.Helper()
		hasRetired := slices.Contains(want, "retired")
		for _, args := range [][]string{{"list"}, {"search", "Shared marker"}} {
			list := decodeLoreReply[referenceList](t, requireLoreCLI(t, args...))
			var slugs []string
			for _, entry := range list.Entries {
				slugs = append(slugs, entry.Slug)
			}
			if !slices.Equal(slugs, want) {
				t.Fatalf("lore %q: slugs %v, want %v", args, slugs, want)
			}
			t.Logf("lore %q returned %v", args, slugs)
		}
		md := &run.Metadata{Project: "tele", ID: "work", Workflow: "sdlc"}
		prompt, _, err := buildSystemPrompt(root, md, "design", "", false, "codex")
		if err != nil {
			t.Fatal(err)
		}
		_, catalog, ok := strings.Cut(prompt, "## Lore (cross-project)\n")
		catalog, _, _ = strings.Cut(catalog, "\n## ")
		if !ok || !strings.Contains(catalog, "Retained lore title — retained.md") ||
			strings.Contains(catalog, "Retired lore title — retired.md") != hasRetired {
			t.Fatalf("stage prompt lore section: %q", catalog)
		}
		t.Logf("new design prompt lore section %q", strings.TrimSpace(catalog))
		for _, path := range []string{"/lore", "/search?q=lore+title"} {
			response := get(path)
			body := response.Body.String()
			if response.Code != http.StatusOK || !strings.Contains(body, `href="/lore/retained"`) ||
				strings.Contains(body, `href="/lore/retired"`) != hasRetired {
				t.Fatalf("GET %s: status %d, incorrect lore links", path, response.Code)
			}
			t.Logf("GET %s returned %d with links for %v", path, response.Code, want)
		}
		wantStatus := http.StatusNotFound
		if hasRetired {
			wantStatus = http.StatusOK
		}
		if got := get("/lore/retired").Code; got != wantStatus {
			t.Fatalf("GET /lore/retired: %d, want %d", got, wantStatus)
		}
		t.Logf("GET /lore/retired returned %d", wantStatus)
	}
	checkCatalogs([]string{"retained", "retired"})
	read := decodeLoreReply[referenceDocument](t, requireLoreCLI(t, "read", "retired"))
	if read.Body != retiredLore || read.Revision != documentRevision([]byte(retiredLore)) {
		t.Fatalf("read did not return exact bytes and revision: %+v", read)
	}
	gittest.WriteAndCommit(t, root, "unrelated.md", "unrelated commit\n", "Move HEAD after reading lore")
	writeFile(t, filepath.Join(root, "lore/retained.md"), "staged sibling\n")
	gittest.Run(t, root, "add", "--", "lore/retained.md")
	out := requireLoreCLI(t, "rm", "retired", "--revision", read.Revision)
	if out != "removed lore/retired\n" {
		t.Fatalf("remove: %q", out)
	}
	head := gittest.HeadSHA(t, root)
	requireLoreDeletion(t, root, head)
	assertGitFile(t, root, ":lore/retained.md", "staged sibling\n")
	gittest.Run(t, root, "restore", "--staged", "--worktree", "--", "lore/retained.md")
	checkCatalogs([]string{"retained"})
	if code, _, err := runLoreCommand("read", "retired"); code != 1 || !strings.Contains(err, "no such file") {
		t.Fatalf("reading removed lore: %d %q", code, err)
	}
	if code, _, err := runLoreCommand("rm", "retired", "--revision", read.Revision); code != 1 || !strings.Contains(err, "is missing") || gittest.HeadSHA(t, root) != head {
		t.Fatalf("repeating removal: %d %q", code, err)
	}
	t.Logf("%q landed only the requested deletion, with the parent bytes and staged sibling preserved", strings.TrimSpace(out))
}

func TestLoreRemoveRefusesWithoutChangingJournal(t *testing.T) {
	for _, tc := range []struct{ name, slug, message string }{
		{"stale frontmatter", "retired", "reference changed since inspection"},
		{"missing revision", "retired", "revision from moe lore read is required"},
		{"unknown", "unknown", "lore/unknown.md is missing"},
		{"traversal", "../retired", "exact reference slug required"},
		{"file path", "lore/retired.md", "exact reference slug required"},
		{"symlink", "retired", "not a regular file"},
		{"local edit", "retired", "uncommitted edit in the checkout"},
		{"staged target", "retired", "staged change differs from HEAD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := loreRemovalFixture(t)
			read := decodeLoreReply[referenceDocument](t, requireLoreCLI(t, "read", "retired"))
			args := []string{"rm", tc.slug, "--revision", read.Revision}
			target := filepath.Join(root, retiredLorePath)
			switch tc.name {
			case "stale frontmatter":
				edited := strings.Replace(retiredLore, "tele/runs/original", "tele/runs/corrected", 1)
				gittest.WriteAndCommit(t, root, retiredLorePath, edited, "Correct only the frontmatter")
			case "missing revision":
				read.Revision = ""
				args = args[:2]
			case "symlink":
				if err := os.Remove(target); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("retained.md", target); err != nil {
					t.Fatal(err)
				}
				gittest.Commit(t, root, "Replace target with a tracked symlink")
			case "local edit", "staged target":
				writeFile(t, target, "local draft\n")
				if tc.name == "staged target" {
					gittest.Run(t, root, "add", "--", retiredLorePath)
				}
			}
			snapshot := func() [3]string {
				return [3]string{gittest.HeadSHA(t, root), gittest.Output(t, root, "ls-files", "--stage"), gittest.Output(t, root, "diff", "--binary", "HEAD")}
			}
			before := snapshot()
			if code, out, err := runLoreCommand(args...); code != 1 || out != "" || !strings.Contains(err, tc.message) {
				t.Fatalf("lore %q: %d %q %q", args, code, out, err)
			}
			if after := snapshot(); before != after {
				t.Fatalf("refused CLI removal changed HEAD, index or checkout: %q -> %q", before, after)
			}
			tool := testTool(mustCommandCatalog(root), "lore_rm")
			action := conversation.Action{Kind: "lore_rm", Target: "lore/" + tc.slug,
				Arguments: contextRequest(t, loreRemoveRequest{Slug: tc.slug, Revision: read.Revision})}
			result, err := tool.Apply(t.Context(), action, &actionorigin.Origin{Conversation: "c", Turn: "t", Message: "m", Action: "remove"})
			if err != nil || result.State != "refused" || !strings.Contains(result.Detail, tc.message) || snapshot() != before {
				t.Fatalf("registered refusal changed state or lost its outcome: %+v %v", result, err)
			}
			t.Logf("CLI and registered handler refused with %q. HEAD, index entries and checkout diff stayed identical.", result.Detail)
		})
	}
}

func TestLoreRemoveMCPDiscoveryAuthorityAndAudit(t *testing.T) {
	root := loreRemovalFixture(t)
	store := &conversation.Store{Root: root}
	now := time.Now().UTC()
	old, err := store.Accept("old-request", "Read the retired entry.", now)
	if err != nil {
		t.Fatal(err)
	}
	saveLoreConversationEvent(t, store, old, conversation.Terminal, conversation.TurnStatus{State: "completed"})
	oldMessage := decodeLoreReply[conversation.OperatorMessage](t, string(old.Events[0].Payload)).MessageID
	client, generation, current := openRegisteredToolTurn(t, root, "Please delete the lore entry retired.")
	opts := conversation.BridgeOptions{Catalog: mustCommandCatalog(root), Client: client, Generation: generation, MessageID: current}
	type rpcResult struct {
		Result json.RawMessage
		Error  *struct{ Message string }
	}
	request := func(method string, params any) rpcResult {
		t.Helper()
		var out bytes.Buffer
		input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
` + string(contextRequest(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": method, "params": params})) + "\n"
		if err := conversation.ServeMCP(t.Context(), strings.NewReader(input), &out, opts); err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(&out)
		var reply rpcResult
		if err := dec.Decode(&reply); err != nil || reply.Error != nil {
			t.Fatalf("initialize: %+v %v", reply, err)
		}
		reply = rpcResult{}
		if err := dec.Decode(&reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	call := func(name string, args any) rpcResult {
		t.Helper()
		return request("tools/call", map[string]any{"name": name, "arguments": args})
	}
	type toolReply struct {
		Content []struct{ Text string }
		IsError bool
	}
	parseCall := func(reply rpcResult) toolReply {
		t.Helper()
		if reply.Error != nil {
			t.Fatalf("unexpected MCP argument error: %s", reply.Error.Message)
		}
		result := decodeLoreReply[toolReply](t, string(reply.Result))
		if len(result.Content) != 1 {
			t.Fatalf("MCP call returned no result: %s", reply.Result)
		}
		return result
	}

	discovery := request("tools/list", map[string]string{})
	defs := decodeLoreReply[struct{ Tools []conversation.ToolDefinition }](t, string(discovery.Result)).Tools
	i := slices.IndexFunc(defs, func(d conversation.ToolDefinition) bool { return d.Name == "lore_rm" })
	if i < 0 {
		t.Fatal("lore_rm not discovered")
	}
	d := defs[i]
	required := []string{"action_id", "message_id", "revision", "slug"}
	if !slices.Equal(slices.Sorted(slices.Values(d.InputSchema.Required)), required) || len(d.InputSchema.Properties) != len(required) ||
		d.InputSchema.AdditionalProperties || d.Annotations["readOnlyHint"] || !d.Annotations["destructiveHint"] ||
		!strings.Contains(d.Description, "current operator message explicitly requests") || !strings.Contains(d.Description, "lore_read") {
		t.Fatalf("wrong lore_rm contract: %+v", d)
	}
	for _, field := range required {
		if d.InputSchema.Properties[field].Type != "string" {
			t.Fatalf("wrong schema for %s: %+v", field, d.InputSchema)
		}
	}
	t.Logf("tools/list lore_rm required %v, additionalProperties=%t, destructiveHint=%t", required, d.InputSchema.AdditionalProperties, d.Annotations["destructiveHint"])
	readReply := parseCall(call("lore_read", map[string]string{"slug": "retired"}))
	read := decodeLoreReply[referenceDocument](t, readReply.Content[0].Text)
	if readReply.IsError || read.Body != retiredLore {
		t.Fatalf("lore_read: %+v", readReply)
	}
	args := map[string]string{"slug": "retired", "revision": read.Revision, "action_id": "retire-once", "message_id": oldMessage}
	before := gittest.HeadSHA(t, root)
	historical := parseCall(call("lore_rm", args))
	if !historical.IsError || !strings.Contains(historical.Content[0].Text, "no longer authorized") || gittest.HeadSHA(t, root) != before {
		t.Fatalf("historical message authorized a removal: %+v", historical)
	}
	t.Log(historical.Content[0].Text)
	args["message_id"] = current
	opts.Generation = "expired-generation"
	expired := parseCall(call("lore_rm", args))
	opts.Generation = generation
	if !expired.IsError || !strings.Contains(expired.Content[0].Text, "no longer authorized") || gittest.HeadSHA(t, root) != before {
		t.Fatalf("expired generation authorized a removal: %+v", expired)
	}
	args["message_id"], args["body"] = current, "unexpected body"
	if reply := call("lore_rm", args); reply.Error == nil || !strings.Contains(reply.Error.Message, "unknown argument body") || gittest.HeadSHA(t, root) != before {
		t.Fatalf("unexpected body admitted: %+v", reply)
	}
	delete(args, "body")
	forged := conversation.Action{ID: "forged-target", MessageID: current, Kind: "lore_rm", Target: "lore/retained",
		Arguments: contextRequest(t, loreRemoveRequest{Slug: "retired", Revision: read.Revision})}
	if err := client.Call(t.Context(), "action", conversation.ActionRequest{Generation: generation, Action: forged}, nil); err == nil ||
		!strings.Contains(err.Error(), "identity conflicts") || gittest.HeadSHA(t, root) != before {
		t.Fatalf("coordinator accepted forged target: %v", err)
	}

	reply := parseCall(call("lore_rm", args))
	result := decodeLoreReply[conversation.ActionResult](t, reply.Content[0].Text)
	if reply.IsError || result.State != "removed" || result.Reference != "lore/retired" || result.Detail == "" {
		t.Fatalf("authorized MCP call: %+v", reply)
	}
	requireLoreDeletion(t, root, result.Detail)
	if _, err := os.Lstat(filepath.Join(root, retiredLorePath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("checkout still has removed lore: %v", err)
	}
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.Read(state.Turns[len(state.Turns)-1].ID)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	for _, e := range turn.Events {
		if e.Kind == conversation.ActionIntent || e.Kind == conversation.ActionOutcome {
			record := decodeLoreReply[conversation.Action](t, string(e.Payload))
			if record.ID != args["action_id"] || record.Target != result.Reference || record.MessageID != current ||
				(e.Kind == conversation.ActionOutcome && (record.Outcome != result.State || record.Detail != result.Detail)) {
				t.Fatalf("wrong audit record: %+v", record)
			}
			events = append(events, e.Kind)
		}
	}
	if !slices.Equal(events, []string{conversation.ActionIntent, conversation.ActionOutcome}) {
		t.Fatalf("unexpected action audit: %v", events)
	}
	t.Logf("current message returned %s with audit %v", reply.Content[0].Text, events)
	head := gittest.HeadSHA(t, root)
	if retry := parseCall(call("lore_rm", args)); retry.IsError || retry.Content[0].Text != reply.Content[0].Text || gittest.HeadSHA(t, root) != head {
		t.Fatalf("MCP retry changed the journal or original response: %+v", retry)
	}
	args["action_id"] = "new-removal"
	missing := parseCall(call("lore_rm", args))
	refused := decodeLoreReply[conversation.ActionResult](t, missing.Content[0].Text)
	if missing.IsError || refused.State != "refused" || !strings.Contains(refused.Detail, "lore/retired.md is missing") ||
		gittest.Output(t, root, "log", "--diff-filter=D", "--format=%H", "--", retiredLorePath) != result.Detail {
		t.Fatalf("new action against absent slug: %+v", missing)
	}
	t.Logf("same MCP action returned the original response. New action returned %s with one lore deletion in history.", missing.Content[0].Text)
}

func saveLoreConversationEvent(t *testing.T, store *conversation.Store, turn conversation.Turn, kind string, payload any) {
	t.Helper()
	event, err := conversation.NewEvent(turn.Reference.ID, uint64(len(turn.Events)+1), time.Now().UTC(), kind, payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Checkpoint(turn.Reference.ID, append(turn.Events, event), nil); err != nil {
		t.Fatal(err)
	}
}

func TestLoreRemoveRecoversLostChatResultWithoutDeletingRecreatedEntry(t *testing.T) {
	root := loreRemovalFixture(t)
	store := &conversation.Store{Root: root}
	catalog := mustCommandCatalog(root)
	tool := testTool(catalog, "lore_rm")
	read, err := testTool(catalog, "lore_read").Read(t.Context(), conversation.ReadScope{}, contextRequest(t, referenceRequest{Slug: "retired"}))
	if err != nil {
		t.Fatal(err)
	}
	revision := read.(*referenceDocument).Revision
	intent := func(request, slug, revision string) (conversation.Action, *actionorigin.Origin) {
		t.Helper()
		turn, err := store.Accept(request, "Delete the lore entry "+slug+".", time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		user := decodeLoreReply[conversation.OperatorMessage](t, string(turn.Events[0].Payload))
		action := conversation.Action{ID: request, MessageID: user.MessageID, Kind: "lore_rm", Target: "lore/" + slug,
			Arguments: contextRequest(t, loreRemoveRequest{Slug: slug, Revision: revision})}
		saveLoreConversationEvent(t, store, turn, conversation.ActionIntent, action)
		state, err := store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		return action, &actionorigin.Origin{Conversation: state.ID, Turn: turn.Reference.ID, Message: user.MessageID, Action: action.ID}
	}
	action, origin := intent("lost-reply", "retired", revision)
	// Simulate interruption after the production writer commits and
	// before the coordinator records the response to the saved intent.
	if _, err := tool.Apply(t.Context(), action, origin); err != nil {
		t.Fatal(err)
	}
	deletion := gittest.HeadSHA(t, root)
	requireLoreDeletion(t, root, deletion)
	want := conversation.ActionResult{State: "removed", Reference: "lore/retired", Detail: deletion}
	if got, err := tool.Apply(t.Context(), action, origin); err != nil || got != want || gittest.HeadSHA(t, root) != deletion {
		t.Fatalf("retry while absent lost original result: %+v %v", got, err)
	}
	gittest.WriteAndCommit(t, root, retiredLorePath, retiredLore, "Recreate lore with the original bytes")
	stable := gittest.HeadSHA(t, root)
	if got, err := tool.Apply(t.Context(), action, origin); err != nil || got != want || gittest.HeadSHA(t, root) != stable {
		t.Fatalf("retry after recreation: %+v %v", got, err)
	}
	changed := action
	changed.Arguments = contextRequest(t, loreRemoveRequest{Slug: "retired", Revision: "different"})
	if _, err := tool.Apply(t.Context(), changed, origin); !errors.Is(err, actionorigin.ErrConflict) || gittest.HeadSHA(t, root) != stable {
		t.Fatalf("changed arguments: %v", err)
	}
	// Open the actual coordinator on the committed intent with no outcome.
	// Startup imports the interruption and invokes the registered resolver.
	c, err := conversation.NewCoordinator(root, conversation.CoordinatorOptions{Catalog: catalog,
		Worker: func(context.Context, conversation.Execution, func(string, any) error) (conversation.WorkerResult, error) {
			t.Error("recovery ran a worker")
			return conversation.WorkerResult{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := store.Read(state.Turns[len(state.Turns)-1].ID)
	if err != nil || recovery.Reference.Kind != conversation.Recovery {
		t.Fatalf("missing linked recovery: %+v %v", recovery, err)
	}
	evidence := decodeLoreReply[conversation.RecoveryMessage](t, string(recovery.Events[0].Payload))
	if evidence.OriginTurn != origin.Turn || evidence.Action.ID != action.ID ||
		evidence.Action.Outcome != want.State || evidence.Action.Reference != want.Reference || evidence.Action.Detail != want.Detail {
		t.Fatalf("incorrect recovered action: %+v", evidence)
	}
	if got := gittest.Output(t, root, "log", "--diff-filter=D", "--format=%H", "--", retiredLorePath); got != deletion {
		t.Fatalf("unexpected deletion history: %q", got)
	}
	assertGitFile(t, root, "HEAD:"+retiredLorePath, retiredLore)
	if body, err := os.ReadFile(filepath.Join(root, retiredLorePath)); err != nil || string(body) != retiredLore {
		t.Fatalf("recovery changed the recreated checkout: %q %v", body, err)
	}
	t.Logf("retry before and after identical recreation, and startup recovery all returned removed lore/retired at %s. A changed revision conflicted and history has one deletion.", deletion)

	fresh := *origin
	fresh.Action = "no-effect"
	action.ID = fresh.Action
	head := gittest.HeadSHA(t, root)
	result, err := tool.Recover(t.Context(), action, &fresh)
	if err != nil || result.State != "interrupted before effect" || gittest.HeadSHA(t, root) != head {
		t.Fatalf("resolver without receipt deleted live lore: %+v %v", result, err)
	}
	assertGitFile(t, root, "HEAD:"+retiredLorePath, retiredLore)
	t.Logf("uncommitted action resolved to %q with its live target intact", result.State)
}
