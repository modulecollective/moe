package cli

import (
	"bytes"
	"errors"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
)

// A refused skip names skip, once, and the CLI's stderr line and the
// registered chore_skip result's Detail carry the same text. The linked
// run's slug differs from the chore name, so the advice must quote the
// actual run id rather than the chore key.
func TestChoreSkipRefusalNamesSkip(t *testing.T) {
	root := seedChoreRoot(t)
	// A prior run holds the chore's slug, so the chore's own open takes
	// a date-suffixed id.
	if _, err := run.New(root, "moe", run.Options{ID: "readme-refresh", Workflow: "sdlc"}); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	md, code := openDueChore(root, "moe", "readme-refresh", false, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("open = %d; stderr=%s", code, stderr.String())
	}
	if md.ID == "readme-refresh" || choreOpenRun(t, root, "readme-refresh") != md.ID {
		t.Fatalf("linked run %q should differ from the chore name and be the chore's open run", md.ID)
	}
	catalog := mustCommandCatalog(root)

	for _, tc := range []struct {
		name, chore, want string
		sentinel          error
	}{
		{"open run", "readme-refresh", "chore skip: moe/readme-refresh has open run moe/" + md.ID + " — close it instead", chore.ErrNotOpenable},
		{"missing", "missing", "chore skip: moe/missing not found", chore.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := gittest.HeadSHA(t, root)

			err := skipChore(root, "moe", tc.chore, nil, false)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("skipChore error = %v, want %q", err, tc.want)
			}
			if !errors.Is(err, tc.sentinel) || !refusal.Is(err) {
				t.Fatalf("skip error lost its sentinel or refusal mark: %v", err)
			}
			if tc.sentinel == chore.ErrNotOpenable {
				if _, ok := errors.AsType[*choreNotOpenableError](err); !ok {
					t.Fatalf("skip error lost *choreNotOpenableError: %v", err)
				}
			}

			stdout.Reset()
			stderr.Reset()
			if code := runChoreSkip([]string{"moe/" + tc.chore}, &stdout, &stderr); code != 1 {
				t.Fatalf("runChoreSkip = %d, want 1", code)
			}
			if stdout.Len() != 0 || stderr.String() != tc.want+"\n" {
				t.Fatalf("CLI stdout %q stderr %q, want stderr %q", stdout.String(), stderr.String(), tc.want+"\n")
			}

			a := conversation.Action{Kind: "chore_skip", Target: "moe/" + tc.chore, Arguments: contextRequest(t, choreTargetRequest{"moe", tc.chore})}
			origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "msg", Action: "skip-" + tc.chore}
			got, err := testTool(catalog, a.Kind).Apply(t.Context(), a, origin)
			if err != nil || got.State != "refused" || got.Detail != tc.want {
				t.Fatalf("chat skip = %+v %v, want refused with Detail %q", got, err, tc.want)
			}
			if after := gittest.HeadSHA(t, root); after != head {
				t.Fatalf("refused skip moved HEAD %s -> %s", head, after)
			}
		})
	}
}

// The open guards keep their own verb: the second open and the missing
// chore still read `chore open: …`, and the typed errors stay reachable
// for the docket ride's silent skip.
func TestChoreOpenRefusalKeepsOpenPrefix(t *testing.T) {
	root := seedChoreRoot(t)
	var stdout, stderr bytes.Buffer
	md, code := openDueChore(root, "moe", "readme-refresh", false, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("open = %d; stderr=%s", code, stderr.String())
	}
	for _, tc := range []struct {
		name, chore, want string
		force             bool
		sentinel          error
	}{
		{"second open", "readme-refresh", "chore open: moe/readme-refresh already has open run moe/" + md.ID, false, chore.ErrNotOpenable},
		{"second open --now", "readme-refresh", "chore open: moe/readme-refresh already has open run moe/" + md.ID, true, chore.ErrNotOpenable},
		{"missing", "missing", "chore open: moe/missing not found", false, chore.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout.Reset()
			stderr.Reset()
			if _, code := openDueChore(root, "moe", tc.chore, tc.force, &stdout, &stderr); code != 1 {
				t.Fatalf("open = %d, want 1", code)
			}
			if stdout.Len() != 0 || stderr.String() != tc.want+"\n" {
				t.Fatalf("stdout %q stderr %q, want %q", stdout.String(), stderr.String(), tc.want+"\n")
			}
			mode := choreOpenNormal
			if tc.force {
				mode = choreOpenForced
			}
			_, err := openChoreInProcess(root, "moe", tc.chore, mode)
			if !errors.Is(err, tc.sentinel) || !refusal.Is(err) {
				t.Fatalf("open error lost its sentinel or refusal mark: %v", err)
			}
			if _, ok := errors.AsType[*choreNotOpenableError](err); ok != (tc.sentinel == chore.ErrNotOpenable) {
				t.Fatalf("*choreNotOpenableError match = %v for %v", ok, err)
			}
		})
	}
}
