package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/serve"
)

// An unmigrated docket.txt stands the heartbeat tick and `docket ride`
// down before any bookkeeping, a due chore included, so nothing reads it
// as an empty docket. `moe docket migrate` then converts it in one commit
// and the ordinary paths read the converted docket.
func TestLegacyDocketStandsTheTickAndRideDown(t *testing.T) {
	root := seedChoreRoot(t)
	if !choreDue(t, root, "readme-refresh") {
		t.Fatal("fixture chore is not due")
	}
	gittest.WriteAndCommit(t, root, docket.LegacyFileName, "moe/a\n\nmoe/b\n", "old docket")
	head := gittest.HeadSHA(t, root)

	got := dueDecisions(t, newHeartbeatGate(root), 0)
	if len(got) != 1 || got[0].Project != serve.DocketSubject || !got[0].Held || !strings.Contains(got[0].Reason, "moe docket migrate") {
		t.Fatalf("tick with docket.txt: %+v", got)
	}

	var out bytes.Buffer
	if code := Run([]string{"docket", "ride"}, &out, &out); code != 1 || !strings.Contains(out.String(), "moe docket migrate") {
		t.Fatalf("ride with docket.txt: exit %d\n%s", code, &out)
	}
	for _, args := range [][]string{{"docket", "list"}, {"docket", "add", "moe/c"}, {"backlog", "list"}} {
		out.Reset()
		if code := Run(args, &out, &out); code == 0 || !strings.Contains(out.String(), "moe docket migrate") {
			t.Errorf("%v with docket.txt: exit %d\n%s", args, code, &out)
		}
	}
	if now := gittest.HeadSHA(t, root); now != head {
		t.Fatalf("a refused path committed:\n%s", gittest.Output(t, root, "log", "--oneline", head+"..HEAD"))
	}
	if !choreDue(t, root, "readme-refresh") {
		t.Fatal("the chore was opened while the docket was unmigrated")
	}

	out.Reset()
	if code := Run([]string{"docket", "migrate"}, &out, &out); code != 0 {
		t.Fatalf("migrate: exit %d\n%s", code, &out)
	}
	if n := gittest.Output(t, root, "rev-list", "--count", head+"..HEAD"); n != "1" {
		t.Fatalf("migrate made %s commits", n)
	}
	if _, err := os.Stat(filepath.Join(root, docket.LegacyFileName)); !os.IsNotExist(err) {
		t.Fatalf("docket.txt still present: %v", err)
	}
	if d, err := docket.Read(root); err != nil || string(d.Body) != "- moe/a\n- moe/b\n" {
		t.Fatalf("migrated docket = %q (%v)", d.Body, err)
	}
	out.Reset()
	if code := Run([]string{"docket", "migrate"}, &out, &out); code != 0 || gittest.Output(t, root, "rev-list", "--count", head+"..HEAD") != "1" {
		t.Fatalf("a second migrate is not a no-op: exit %d\n%s", code, &out)
	}
	for _, d := range dueDecisions(t, newHeartbeatGate(root), 0) {
		if strings.Contains(d.Reason, "moe docket migrate") {
			t.Fatalf("tick still stands down after migrate: %+v", d)
		}
	}
}
