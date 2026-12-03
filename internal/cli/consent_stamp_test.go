package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/run"
)

// unmarkedIn returns the subjects of the project-scoped commits in
// base..tip that machineAuthored reads as the operator's. It is the
// gate's own predicate, asked one commit at a time so a failure names
// what went unstamped instead of just saying "something did".
func unmarkedIn(t *testing.T, root, projectID, base, tip string) []string {
	t.Helper()
	out, err := git.Output(root, "log", base+".."+tip, "--format=%x00%B", "--", "projects/"+projectID)
	if err != nil {
		t.Fatalf("git log %s..%s: %v", base, tip, err)
	}
	var unmarked []string
	for body := range strings.SplitSeq(out, "\x00") {
		if strings.TrimSpace(body) == "" {
			continue
		}
		if machineAuthored(body) {
			continue
		}
		subject, _, _ := strings.Cut(strings.TrimSpace(body), "\n")
		unmarked = append(unmarked, subject)
	}
	return unmarked
}

// commitsIn counts the project-scoped commits in base..tip, so a test
// asserting "nothing in the range is unmarked" can also prove the range
// wasn't empty.
func commitsIn(t *testing.T, root, projectID, base, tip string) int {
	t.Helper()
	out, err := git.Output(root, "log", base+".."+tip, "--format=%H", "--", "projects/"+projectID)
	if err != nil {
		t.Fatalf("git log %s..%s: %v", base, tip, err)
	}
	return len(strings.Fields(out))
}

// pendingNoteText is the operator note the fixture below leaves pending
// on the idea. Distinctive enough to find in a rendered prompt.
const pendingNoteText = "Prefer the mechanical fix over the clever one."

// promotedRunID returns the id of the sdlc run the sweep promoted — the
// one sdlc run in the project that isn't the hand-built source.
func promotedRunID(t *testing.T, root, sourceID string) string {
	t.Helper()
	mds, err := run.Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, md := range mds {
		if md.Project == "moe" && md.Workflow == "sdlc" && md.ID != sourceID {
			found = append(found, md.ID)
		}
	}
	if len(found) != 1 {
		t.Fatalf("sdlc runs besides %s = %v, want exactly the promoted one", sourceID, found)
	}
	return found[0]
}

// TestStageCommitsStampConsentOnlyInsideAWalk pins both halves of the
// stamp rule at the emit sites a ride passes through on every hop.
// Inside a walk the commit carries the ride level; outside one the
// message is byte-identical to what it was before the stamp landed,
// which is what keeps an operator's own `moe sdlc code` out of the
// machine-marked set.
func TestStageCommitsStampConsentOnlyInsideAWalk(t *testing.T) {
	for _, tc := range []struct {
		name string
		ride bool
		want string
	}{
		{name: "operator", ride: false},
		{name: "walk", ride: true, want: "MoE-Consent: dynamic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newTestBureaucracy(t)
			md := &run.Metadata{ID: "stamp-me", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress,
				Documents: map[string]*run.Document{}}
			if _, _, err := ensureClaudeDocument(root, md, "design"); err != nil {
				t.Fatal(err)
			}
			if err := run.Save(root, md); err != nil {
				t.Fatal(err)
			}
			if tc.ride {
				t.Cleanup(withRideMode(rideDynamic))
			}

			check := func(what string) {
				t.Helper()
				body := gitLogFormat(t, root, 1, "HEAD", "%B")
				switch {
				case tc.want == "" && strings.Contains(body, "MoE-Consent:"):
					t.Errorf("%s outside a walk carries a consent trailer:\n%s", what, body)
				case tc.want != "" && !strings.Contains(body, tc.want):
					t.Errorf("%s inside a walk is missing %q:\n%s", what, tc.want, body)
				}
			}

			if err := commitSessionStart(root, md, "design", md.Documents["design"].Sessions["claude"]); err != nil {
				t.Fatal(err)
			}
			check("work: start session for design")

			canvas := filepath.Join(root, run.ContentPath("tele", "stamp-me", "design"))
			if err := os.WriteFile(canvas, []byte(readyDesign), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := commitTurn(root, md, "design", "claude", 0); err != nil {
				t.Fatal(err)
			}
			check("work: update design")

			if err := commitAdvance(root, md, "design"); err != nil {
				t.Fatal(err)
			}
			check("advance: design")
		})
	}
}

// TestCloseStampsConsentOnlyInsideAWalk is the same pin for a close,
// which is more than one commit: enterTerminal harvests follow-ups
// first, so an `Open run` per filed idea lands beside the close itself.
// The whole close is one act, so the range it leaves behind is asserted
// whole rather than one HEAD body — that is also the shape the gate
// reads it in.
func TestCloseStampsConsentOnlyInsideAWalk(t *testing.T) {
	for _, tc := range []struct {
		name string
		ride bool
	}{
		{name: "operator"},
		{name: "walk", ride: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := seedCloseFixture(t, "tele", "close-me", "sdlc", run.StatusInProgress)
			t.Setenv("MOE_HOME", root)
			t.Setenv("NO_COLOR", "1")
			writeFollowups(t, root, "tele", "close-me", "- [ ] `harvested-fix` — Something the stage spotted\n")
			if err := run.StageAndCommit(root, "test: file a follow-up", run.FollowupsPath("tele", "close-me")); err != nil {
				t.Fatal(err)
			}
			reg, ok := lookupCloseRegistration("sdlc")
			if !ok {
				t.Fatal("sdlc has no registered close")
			}
			base, err := git.HEAD(root)
			if err != nil {
				t.Fatal(err)
			}
			if tc.ride {
				t.Cleanup(withRideMode(rideDynamic))
			}
			var errb bytes.Buffer
			if err := closeRunInProcess(root, "sdlc", reg.subject, reg.cleanup,
				"tele", "close-me", &errb); err != nil {
				t.Fatalf("close: %v stderr=%q", err, errb.String())
			}
			tip, err := git.HEAD(root)
			if err != nil {
				t.Fatal(err)
			}
			// The close commit plus the harvested idea's open — if the
			// harvest didn't run, the assertions below prove much less.
			n := commitsIn(t, root, "tele", base, tip)
			if n < 2 {
				t.Fatalf("close landed %d project commits, want the close plus the harvested idea's open", n)
			}
			unmarked := unmarkedIn(t, root, "tele", base, tip)
			if tc.ride && len(unmarked) != 0 {
				t.Errorf("a ride's close left commits the gate reads as the operator's:\n  %s",
					strings.Join(unmarked, "\n  "))
			}
			if !tc.ride && len(unmarked) != n {
				t.Errorf("an operator close stamped %d of %d commits as machine-authored; "+
					"outside a walk the messages must be byte-identical to before the stamp landed", n-len(unmarked), n)
			}
		})
	}
}
