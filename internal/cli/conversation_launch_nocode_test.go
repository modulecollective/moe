package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
)

// A child that starts after its Rex job's exit without a code was recorded
// — the original died before claiming it — finds the launch spent and
// does nothing: no owner, no claim, no stage.
func TestConversationLaunchDelayedChildSeesExitWithoutCodeAsSpent(t *testing.T) {
	root := stageWorkspaceFixture(t)
	result, _, origin := prepareConversationStart(t, root, "run", "fix-it", "design")
	if result.State != "launching" {
		t.Fatalf("preparation: %+v", result)
	}
	id := conversation.LaunchID(origin)
	store := &conversation.Store{Root: root}
	for _, e := range []conversation.LaunchEvent{
		{Kind: conversation.LaunchDispatching, Host: "rex", Instance: "I1", Session: "session:S"},
		{Kind: conversation.LaunchHostReceipt, Host: "rex", Job: "block:J"},
		{Kind: conversation.LaunchExitedWithoutCode, Detail: "Rex job exited without a code: signal: killed"},
	} {
		e.At = time.Now().UTC()
		if _, err := store.AppendLaunch(id, e); err != nil {
			t.Fatal(err)
		}
	}
	calls := conversationLaunchBackend(t, root, id)
	head := gittest.HeadSHA(t, root)
	var out, errb bytes.Buffer
	if code := runConversationLaunch([]string{id}, &out, &errb); code != 0 || !strings.Contains(out.String(), "launch already spent; no execution repeated") {
		t.Fatalf("delayed child: exit %d\n%s\n%s", code, out.String(), errb.String())
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("delayed child changed the journal")
	}
	if body, err := os.ReadFile(calls); err == nil && len(bytes.TrimSpace(body)) != 0 {
		t.Fatalf("delayed child ran a stage: %q", body)
	}
	l, err := store.ReadLaunch(id)
	if err != nil || l.Report().State != "failed" || launchHas(l, conversation.LaunchClaimed) {
		t.Fatalf("launch after the delayed child: %+v %v", l.Report(), err)
	}
}
