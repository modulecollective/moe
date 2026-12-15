package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// TestFollowupClaimSlugsGenericRule: a past-tense filing claim with a
// backticked slug is a claim; instruction prose that merely names the
// mechanism is not. The verb gate is the whole precision story here —
// the word "followup" appears in every stage fragment.
func TestFollowupClaimSlugsGenericRule(t *testing.T) {
	cases := []struct {
		name string
		line string
		want []string
	}{
		{"past-tense claim", "Filed as followup `pulse-tail-stale-binary`.", []string{"pulse-tail-stale-binary"}},
		{"hyphenated spelling", "Left a follow-up `fix-the-thing` for this.", []string{"fix-the-thing"}},
		{"cross-project claim", "Filed followup `claudia/inherit-nginx`.", []string{"claudia/inherit-nginx"}},
		{"two on a line", "Filed followups `one-thing` and `two-thing`.", []string{"one-thing", "two-thing"}},
		{"instruction prose", "Leave a followup via the `moe-bureaucracy` skill.", nil},
		{"no slug", "Filed a followup for the stale-binary case.", nil},
		{"verb without followup", "Filed the `some-run` design.", nil},
		{"single-word backtick", "Filed a followup after running `vet`.", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := followupClaimSlugs([]byte("# Doc\n\n" + tc.line + "\n"))
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestUnverifiedFollowupClaims is the end-to-end predicate: a claim is
// clean when the slug names a run that exists — an idea the turn opened
// is one; only a slug found nowhere is reported.
func TestUnverifiedFollowupClaims(t *testing.T) {
	root := newTestBureaucracy(t)
	trailerstest.WriteRun(t, root, "moe", "existing-run-2026-07-18", "sdlc", run.StatusClosed, time.Now().Local(), nil)
	trailerstest.WriteRun(t, root, "moe", "opened-idea", "idea", run.StatusInProgress, time.Now().Local(), nil)
	trailerstest.WriteRun(t, root, "moe", "the-run", "sdlc", run.StatusInProgress, time.Now().Local(), map[string]string{
		"design": "# Design\n\nFiled as followup `never-filed-thing`.\n" +
			"Filed as followup `opened-idea`.\n" +
			"Filed as followup `existing-run`.\n",
		"review": "# Review\n\nnothing claimed here\n",
	})

	md, err := run.Load(root, "moe", "the-run")
	if err != nil {
		t.Fatal(err)
	}
	got := unverifiedFollowupClaims(root, md)
	if want := []string{"never-filed-thing"}; strings.Join(got["design"], ",") != strings.Join(want, ",") {
		t.Errorf("design claims: got %v, want %v", got["design"], want)
	}
	if len(got["review"]) != 0 {
		t.Errorf("review doc reported %v, want nothing", got["review"])
	}
}

// TestWarnUnverifiedFollowupClaimsIsAdvisory pins the output shape and
// the warn-only posture: the message names the doc and the slug, and it
// goes to stderr rather than becoming an error.
func TestWarnUnverifiedFollowupClaimsIsAdvisory(t *testing.T) {
	root := newTestBureaucracy(t)
	trailerstest.WriteRun(t, root, "moe", "the-run", "sdlc", run.StatusInProgress, time.Now().Local(), map[string]string{
		"design": "# Design\n\nFiled as followup `never-filed-thing`.\n",
	})

	md, err := run.Load(root, "moe", "the-run")
	if err != nil {
		t.Fatal(err)
	}
	var errb bytes.Buffer
	warnUnverifiedFollowupClaims(root, md, &errb)
	if !strings.Contains(errb.String(), "canvas design claims followup `never-filed-thing` that was never filed") {
		t.Errorf("stderr=%q, want the claim warning", errb.String())
	}
}
