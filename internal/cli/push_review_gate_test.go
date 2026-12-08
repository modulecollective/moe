package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/run"
)

const blockedPushReview = "# Review\n\n## Gate\n\n```json\n{\"status\":\"blocked\"}\n```\n"
const readyPushReview = "# Review\n\n## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n"

func (f *pushFixture) writeReviewGate(body string) {
	f.t.Helper()
	gittest.WriteAndCommit(f.t, f.root, run.ContentPath(f.projectID, f.runID, "review"), body,
		"work: update review\n\nMoE-Run: "+f.runID+"\nMoE-Document: review\n")
}

func TestPushReviewGateRoutes(t *testing.T) {
	for _, route := range []struct {
		name, ship, flag, blocked string
		merge                     bool
	}{
		{"standing merge", "merge", "", escalatedReviewCanvas, true},
		{"standing PR", "pr", "", blockedPushReview, false},
		{"explicit merge", "pr", "--merge", blockedPushReview, true},
		{"explicit PR", "merge", "--pr", escalatedReviewCanvas, false},
	} {
		t.Run(route.name, func(t *testing.T) {
			for _, blocked := range []bool{false, true} {
				name := "ready"
				if blocked {
					name = "blocked"
				}
				t.Run(name, func(t *testing.T) {
					f := routeFixture(t, route.ship)
					review := readyPushReview + "\n## Example\n\n````markdown\n" + blockedPushReview + "````\n"
					if blocked {
						review = route.blocked
					}
					f.writeReviewGate(review)

					mainBefore := f.originHead()
					refsBefore := gittest.Output(t, f.origin, "show-ref")
					journalBefore := gittest.HeadSHA(t, f.root)
					hookLog := filepath.Join(t.TempDir(), "pre-push.log")
					writeHookScript(t, f.root, f.projectID, "pre-push", "10-observe", fmt.Sprintf("#!/bin/sh\necho hook >> %q\n", hookLog))
					ghLog := filepath.Join(t.TempDir(), "gh.log")
					ghObserver := filepath.Join(t.TempDir(), "observe-gh")
					gittest.WriteFile(t, ghObserver, fmt.Sprintf("echo gh >> %q\n", ghLog))
					t.Setenv("MOE_FAKE_GH_HOOK", ghObserver)
					synthesis := 0
					synthesize := runStageSession
					runStageSession = func(p, r, doc string, opts stageSessionOpts, out, errs io.Writer) int {
						synthesis++
						return synthesize(p, r, doc, opts, out, errs)
					}

					id := f.projectID + "/" + f.runID
					args := []string{"sdlc", "push"}
					retry := "moe sdlc push --force"
					if route.flag != "" {
						args = append(args, route.flag)
						retry += " " + route.flag
					}
					retry += " " + id
					args = append(args, id)

					out, errs, code := f.runInRoot(args...)
					if blocked {
						if code != 1 || !strings.Contains(errs, "review is blocked for "+id) || !strings.Contains(errs, retry) {
							t.Fatalf("blocked push: exit=%d stdout=%q stderr=%q, want refusal with %q", code, out, errs, retry)
						}
						t.Logf("exit %d: %s", code, strings.TrimSpace(errs))
						if got := gittest.Output(t, f.origin, "show-ref"); got != refsBefore {
							t.Fatalf("blocked push changed remote refs:\nbefore: %s\nafter: %s", refsBefore, got)
						}
						if f.reloadRun().Status != run.StatusInProgress || gittest.HeadSHA(t, f.root) != journalBefore ||
							gittest.HeadSHA(t, f.clonePath) != f.tipSHA {
							t.Fatal("blocked push changed the run, journal, or sandbox HEAD")
						}
						if len(readLogLines(hookLog)) != 0 || len(readLogLines(ghLog)) != 0 || synthesis != 0 {
							t.Fatal("blocked push ran hooks, gh, or synthesis")
						}
						out, errs, code = f.runInRoot(append(args, "--force")...)
					}
					if code != 0 {
						t.Fatalf("ship: exit=%d stdout=%q stderr=%q", code, out, errs)
					}
					t.Logf("exit %d: %s", code, strings.TrimSpace(out))
					if len(readLogLines(hookLog)) != 1 {
						t.Fatal("shipment should run the pre-push hook once")
					}
					if route.merge {
						if f.reloadRun().Status != run.StatusMerged || f.originHead() != f.tipSHA ||
							push.MergedSHA(f.root, f.projectID, f.runID) != f.tipSHA {
							t.Fatal("merge should publish and record the run tip")
						}
						if f.originHasRef("refs/heads/"+f.branch) || synthesis != 0 {
							t.Fatal("merge should delete the remote run branch and skip synthesis")
						}
						return
					}

					const url = "https://github.com/owner/repo/pull/99"
					if f.reloadRun().Status != run.StatusPushed || f.originHead() != mainBefore ||
						gittest.Output(t, f.origin, "rev-parse", f.branch) != f.tipSHA ||
						push.TrailerValue(f.root, f.projectID, f.runID, "MoE-PR") != url ||
						synthesis != 1 || len(readLogLines(ghLog)) == 0 {
						t.Fatal("PR route should synthesize, publish and record the run tip")
					}

					if blocked && route.flag == "--pr" {
						newTip := gittest.WriteAndCommit(t, f.clonePath, "feature.txt", "followup\n", "Update feature")
						out, errs, code := f.runInRoot(args...)
						if code != 1 || !strings.Contains(errs, retry) {
							t.Fatalf("unforced PR update: exit=%d stdout=%q stderr=%q", code, out, errs)
						}
						if f.reloadRun().Status != run.StatusPushed || gittest.Output(t, f.origin, "rev-parse", f.branch) != f.tipSHA {
							t.Fatal("unforced PR update changed the run status or published head")
						}

						f.writeReviewGate(readyPushReview)
						fakeGhExistingPR(t, url)
						out, errs, code = f.runInRoot(args...)
						if code != 0 || !strings.Contains(out, "existing PR: "+url) ||
							gittest.Output(t, f.origin, "rev-parse", f.branch) != newTip {
							t.Fatalf("ready review should admit a same-PR update: exit=%d stdout=%q stderr=%q", code, out, errs)
						}
						t.Logf("unforced update kept the first tip while blocked and published the new tip after review became ready")
					}
				})
			}
		})
	}
}

func TestPushReviewGateCompatibility(t *testing.T) {
	for _, tc := range []struct{ name, review string }{
		{"absent canvas", ""},
		{"missing gate", "# Review\n\nGate-less review\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := routeFixture(t, "merge")
			if tc.review != "" {
				f.writeReviewGate(tc.review)
			}
			out, errs, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
			if code != 0 || f.originHead() != f.tipSHA {
				t.Fatalf("compatible direct push: exit=%d stdout=%q stderr=%q", code, out, errs)
			}
		})
	}
}

func TestPushRejectsMalformedReviewGate(t *testing.T) {
	for _, tc := range []struct{ name, gate string }{
		{"malformed JSON", "{"},
		{"unknown status", `{"status":"legacy"}`},
		{"misspelled key", `{"status":"ready","sevres":"tele/missing-intent"}`},
		{"duplicate status", `{"status":"blocked","status":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := routeFixture(t, "merge")
			f.writeReviewGate(reviewCanvas(tc.gate) + "\n" + readyPushReview)
			origin := f.originHead()
			head := gittest.HeadSHA(t, f.root)
			for _, flags := range [][]string{nil, {"--force"}} {
				args := append([]string{"sdlc", "push", f.projectID + "/" + f.runID}, flags...)
				out, errs, code := f.runInRoot(args...)
				t.Logf("moe %v: exit %d: %s%s", args, code, out, errs)
				if code != 1 || !strings.Contains(errs, "invalid review gate") ||
					f.originHead() != origin || gittest.HeadSHA(t, f.root) != head || f.reloadRun().Status != run.StatusInProgress {
					t.Fatal("malformed review did not refuse publication")
				}
			}
		})
	}
}

func TestPushReviewGateReadError(t *testing.T) {
	f := routeFixture(t, "merge")
	mainBefore := f.originHead()
	path := filepath.Join(f.root, run.ContentPath(f.projectID, f.runID, "review"))
	// A directory gives a deterministic read error even when run as root.
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	_, readErr := os.ReadFile(path)
	var pathErr *os.PathError
	if !errors.As(readErr, &pathErr) || errors.Is(readErr, os.ErrNotExist) {
		t.Fatalf("fixture review read: %v", readErr)
	}
	args := []string{"sdlc", "push", f.projectID + "/" + f.runID}
	for _, extra := range [][]string{nil, {"--force"}} {
		out, errs, code := f.runInRoot(append(args, extra...)...)
		if code != 1 || !strings.Contains(errs, "read review canvas") || !strings.Contains(errs, readErr.Error()) {
			t.Fatalf("review read error with %v: exit=%d stdout=%q stderr=%q", extra, code, out, errs)
		}
		t.Logf("exit %d with %v: %s", code, extra, strings.TrimSpace(errs))
	}
	if f.reloadRun().Status != run.StatusInProgress || f.originHead() != mainBefore || f.originHasRef("refs/heads/"+f.branch) {
		t.Fatal("unreadable review changed run status or published refs")
	}
}
