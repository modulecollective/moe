package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/runsock"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

func prepareConversationStart(t *testing.T, root, source, slug, scope string) (conversation.ActionResult, conversation.Action, *actionorigin.Origin) {
	t.Helper()
	return prepareConversationStartInProject(t, root, "tele", source, slug, scope)
}

func prepareConversationStartInProject(t *testing.T, root, projectID, source, slug, scope string) (conversation.ActionResult, conversation.Action, *actionorigin.Origin) {
	t.Helper()
	args := map[string]string{"project": projectID, "slug": slug, "source": source, "scope": scope}
	if source == "new" {
		args["brief"] = "# Original requested brief\n\nKeep compatibility."
	}
	return prepareRegisteredLaunch(t, root, "start_run", projectID+"/"+slug, args)
}

func prepareRegisteredLaunch(t *testing.T, root, kind, target string, args any) (conversation.ActionResult, conversation.Action, *actionorigin.Origin) {
	t.Helper()
	store := &conversation.Store{Root: root}
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.Accept("request-"+strconv.FormatUint(state.NextAcceptance, 10), "Please start the requested work.", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	var user conversation.OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &user); err != nil {
		t.Fatal(err)
	}
	a := conversation.Action{ID: "start", MessageID: user.MessageID, Kind: kind, Target: target, Arguments: contextRequest(t, args)}
	intent, err := conversation.NewEvent(turn.Reference.ID, 2, time.Now().UTC(), conversation.ActionIntent, a)
	if err != nil {
		t.Fatal(err)
	}
	turn.Events = append(turn.Events, intent)
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	state, err = store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	origin := &actionorigin.Origin{Conversation: state.ID, Turn: turn.Reference.ID, Action: a.ID, Message: user.MessageID}
	result, err := testTool(mustCommandCatalog(root), kind).Apply(context.Background(), a, origin)
	if err != nil {
		t.Fatal(err)
	}
	outcome := a
	outcome.Outcome, outcome.Reference, outcome.Detail = result.State, result.Reference, result.Detail
	event, err := conversation.NewEvent(turn.Reference.ID, 3, time.Now().UTC(), conversation.ActionOutcome, outcome)
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := conversation.NewEvent(turn.Reference.ID, 4, time.Now().UTC(), conversation.Terminal, conversation.TurnStatus{State: "completed"})
	if err != nil {
		t.Fatal(err)
	}
	turn.Events = append(turn.Events, event, terminal)
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	return result, a, origin
}

func conversationLaunchBackend(t *testing.T, root, id string) string {
	t.Helper()
	calls := filepath.Join(t.TempDir(), "native-calls")
	t.Setenv("MOE_FORCE_AGENT", "claude")
	t.Setenv("MOE_LAUNCH_TEST_RECORD", filepath.Join(root, conversation.Directory, "launches", id+".json"))
	t.Setenv("MOE_LAUNCH_TEST_CALLS", calls)
	t.Setenv("MOE_LAUNCH_TEST_BLOCKED_STAGE", "")
	fakeClaudeOnPath(t, `#!/bin/sh
case "$(cat "$MOE_LAUNCH_TEST_RECORD")" in
  *'"kind": "admitted"'*) ;;
  *) echo 'model ran before durable child admission' >&2; exit 1;;
esac
prompt=
next=0
for a in "$@"; do
  if [ "$next" = 1 ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
write_gate() {
  printf '# Original fake stage output\n\n## Gate\n\n`+"\x60\x60\x60"+`json\n{"status":"%s"}\n`+"\x60\x60\x60"+`\n\n## Notes\n\nVerified fake stage result.\n' "$2" > "$1"
}
if [ -n "$canvas" ]; then
  case "$canvas" in
    */"$MOE_LAUNCH_TEST_BLOCKED_STAGE"/content.md) write_gate "$canvas" blocked;;
    *) write_gate "$canvas" ready;;
  esac
fi
`+fakeBuildCanvasesSnippet("Verified fake stage result.")+`
if [ -n "$build_canvas" ] && [ "$MOE_LAUNCH_TEST_BLOCKED_STAGE" = build ]; then
  write_gate "$build_canvas" blocked
fi
if [ -n "$canvas" ]; then printf '%s\n' "$canvas" >> "$MOE_LAUNCH_TEST_CALLS"; fi
if [ -n "$build_canvas" ]; then
  printf '%s\n' "$build_canvas" >> "$MOE_LAUNCH_TEST_CALLS"
  printf '\nStage call %s.\n' "$(wc -l < "$MOE_LAUNCH_TEST_CALLS")" >> "$build_canvas"
fi
`)

	return calls
}

func reconcileConversationLaunch(t *testing.T, store *conversation.Store) conversation.RecoveryMessage {
	t.Helper()
	opts := serveOptions(store.Root, io.Discard)
	coordinator, err := conversation.NewCoordinator(store.Root, conversation.CoordinatorOptions{
		Worker: opts.ConversationWorker, Catalog: opts.ConversationCatalog,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := coordinator.Close(); err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := store.Read(state.Turns[len(state.Turns)-1].ID)
	if err != nil {
		t.Fatal(err)
	}
	var link conversation.RecoveryMessage
	if err := json.Unmarshal(recovered.Events[0].Payload, &link); err != nil {
		t.Fatal(err)
	}
	return link
}

func TestRegisteredLaunchAliasDispatchesAndRecovers(t *testing.T) {
	root := stageWorkspaceFixture(t)
	Register(&Command{Name: "alias-design", Summary: "test launch registration", Run: func([]string, io.Writer, io.Writer) int { return 0 },
		Shared: []sharedOperation{singleStageOperation("design")}})
	t.Cleanup(func() { delete(commands, "alias-design") })
	result, action, origin := prepareRegisteredLaunch(t, root, "alias_design", "tele/fix-it", conversation.StageTarget{Project: "tele", Run: "fix-it"})
	if result.State != "launching" {
		t.Fatalf("registered alias: %+v", result)
	}
	id := conversation.LaunchID(origin)
	calls := conversationLaunchBackend(t, root, id)
	code, stdout, stderr := dispatchParityLaunch(t, root, origin)
	if code != 0 {
		t.Fatalf("alias dispatch: %d %s %s", code, stdout, stderr)
	}
	store := &conversation.Store{Root: root}
	tool := testTool(mustCommandCatalog(root), action.Kind)
	recovered, err := tool.Recover(t.Context(), action, origin)
	if err != nil || recovered.State != "completed" {
		t.Fatalf("alias recovery: %+v %v", recovered, err)
	}
	if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchExited, ExitCode: &code}); err != nil {
		t.Fatal(err)
	}
	if linked := reconcileConversationLaunch(t, store); linked.OriginTurn != origin.Turn {
		t.Fatalf("alias restart recovery: %+v", linked)
	}
	if body, err := os.ReadFile(calls); err != nil || !strings.Contains(string(body), "/design/") || strings.Count(string(body), "\n") != 1 {
		t.Fatalf("alias native calls: %q %v", body, err)
	}
}

func TestConversationLaunchReportsGateHoldAfterAdmission(t *testing.T) {
	for _, tc := range []struct {
		stage, canvas, reason string
		stages, exit          int
	}{
		{"design", run.ContentPath("tele", "fix-it", "design"), "design gate: gate not satisfied", 1, exitParked},
		{"build", run.ContentFilePath("tele", "fix-it", "build", "code.md"), "build gate: code.md:", 2, exitParked},
		{"review", run.ContentPath("tele", "fix-it", "review"), "review gate: status is blocked", 3, 0},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			root := stageWorkspaceFixture(t)
			result, _, origin := prepareConversationStart(t, root, "run", "fix-it", "build")
			if result.State != "launching" {
				t.Fatal(result)
			}
			id := conversation.LaunchID(origin)
			store := &conversation.Store{Root: root}
			if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchDispatching, Host: "local-pty"}); err != nil {
				t.Fatal(err)
			}
			calls := conversationLaunchBackend(t, root, id)
			t.Setenv("MOE_LAUNCH_TEST_BLOCKED_STAGE", tc.stage)
			var errb bytes.Buffer
			code := runConversationLaunch([]string{id}, io.Discard, &errb)
			if code != tc.exit {
				t.Fatalf("parked at %s: exit %d, want %d: %s", tc.stage, code, tc.exit, errb.String())
			}
			body, err := os.ReadFile(calls)
			if err != nil || len(strings.Fields(string(body))) != tc.stages {
				t.Fatalf("wrong native stages after %s held: %q %v", tc.stage, body, err)
			}
			if body, err = os.ReadFile(filepath.Join(root, tc.canvas)); err != nil {
				t.Fatal(err)
			}
			if status, _ := stageGateStatus(string(body)); status != "blocked" {
				t.Fatalf("%s did not save its blocked gate: %q", tc.stage, body)
			}
			l, err := store.ReadLaunch(id)
			if err != nil || l.Settled() || !launchHas(l, conversation.LaunchAdmitted) {
				t.Fatalf("expected admitted work with no host exit yet: %+v %v", l.Events, err)
			}
			_, err = store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchExited, ExitCode: &code, Detail: "job host observed process exit"})
			if err != nil {
				t.Fatal(err)
			}
			link := reconcileConversationLaunch(t, store)
			if link.OriginTurn != origin.Turn || link.Action.Reference != "tele/fix-it" || link.Action.Outcome != "held" ||
				!strings.Contains(link.Action.Detail, tc.reason) || !strings.Contains(link.Action.Detail, fmt.Sprintf("exit %d", tc.exit)) {
				t.Fatalf("durable chat action lost the gate hold or host exit: %+v", link.Action)
			}
			for _, event := range l.Events {
				if event.Kind == conversation.LaunchFinished && event.Stage == tc.stage && event.Outcome == "held" && strings.Contains(event.Detail, tc.reason) {
					return
				}
			}
			t.Fatalf("child did not record the stage and reason: %+v", l.Events)
		})
	}
}

func TestConversationLaunchRunsOrdinaryScopedStagesAfterAdmission(t *testing.T) {
	for _, scope := range []string{"design", "build"} {
		t.Run(scope, func(t *testing.T) {
			root := stageWorkspaceFixture(t)
			result, _, origin := prepareConversationStart(t, root, "run", "fix-it", scope)
			if result.State != "launching" {
				t.Fatalf("preparation: %+v", result)
			}
			id := conversation.LaunchID(origin)
			store := &conversation.Store{Root: root}
			if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchDispatching, Host: "local-pty"}); err != nil {
				t.Fatal(err)
			}
			calls := conversationLaunchBackend(t, root, id)
			var out, errb bytes.Buffer
			if code := runConversationLaunch([]string{id}, &out, &errb); code != 0 {
				t.Fatalf("launch exit %d:\n%s\n%s", code, out.String(), errb.String())
			}
			l, err := store.ReadLaunch(id)
			if err != nil || l.Report().State != "completed" || !launchHas(l, conversation.LaunchAdmitted) {
				t.Fatalf("launch result: %+v %v", l, err)
			}
			body, err := os.ReadFile(calls)
			want := 1
			if scope == "build" {
				want = 3
			}
			if err != nil || len(strings.Split(strings.TrimSpace(string(body)), "\n")) != want {
				t.Fatalf("wrong native stages: %q %v", body, err)
			}
			if scope == "build" && (!strings.Contains(string(body), "/build/") || !strings.Contains(string(body), "/review/")) {
				t.Fatalf("build scope did not drive build/review: %s", body)
			}
			md, err := run.Load(root, "tele", "fix-it")
			if err != nil || md.Status != run.StatusInProgress {
				t.Fatalf("bounded scope shipped: %+v %v", md, err)
			}
			head := gittest.HeadSHA(t, root)
			if code := runConversationLaunch([]string{id}, io.Discard, &errb); code != 0 {
				t.Fatalf("spent retry: %d %s", code, errb.String())
			}
			if gittest.HeadSHA(t, root) != head {
				t.Fatal("spent launch ran again")
			}
			if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
				t.Fatalf("dirty after launch: %s", status)
			}
		})
	}
}

func TestConversationLaunchQuotaWaitDoesNotClaimStarted(t *testing.T) {
	root := stageWorkspaceFixture(t)
	result, _, origin := prepareConversationStart(t, root, "run", "fix-it", "design")
	if result.State != "launching" {
		t.Fatal(result)
	}
	id := conversation.LaunchID(origin)
	store := &conversation.Store{Root: root}
	if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchDispatching, Host: "local-pty"}); err != nil {
		t.Fatal(err)
	}
	calls := conversationLaunchBackend(t, root, id)
	oldRead, oldGate := readStageQuota, newCooldownGate
	t.Cleanup(func() { readStageQuota, newCooldownGate = oldRead, oldGate })
	now := time.Now()
	reads, waits := 0, 0
	readStageQuota = func(context.Context, string, string, []string) (agent.Quota, error) {
		reads++
		if reads == 1 {
			return agent.Quota{Windows: []agent.QuotaWindow{{ID: "test", UsedPercent: 99, ResetsAt: now.Add(time.Minute)}}}, nil
		}
		return agent.Quota{Windows: []agent.QuotaWindow{{ID: "test", UsedPercent: 10}}}, nil
	}
	newCooldownGate = func(resume string, stderr io.Writer) *cooldownGate {
		g := oldGate(resume, stderr)
		g.now = func() time.Time { return now }
		g.start = now
		g.after = func(d time.Duration) <-chan time.Time {
			waits++
			l, err := store.ReadLaunch(id)
			if err != nil || launchHas(l, conversation.LaunchAdmitted) || l.Report().State != "waiting for quota" || !strings.Contains(l.Report().Detail, "design:") || !strings.Contains(l.Report().Detail, "waiting until") {
				t.Fatalf("missing durable wait, stage or reset: %+v %v", l.Report(), err)
			}
			restarted := &conversation.Store{Root: root}
			if got, err := restarted.ReadLaunch(id); err != nil || got.Report() != l.Report() {
				t.Fatalf("wait lost on store restart: %+v %v", got.Report(), err)
			}
			if endpoint := runEndpoint(root, "tele", "fix-it"); endpoint == nil || endpoint.Snapshot().Phase != runsock.PhaseQuotaWait {
				t.Fatal("ordinary live endpoint did not expose quota wait")
			}
			if _, err := os.Stat(calls); !os.IsNotExist(err) {
				t.Fatalf("model ran during quota wait: %v", err)
			}
			now = now.Add(d)
			ch := make(chan time.Time, 1)
			ch <- now
			return ch
		}
		return g
	}
	var out, errb bytes.Buffer
	if code := runConversationLaunch([]string{id}, &out, &errb); code != 0 {
		t.Fatalf("quota launch %d: %s %s", code, out.String(), errb.String())
	}
	if reads < 2 || waits == 0 {
		t.Fatalf("quota path not driven: reads=%d waits=%d", reads, waits)
	}
}

func TestConversationStartAndChildPreserveHoldsAndOwners(t *testing.T) {
	for _, tc := range []struct {
		state, request string
		afterDispatch  bool
		exit           int
	}{
		{state: "held", request: "hold"},
		{state: "already running", request: ""},
		{state: "held", request: "late-hold", afterDispatch: true, exit: exitYielded},
		{state: "already running", request: "", afterDispatch: true, exit: 1},
	} {
		t.Run(fmt.Sprintf("%s/afterDispatch=%t", tc.state, tc.afterDispatch), func(t *testing.T) {
			root := stageWorkspaceFixture(t)
			var reason, generation string
			occupy := func() {
				t.Helper()
				if tc.state == "held" {
					_, err := runcontrol.Submit(root, "tele", "fix-it", runcontrol.Request{ID: tc.request, Kind: runcontrol.KindPause})
					if err != nil {
						t.Fatal(err)
					}
					reason = "pause request " + tc.request
					return
				}
				h, err := runowner.Acquire(root, "tele", "fix-it")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { h.Release() })
				srv, err := startRunEndpoint(root, "tele", "fix-it")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { srv.Close() })
				generation = srv.Snapshot().Generation
				reason = generation
			}
			if !tc.afterDispatch {
				occupy()
			}
			result, _, origin := prepareConversationStart(t, root, "run", "fix-it", "build")
			store := &conversation.Store{Root: root}
			if !tc.afterDispatch {
				if result.State != tc.state || result.Reference != "tele/fix-it" || !strings.Contains(result.Detail, reason) {
					t.Fatalf("initial action lost the owner or hold: %+v", result)
				}
				snapshot, err := store.Snapshot()
				if err != nil || len(snapshot.Launches) != 0 {
					t.Fatalf("refused request prepared a launch: %+v %v", snapshot, err)
				}
				return
			}
			if result.State != "launching" {
				t.Fatal(result)
			}
			id := conversation.LaunchID(origin)
			if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchDispatching, Host: "local-pty"}); err != nil {
				t.Fatal(err)
			}
			calls := conversationLaunchBackend(t, root, id)
			occupy()
			var errb bytes.Buffer
			code := runConversationLaunch([]string{id}, io.Discard, &errb)
			if code != tc.exit {
				t.Fatalf("late refusal: exit %d %s", code, errb.String())
			}
			l, err := store.ReadLaunch(id)
			if err != nil || l.Settled() || launchHas(l, conversation.LaunchAdmitted) || l.Report().State != tc.state || !strings.Contains(l.Report().Detail, reason) {
				t.Fatalf("child lost the admission reason or claimed admission: %+v (%+v) %v", l.Report(), l.Events, err)
			}
			if generation != "" && launchHas(l, conversation.LaunchClaimed) {
				t.Fatal("child claimed a run owned by another invocation")
			}
			// The host reports the actual process exit independently of the
			// child's admission decision.
			_, err = store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchExited, ExitCode: &code, Detail: "job host observed process exit"})
			if err != nil {
				t.Fatal(err)
			}
			link := reconcileConversationLaunch(t, store)
			if link.OriginTurn != origin.Turn || link.Action.Outcome != tc.state || link.Action.Reference != "tele/fix-it" ||
				!strings.Contains(link.Action.Detail, reason) || !strings.Contains(link.Action.Detail, fmt.Sprintf("exit %d", tc.exit)) {
				t.Fatalf("durable chat action lost the reason or exit: %+v", link)
			}
			if _, err := os.Stat(calls); !os.IsNotExist(err) {
				t.Fatalf("refused child ran a stage: %v", err)
			}
			controls, err := runcontrol.Load(root, "tele", "fix-it")
			if err != nil || controls.Held() != (tc.state == "held") {
				t.Fatalf("run hold changed: %+v %v", controls, err)
			}
		})
	}
}

func TestConversationStartCreationAndPromotionDoNotExecute(t *testing.T) {
	for _, source := range []string{"new", "idea"} {
		t.Run(source, func(t *testing.T) {
			root := conversationContextFixture(t)
			if source == "idea" {
				if _, err := runopen.Open(root, "tele", run.Options{ID: "brief", Workflow: "idea", SeedDocs: map[string]string{"idea": "# Original idea\n"}}); err != nil {
					t.Fatal(err)
				}
			}
			result, action, origin := prepareConversationStart(t, root, source, "brief", "design")
			if result.State != "launching" {
				t.Fatalf("start: %+v", result)
			}
			md, err := run.Load(root, "tele", strings.TrimPrefix(result.Reference, "tele/"))
			if err != nil || md.Agent != "" || !md.DesignOnly || len(md.Documents) != 0 {
				t.Fatalf("creation bound agent or executed: %+v %v", md, err)
			}
			head := gittest.HeadSHA(t, root)
			observed, err := testTool(mustCommandCatalog(root), "start_run").Recover(context.Background(), action, origin)
			if err != nil || observed.State != "launching" || gittest.HeadSHA(t, root) != head {
				t.Fatalf("reconcile replayed: %+v %v", observed, err)
			}
		})
	}
}

func TestConversationLaunchAdmissionReceiptFailureStopsExecutor(t *testing.T) {
	root := stageWorkspaceFixture(t)
	result, _, origin := prepareConversationStart(t, root, "run", "fix-it", "design")
	if result.State != "launching" {
		t.Fatal(result)
	}
	id := conversation.LaunchID(origin)
	store := &conversation.Store{Root: root}
	if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchDispatching, Host: "local-pty"}); err != nil {
		t.Fatal(err)
	}
	calls := conversationLaunchBackend(t, root, id)
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\nIFS= read -r subject < \"$1\"\ncase \"$subject\" in 'Record conversation launch admitted'*) exit 1;; esac\n"), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	var out, errb bytes.Buffer
	if code := runConversationLaunch([]string{id}, &out, &errb); code == 0 || !strings.Contains(errb.String(), "conversation launch admission") {
		t.Fatalf("receipt failure hidden: %d %s %s", code, out.String(), errb.String())
	}
	l, err := store.ReadLaunch(id)
	if err != nil || launchHas(l, conversation.LaunchAdmitted) || !launchHas(l, conversation.LaunchFinished) || l.Report().State != "failed" {
		t.Fatalf("failed receipt claimed admission: %+v %v", l, err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("executor ran without receipt: %v", err)
	}
	if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("receipt failure dirtied root: %s", status)
	}
}

func TestConversationStartLostLaunchIntentRecoversCreationWithoutDispatch(t *testing.T) {
	root := conversationContextFixture(t)
	store := &conversation.Store{Root: root}
	turn, err := store.Accept("create-request", "Create the requested fix.", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	var user conversation.OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &user); err != nil {
		t.Fatal(err)
	}
	a := conversation.Action{ID: "start", MessageID: user.MessageID, Kind: "start_run", Target: "tele/requested", Arguments: contextRequest(t, map[string]string{"project": "tele", "slug": "requested", "source": "new", "scope": "design", "brief": "# Original brief\n"})}
	intent, err := conversation.NewEvent(turn.Reference.ID, 2, time.Now().UTC(), conversation.ActionIntent, a)
	if err != nil {
		t.Fatal(err)
	}
	turn.Events = append(turn.Events, intent)
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	origin := &actionorigin.Origin{Conversation: state.ID, Turn: turn.Reference.ID, Action: a.ID, Message: user.MessageID}
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\nIFS= read -r subject < \"$1\"\ncase \"$subject\" in 'Record conversation launch prepared'*) exit 1;; esac\n"), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	opts := serveOptions(root, io.Discard)
	if _, err := testTool(opts.ConversationCatalog, "start_run").Apply(context.Background(), a, origin); err == nil {
		t.Fatal("launch intent failure hidden")
	}
	gittest.Run(t, root, "config", "--unset", "core.hooksPath")
	md, err := run.Load(root, "tele", "requested")
	if err != nil || len(md.Documents) != 0 {
		t.Fatalf("creation missing or executed: %+v %v", md, err)
	}
	head := gittest.HeadSHA(t, root)
	result, err := testTool(opts.ConversationCatalog, "start_run").Recover(context.Background(), a, origin)
	if err != nil || result.State != "created" || result.Reference != "tele/requested" || !strings.Contains(result.Detail, "no launch intent") {
		t.Fatalf("creation claimed started or missing launch replayed: %+v %v", result, err)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("recovery launched/created more work")
	}
	state, err = store.Snapshot()
	if err != nil || len(state.Launches) != 0 {
		t.Fatalf("failed launch intent retained: %+v %v", state, err)
	}
	if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("dirty recovery: %s", status)
	}
}

func TestConversationShipLaunchUsesOrdinaryRouteAndConsent(t *testing.T) {
	for _, route := range []string{"pr", "merge"} {
		t.Run(route, func(t *testing.T) {
			ordinaryStage := runStageSession
			f := routeFixture(t, route)
			synthesis := runStageSession
			runStageSession = func(p, r, doc string, opts stageSessionOpts, out, errb io.Writer) int {
				if doc == "push" {
					return synthesis(p, r, doc, opts, out, errb)
				}
				return ordinaryStage(p, r, doc, opts, out, errb)
			}
			t.Setenv("MOE_HOME", f.root)
			t.Setenv("NO_COLOR", "1")
			_, _, origin := prepareConversationStart(t, f.root, "run", f.runID, "ship")
			id := conversation.LaunchID(origin)
			store := &conversation.Store{Root: f.root}
			if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchDispatching, Host: "local-pty"}); err != nil {
				t.Fatal(err)
			}
			calls := conversationLaunchBackend(t, f.root, id)
			before := f.originHead()
			var out, errb bytes.Buffer
			if code := runConversationLaunch([]string{id}, &out, &errb); code != 0 {
				t.Fatalf("ship %s exit=%d\n%s\n%s", route, code, out.String(), errb.String())
			}
			l, err := store.ReadLaunch(id)
			if err != nil || !launchHas(l, conversation.LaunchAdmitted) || !launchHas(l, conversation.LaunchFinished) || l.Report().State != "completed" {
				t.Fatalf("launch: %+v %v", l, err)
			}
			md := f.reloadRun()
			if route == "merge" {
				if md.Status != run.StatusMerged || f.originHead() != f.tipSHA {
					t.Fatal("merge route did not ship its actual commit")
				}
			} else {
				if md.Status != run.StatusPushed || f.originHead() != before || !f.originHasRef("refs/heads/"+f.branch) || !strings.Contains(out.String(), "opened PR:") {
					t.Fatal("PR route changed main or failed to publish branch")
				}
			}
			body, err := os.ReadFile(calls)
			if err != nil || !strings.Contains(string(body), "/review/") {
				t.Fatal("ship bypassed ordinary stages/gates", err)
			}
			log := gittest.Output(t, f.root, "log", "--format=%B", "-30")
			if !strings.Contains(log, "MoE-Consent: none") {
				t.Fatal("explicit ship lost ordinary named-run walk consent")
			}
			statuses, err := serveRunStatuses(f.root, "tele")
			if err != nil || statuses["tele/"+f.runID].Status != md.Status {
				t.Fatal("current metadata vanished after shipment", err)
			}
		})
	}
}

func TestConversationShipLaunchReportsPushRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, hookCheck, outcome, runStatus string
		deferrals                           int
	}{
		{"exhausted", "exit 1", "held", run.StatusInProgress, 2},
		{"ships on retry", `[ "$(wc -l < "$MOE_TEST_PUSH_ATTEMPTS")" -gt 1 ]`, "completed", run.StatusMerged, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ordinaryStage := runStageSession
			f := routeFixture(t, "merge")
			runStageSession = ordinaryStage // Merge needs no push synthesis.
			attempts := filepath.Join(t.TempDir(), "push-attempts")
			t.Setenv("MOE_TEST_PUSH_ATTEMPTS", attempts)
			hook := writeHookScript(t, f.root, f.projectID, "pre-push", "50-retry.sh", `#!/bin/sh
printf 'attempt\n' >> "$MOE_TEST_PUSH_ATTEMPTS"
`+tc.hookCheck+"\n")
			gittest.Run(t, f.root, "add", "--", hook)
			gittest.Commit(t, f.root, "Install pre-push retry probe")
			result, _, origin := prepareConversationStart(t, f.root, "run", f.runID, "ship")
			if result.State != "launching" {
				t.Fatal(result)
			}
			id := conversation.LaunchID(origin)
			store := &conversation.Store{Root: f.root}
			if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchDispatching, Host: "local-pty"}); err != nil {
				t.Fatal(err)
			}
			conversationLaunchBackend(t, f.root, id)

			before := f.originHead()
			out, stderr, code := f.runInRoot("conversation-launch", id)
			if code != 0 {
				t.Fatalf("ship exit %d, want 0:\n%s\n%s", code, out, stderr)
			}
			if body, err := os.ReadFile(attempts); err != nil || string(body) != "attempt\nattempt\n" {
				t.Fatalf("expected exactly two push attempts, got %q (%v):\n%s\n%s", body, err, out, stderr)
			}
			if count := strings.Count(out, "push deferred to recovery (pre-push hook)"); count != tc.deferrals {
				t.Fatalf("expected %d push deferrals, got %d:\n%s\n%s", tc.deferrals, count, out, stderr)
			}
			wantHead := before
			if tc.runStatus == run.StatusMerged {
				wantHead = f.tipSHA
			}
			if status, head := f.reloadRun().Status, f.originHead(); status != tc.runStatus || head != wantHead {
				t.Fatalf("run status/main = %s/%s, want %s/%s", status, head, tc.runStatus, wantHead)
			}

			l, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchExited, ExitCode: &code, Detail: "job host observed process exit"})
			if err != nil {
				t.Fatal(err)
			}
			link := reconcileConversationLaunch(t, store)
			if link.OriginTurn != origin.Turn || link.Action.Reference != f.projectID+"/"+f.runID || link.Action.Outcome != tc.outcome ||
				!strings.Contains(link.Action.Detail, "exit 0") {
				t.Fatalf("reconciled ship action = %+v, want %s with run link and exit 0", link, tc.outcome)
			}
			if tc.outcome == "held" {
				const reason = "push retry exhausted after pre-push hook recovery"
				finished := l.Events[len(l.Events)-2]
				if finished.Kind != conversation.LaunchFinished || finished.Stage != "push" || finished.Detail != reason || !strings.Contains(link.Action.Detail, reason) {
					t.Fatalf("push stage or recovery reason missing: child %+v, action %+v", finished, link.Action)
				}
			}
		})
	}
}

func TestConversationStartRespectsAuthoredStageBlock(t *testing.T) {
	for _, timing := range []string{"before intent", "after intent"} {
		t.Run(timing, func(t *testing.T) {
			root := stageWorkspaceFixture(t)
			block := func() {
				writeStageCanvas(t, root, loadRun(t, root, "tele", "fix-it"), "design", skeletonA)
				gittest.Run(t, root, "add", "--", run.ContentPath("tele", "fix-it", "design"))
				gittest.Commit(t, root, "Save blocked design")
				trailerstest.CommitWorkTurnAt(t, root, "tele", "fix-it", "sdlc", "design", time.Now())
			}
			if timing == "before intent" {
				block()
			}
			result, _, origin := prepareConversationStart(t, root, "run", "fix-it", "ship")
			store := &conversation.Store{Root: root}
			if timing == "after intent" {
				if result.State != "launching" {
					t.Fatal(result)
				}
				id := conversation.LaunchID(origin)
				if _, err := store.AppendLaunch(id, conversation.LaunchEvent{At: time.Now().UTC(), Kind: conversation.LaunchDispatching, Host: "local-pty"}); err != nil {
					t.Fatal(err)
				}
				block()
				calls := conversationLaunchBackend(t, root, id)
				var stderr bytes.Buffer
				if code := runConversationLaunch([]string{id}, io.Discard, &stderr); code != exitParked {
					t.Fatalf("code %d: %s", code, stderr.String())
				}
				l, err := store.ReadLaunch(id)
				if err != nil || launchHas(l, conversation.LaunchAdmitted) {
					t.Fatalf("blocked launch: %+v %v", l, err)
				}
				if _, err := os.Stat(calls); !os.IsNotExist(err) {
					t.Fatalf("blocked native ran: %v", err)
				}
				result = l.Report()
			} else if state, err := store.Snapshot(); err != nil || len(state.Launches) != 0 {
				t.Fatalf("prepared a blocked launch: %+v %v", state, err)
			}
			if result.State != "held" || result.Reference != "tele/fix-it" || !strings.Contains(result.Detail, "design gate") {
				t.Fatalf("missing gate reason or target: %+v", result)
			}
		})
	}
}

func TestConversationStartRefusesCabinetCreationAndPromotion(t *testing.T) {
	for _, source := range []string{"new", "idea"} {
		t.Run(source, func(t *testing.T) {
			root := stageWorkspaceFixture(t)
			if err := project.EnsureRoot(root, ""); err != nil {
				t.Fatal(err)
			}
			const slug = "cabinet-request"
			if source == "idea" {
				if _, err := runopen.Open(root, project.RootID, run.Options{ID: slug, Workflow: "idea", SeedDocs: map[string]string{"idea": "# Original cabinet idea"}}); err != nil {
					t.Fatal(err)
				}
			}
			result, _, _ := prepareConversationStartInProject(t, root, project.RootID, source, slug, "design")
			if result.State != "refused" || !strings.Contains(result.Detail, "has no submodule") {
				t.Fatalf("unexpected eligibility result: %+v", result)
			}
			runs, err := run.ScanPrefix(root, project.RootID+"/")
			if err != nil {
				t.Fatal(err)
			}
			if source == "new" && len(runs) != 0 || source == "idea" && (len(runs) != 1 || runs[0].ID != slug || runs[0].Workflow != "idea" || runs[0].Status != run.StatusInProgress) {
				t.Fatalf("refusal changed cabinet runs: %+v", runs)
			}
			if state, err := (&conversation.Store{Root: root}).Snapshot(); err != nil || len(state.Launches) != 0 {
				t.Fatalf("refusal created launch: %+v %v", state.Launches, err)
			}
		})
	}
}

func TestConversationStartUnavailableIdeasAreRefusedWithinReply(t *testing.T) {
	root := stageWorkspaceFixture(t)
	for _, status := range []string{run.StatusClosed, run.StatusPromoted} {
		if _, err := runopen.Open(root, "tele", run.Options{ID: status, Workflow: "idea", SeedDocs: map[string]string{"idea": "# Prior idea"}}); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(run.Dir("tele", status), "run.json")
		body, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		gittest.WriteAndCommit(t, root, path, strings.Replace(string(body), run.StatusInProgress, status, 1), "Set idea status")
	}
	store := &conversation.Store{Root: root}
	runsBefore, err := run.ScanPrefix(root, "tele/")
	if err != nil {
		t.Fatal(err)
	}
	opts := serveOptions(root, io.Discard)
	reply := make(chan error, 1)
	var c *conversation.Coordinator
	c, err = conversation.NewCoordinator(root, conversation.CoordinatorOptions{
		Catalog: opts.ConversationCatalog,
		Worker: func(ctx context.Context, x conversation.Execution, emit func(string, any) error) (result conversation.WorkerResult, err error) {
			defer func() { reply <- err }()
			if err := emit(conversation.Status, conversation.TurnStatus{State: "replying"}); err != nil {
				return result, err
			}
			var user conversation.OperatorMessage
			if err := json.Unmarshal(x.Turn.Events[0].Payload, &user); err != nil {
				return result, err
			}
			for _, tc := range []struct{ slug, detail string }{
				{"missing", "does not exist"},
				{run.StatusClosed, "already closed"},
				{run.StatusPromoted, "already promoted"},
				{"fix-it", "not an idea"},
			} {
				a := conversation.Action{
					ID: tc.slug, MessageID: user.MessageID, Kind: "start_run", Target: "tele/" + tc.slug,
					Arguments: contextRequest(t, map[string]string{"project": "tele", "slug": tc.slug, "source": "idea", "scope": "design"}),
				}
				outcome, err := c.Do(ctx, x.Generation, a)
				if err != nil || outcome.State != "refused" || !strings.Contains(outcome.Detail, tc.detail) || ctx.Err() != nil {
					return result, fmt.Errorf("promotion %s interrupted the worker: %+v %v (worker %v)", tc.slug, outcome, err, ctx.Err())
				}
			}
			return result, emit(conversation.Assistant, conversation.Message{ID: "reply", Text: "I can explain each unavailable idea."})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	turn, err := c.Submit("promote-ideas", "Please start these ideas.")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-reply:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reply did not continue after refused promotion")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		live, err := c.Read(turn.Reference.ID)
		if err != nil {
			t.Fatal(err)
		}
		if live.Sealed() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reply did not seal")
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Read(turn.Reference.ID)
	if err != nil || !saved.Sealed() || !strings.Contains(string(saved.Events[len(saved.Events)-1].Payload), `"completed"`) {
		t.Fatalf("reply did not complete: %+v %v", saved.Events, err)
	}
	if runs, err := run.ScanPrefix(root, "tele/"); err != nil || len(runs) != len(runsBefore) {
		t.Fatalf("refused promotion left a run: %v %v", runs, err)
	}
	if state, err := store.Snapshot(); err != nil || len(state.Launches) != 0 {
		t.Fatalf("refused promotion left a launch: %v %v", state.Launches, err)
	}
}
