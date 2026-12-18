package cli

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/runowner"
)

// unknownRexLaunch is a chat handoff dispatched through Rex whose server
// was replaced, so its outcome is unknown and it holds its target.
func unknownRexLaunch(t *testing.T, root string) conversation.Launch {
	t.Helper()
	result, _, origin := prepareConversationStart(t, root, "run", "fix-it", "design")
	if result.State != "launching" {
		t.Fatal(result)
	}
	store := &conversation.Store{Root: root}
	id := conversation.LaunchID(origin)
	var l conversation.Launch
	for _, e := range []conversation.LaunchEvent{
		{Kind: conversation.LaunchDispatching, Host: "rex", Instance: "I1", Session: "session:S"},
		{Kind: conversation.LaunchHostReceipt, Host: "rex", Job: "block:J"},
		{Kind: conversation.LaunchUnknown, Detail: "the Rex server that ran this job has been replaced; its exit cannot be observed and it will not be repeated"},
	} {
		e.At = time.Now().UTC()
		var err error
		if l, err = store.AppendLaunch(id, e); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

func recoveredOutcomes(t *testing.T, store *conversation.Store) []string {
	t.Helper()
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var outcomes []string
	for _, ref := range state.Turns {
		if ref.Kind != conversation.Recovery {
			continue
		}
		turn, err := store.Read(ref.ID)
		if err != nil {
			t.Fatal(err)
		}
		var link conversation.RecoveryMessage
		if err := json.Unmarshal(turn.Events[0].Payload, &link); err != nil {
			t.Fatal(err)
		}
		outcomes = append(outcomes, link.Action.ID+"="+link.Action.Outcome)
	}
	return outcomes
}

func resolveRex(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := runServeResolveRex(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestServeResolveRexRefusesWithoutItsGuards(t *testing.T) {
	root := stageWorkspaceFixture(t)
	l := unknownRexLaunch(t, root)
	through := strconv.Itoa(len(l.Events))
	const basis = "checked the run: nothing running; the pane is a restored shell"
	head := gittest.HeadSHA(t, root)
	unchanged := func(what string) {
		t.Helper()
		if gittest.HeadSHA(t, root) != head {
			t.Fatalf("%s changed the journal", what)
		}
	}

	for _, args := range [][]string{
		{"tele/fix-it", l.ID, "--through", through},
		{"tele/fix-it", l.ID, "--confirm-stopped", basis},
		{"tele/fix-it", l.ID, "--through", through, "--confirm-stopped", "  "},
		{"tele-fix-it", l.ID, "--through", through, "--confirm-stopped", basis},
		{"tele/fix-it", "--through", through, "--confirm-stopped", basis},
	} {
		if code, _, _ := resolveRex(args...); code != 2 {
			t.Fatalf("%q: exit %d, want usage", args, code)
		}
	}
	unchanged("usage errors")

	code, _, stderr := resolveRex("tele/fix-it", l.ID, "--through", strconv.Itoa(len(l.Events)-1), "--confirm-stopped", basis)
	if code != 1 || !strings.Contains(stderr, "moe run diagnose tele/fix-it") {
		t.Fatalf("stale sequence: %d %s", code, stderr)
	}
	unchanged("stale sequence")

	if code, _, _ := resolveRex("tele/other", l.ID, "--through", through, "--confirm-stopped", basis); code != 1 {
		t.Fatalf("wrong target accepted: %d", code)
	}
	unchanged("wrong target")

	serve, err := conversation.Acquire(root)
	if err != nil {
		t.Fatal(err)
	}
	code, _, stderr = resolveRex("tele/fix-it", l.ID, "--through", through, "--confirm-stopped", basis)
	serve.Close()
	if code != 1 || !strings.Contains(stderr, "needs serve stopped") {
		t.Fatalf("live serve: %d %s", code, stderr)
	}
	unchanged("live serve")

	owner, err := runowner.Acquire(root, "tele", "fix-it")
	if err != nil {
		t.Fatal(err)
	}
	code, _, stderr = resolveRex("tele/fix-it", l.ID, "--through", through, "--confirm-stopped", basis)
	_ = owner.Release()
	if code != 1 || !strings.Contains(stderr, "needs the run idle") {
		t.Fatalf("busy run: %d %s", code, stderr)
	}
	unchanged("busy run")

	gittest.Run(t, root, "branch", "session/tele/fix-it/held", "HEAD")
	code, _, stderr = resolveRex("tele/fix-it", l.ID, "--through", through, "--confirm-stopped", basis)
	if code != 1 || stderr == "" {
		t.Fatalf("reserved session: %d %s", code, stderr)
	}
	gittest.Run(t, root, "branch", "-D", "session/tele/fix-it/held")
	unchanged("reserved session")
}

func TestServeResolveRexStopsTheLaunchOnce(t *testing.T) {
	root := stageWorkspaceFixture(t)
	l := unknownRexLaunch(t, root)
	through := strconv.Itoa(len(l.Events))
	const basis = "checked the run: nothing running; the pane is a restored shell"
	if result, _, _ := prepareConversationStart(t, root, "run", "fix-it", "build"); result.State == "launching" {
		t.Fatal("unresolved launch did not hold its target")
	}

	code, stdout, stderr := resolveRex("tele/fix-it", l.ID, "--through", through, "--confirm-stopped", basis)
	if code != 0 || !strings.HasPrefix(stdout, "stopped, exit unknown: "+l.ID+": ") || !strings.Contains(stdout, "its exit is unknown: "+basis) {
		t.Fatalf("resolve: %d %q %s", code, stdout, stderr)
	}
	store := &conversation.Store{Root: root}
	got, err := store.ReadLaunch(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	last := got.Events[len(got.Events)-1]
	if !got.Settled() || last.Kind != conversation.LaunchStoppedUnconfirmed || last.ExitCode != nil || len(got.Events) != len(l.Events)+1 {
		t.Fatalf("stop recorded as %+v", got.Events)
	}
	for i := range l.Events {
		if got.Events[i].Kind != l.Events[i].Kind || got.Events[i].Detail != l.Events[i].Detail {
			t.Fatalf("earlier evidence edited: %+v", got.Events)
		}
	}
	head := gittest.HeadSHA(t, root)
	if code, stdout, _ := resolveRex("tele/fix-it", l.ID, "--through", through, "--confirm-stopped", basis); code != 0 || !strings.HasPrefix(stdout, "stopped, exit unknown: ") || gittest.HeadSHA(t, root) != head {
		t.Fatalf("exact retry was not a no-op: %d %q", code, stdout)
	}
	if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("resolve dirtied root: %s", status)
	}

	// The spent child never runs, and the target takes a separate launch.
	var out, errb bytes.Buffer
	if code := runConversationLaunch([]string{l.ID}, &out, &errb); code != 0 || !strings.Contains(out.String(), "launch already spent") || gittest.HeadSHA(t, root) != head {
		t.Fatalf("stopped launch executed: %d %s %s", code, out.String(), errb.String())
	}
	// Restart reconciles the sealed action once, to the final state.
	reconcileConversationLaunch(t, store)
	if outcomes := recoveredOutcomes(t, store); !slices.Contains(outcomes, "start="+conversation.LaunchStoppedState) {
		t.Fatalf("reconciled outcomes %q", outcomes)
	}
	settled := gittest.HeadSHA(t, root)
	reconcileConversationLaunch(t, store)
	if gittest.HeadSHA(t, root) != settled {
		t.Fatal("stopped launch reconciled twice")
	}
	if result, _, _ := prepareConversationStart(t, root, "run", "fix-it", "build"); result.State != "launching" {
		t.Fatalf("resolved target refused a separate launch: %+v", result)
	}
}
