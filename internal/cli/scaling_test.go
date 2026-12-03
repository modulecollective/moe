package cli

import (
	"github.com/modulecollective/moe/internal/docket"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/session"
)

func TestRepairClaimAllowsOtherRunAndExcludesOnlyOwnReservation(t *testing.T) {
	for _, kind := range []string{"other-run", "same-run", "own-reservation", "own-plus-other-document"} {
		t.Run(kind, func(t *testing.T) {
			root, pr := pushedRepairFixture(t)
			own, err := session.Open(root, "moe", "fix-ci", "build")
			if err != nil {
				t.Fatal(err)
			}
			reserved := own
			switch kind {
			case "other-run":
				seedRun(t, root, "moe", "human", "sdlc", run.StatusInProgress, time.Now(), nil)
				human, err := session.Open(root, "moe", "human", "design")
				if err != nil {
					t.Fatal(err)
				}
				stop, err := session.Hold(human, false)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(stop)
			case "same-run":
				reserved = nil
			case "own-plus-other-document":
				if _, err := session.Open(root, "moe", "fix-ci", "design"); err != nil {
					t.Fatal(err)
				}
			}
			var claimErr error
			if reserved == nil {
				_, claimErr = claimCIRepair(root, pr)
			} else {
				_, claimErr = claimCIRepair(root, pr, reserved)
			}
			wantHold := kind == "same-run" || kind == "own-plus-other-document"
			if wantHold {
				if claimErr == nil || !strings.Contains(claimErr.Error(), "open session") {
					t.Fatalf("same-run hold lost: %v", claimErr)
				}
			} else if claimErr != nil {
				t.Fatalf("eligible repair held: %v", claimErr)
			}
		})
	}
}

// TestKickFloorOwnerHoldFromSessionWorktree is the survey's shape: its
// scan is rooted at the pulse's session worktree, which has no .moe/ of
// its own, so the owner probe must read the guard under sc.local, the
// canonical root.
func TestKickFloorOwnerHoldFromSessionWorktree(t *testing.T) {
	root, _ := nextFixture(t)
	a := groomFixture(t, root, "between-stages", "elsewhere")["between-stages"]
	key := "moe/" + a
	docketRuns(t, root, key)
	pulseSess, err := session.Open(root, "moe", "elsewhere", "design")
	if err != nil {
		t.Fatal(err)
	}
	owner := holdElsewhere(t, root, "moe", a)

	// Negative control: left at its default, local is the worktree, and
	// the guard reads as free.
	sc := mustBoardScan(t, pulseSess.WorktreePath)
	if hold := kickFloorHold(sc.root, key, sc); strings.Contains(hold, "owned") {
		t.Fatalf("worktree scan without a canonical local root saw the owner: %s", hold)
	}

	sc.local = root
	if hold := kickFloorHold(sc.root, key, sc); !strings.Contains(hold, "owned by an active moe invocation") {
		t.Fatalf("owner held under the canonical root shows no hold from the worktree scan: %q", hold)
	}
	if w := walkDocket(sc, []docket.Entry{{Project: "moe", Slug: a}}, nil); w.Items[0].State != docketRiding {
		t.Fatalf("the docket does not read the owned run as riding: %+v", w.Items)
	}

	if err := owner.Release(); err != nil {
		t.Fatal(err)
	}
	if hold := kickFloorHold(sc.root, key, sc); hold != "" {
		t.Fatalf("hold survived the owner's release: %q", hold)
	}
}
