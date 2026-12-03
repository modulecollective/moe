//go:build linux

package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/clonereclaim"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runowner"
)

func TestCloneGCTerminalDiscardsLocalContents(t *testing.T) {
	for _, status := range []string{run.StatusMerged, run.StatusClosed} {
		for _, kind := range []string{"tracked", "untracked", "ignored", "stash", "history", "dangling"} {
			t.Run(status+"/"+kind, func(t *testing.T) {
				root, path := gcFixture(t, status, time.Now().UTC().Add(-time.Hour))
				switch kind {
				case "tracked", "stash", "history":
					gittest.WriteAndCommit(t, path, "tracked", "unique local commit\n", "local history")
					writeFile(t, filepath.Join(path, "tracked"), "uncommitted local edits\n")
					if kind == "stash" {
						gittest.Run(t, path, "stash", "push")
					}
					if kind == "history" {
						gittest.Run(t, path, "reset", "--hard", "origin/main")
					}
				case "untracked", "ignored", "dangling":
					writeFile(t, filepath.Join(path, "output"), "local output\n")
					if kind == "ignored" {
						writeFile(t, filepath.Join(path, ".git", "info", "exclude"), "output\n")
					}
					if kind == "dangling" {
						gittest.Run(t, path, "hash-object", "-w", "output")
						if err := os.Remove(filepath.Join(path, "output")); err != nil {
							t.Fatal(err)
						}
					}
				}
				head := gittest.HeadSHA(t, root)
				index, err := os.ReadFile(filepath.Join(path, ".git", "index"))
				if err != nil {
					t.Fatal(err)
				}
				for _, apply := range []bool{false, true} {
					args := []string{"tele/finish"}
					if apply {
						args = append(args, "--apply")
					}
					report, code := gcReport(t, args...)
					result := report.Candidates[0]
					want := "eligible"
					if apply {
						want = "removed"
					}
					if code != 0 || result.Outcome != want {
						t.Fatalf("apply=%t: %d %+v", apply, code, result)
					}
					if result.Reason != status+"_disposable" {
						t.Fatalf("terminal reason: %+v", result)
					}
					if !apply {
						after, err := os.ReadFile(filepath.Join(path, ".git", "index"))
						if err != nil || string(after) != string(index) {
							t.Fatal("inspection changed index", err)
						}
					} else {
						if _, err := os.Stat(path); !os.IsNotExist(err) {
							t.Fatal("terminal clone survives", err)
						}
						if _, err := os.Stat(result.Receipt); err != nil {
							t.Fatal("receipt lost", err)
						}
					}
				}
				if gittest.HeadSHA(t, root) != head {
					t.Fatal("GC changed journal")
				}
			})
		}
	}
}

func TestCloneGCTerminalDisposesLargeFiles(t *testing.T) {
	for _, status := range []string{run.StatusMerged, run.StatusClosed} {
		t.Run(status, func(t *testing.T) {
			root, path := gcFixture(t, status, time.Now().UTC().Add(-time.Hour))
			source := filepath.Join(root, "projects", "tele", "src")
			gittest.WriteAndCommit(t, source, "large", "small retained blob\n", "tracked seed")
			gittest.Run(t, path, "fetch", "origin")
			gittest.Run(t, path, "reset", "--hard", "origin/main")
			if err := os.Truncate(filepath.Join(path, "large"), (1<<30)+1); err != nil {
				t.Fatal(err)
			}
			for _, apply := range []bool{false, true} {
				args := []string{"tele/finish"}
				want := "eligible"
				if apply {
					args = append(args, "--apply")
					want = "removed"
				}
				report, code := gcReport(t, args...)
				result := report.Candidates[0]
				if code != 0 || result.Outcome != want || result.Reason != status+"_disposable" {
					t.Fatalf("large terminal clone: %d %+v", code, result)
				}
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("large clone survives", err)
			}
		})
	}
}

func TestCloneGCDisposesLargeTreeWithoutInventory(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason string
		age                  time.Duration
	}{
		{"merged", run.StatusMerged, "merged_disposable", time.Hour},
		{"fresh-closed", run.StatusClosed, "closed_disposable", time.Minute},
		{"fresh-promoted", run.StatusPromoted, "promoted_disposable", time.Minute},
		{"old-closed", run.StatusClosed, "closed_disposable", 30 * 24 * time.Hour},
		{"old-promoted", run.StatusPromoted, "promoted_disposable", 30 * 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, path := gcFixture(t, run.StatusInProgress, time.Now().UTC())
			parent := installCloseResourceHooks(t, root, "tele")
			script := filepath.Join(root, "projects", "tele", "hooks", devEnvTeardownDirRel, "10-resources.sh")
			body, err := os.ReadFile(script)
			if err != nil {
				t.Fatal(err)
			}
			// Pause the transaction through a retryable hook failure so the watch
			// can distinguish inventory from the actual deletion.
			writeFile(t, script, strings.Replace(string(body), "set -eu\n", `set -eu
if [ ! -e "$TEST_CLOSE_PARENT/entered" ]; then
  touch "$TEST_CLOSE_PARENT/entered"
  exit 19
fi
`, 1))
			gittest.Run(t, root, "add", script)
			gittest.Commit(t, root, "exercise pre-teardown inspection")
			resources := allocateCloseResources(t, root, "tele", "finish")
			commitGCState(t, root, tc.status, time.Now().UTC().Add(-tc.age))

			large := seedIgnoredDependencies(t, path)
			gittest.Run(t, path, "init", "nested")
			gittest.Run(t, path, "init", "--bare", "nested-bare.git")
			if err := syscall.Mkfifo(filepath.Join(path, "pipe"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(resources.sibling, filepath.Join(path, "outside")); err != nil {
				t.Fatal(err)
			}
			fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(fd)
			if _, err := syscall.InotifyAddWatch(fd, large, syscall.IN_OPEN|syscall.IN_ACCESS); err != nil {
				t.Fatal(err)
			}
			events := make([]byte, 4096)
			assertUnopened := func(phase string) {
				t.Helper()
				if n, err := syscall.Read(fd, events); err != syscall.EAGAIN {
					t.Fatalf("%s opened the interior directory: %d bytes, %v", phase, n, err)
				}
			}
			report, code := gcReport(t, "tele/finish")
			result := report.Candidates[0]
			if code != 0 || result.Outcome != "eligible" || result.Reason != tc.reason {
				t.Fatalf("inspect: %d %+v", code, result)
			}
			assertUnopened("inspect")
			resources.assertRetained(t)
			var output strings.Builder
			if code := Run([]string{"clone", "gc", "tele/finish"}, &output, &output); code != 0 ||
				!strings.Contains(output.String(), "tele/finish: eligible ("+tc.reason+")") {
				t.Fatalf("text inspect: %d %s", code, &output)
			}
			assertUnopened("text inspect")
			report, code = gcReport(t, "--apply", "tele/finish")
			if code != 1 || report.Candidates[0].Reason != "teardown_failed" {
				t.Fatalf("first apply: %d %+v", code, report)
			}
			if _, err := os.Stat(filepath.Join(parent, "entered")); err != nil {
				t.Fatal("apply never reached teardown", err)
			}
			assertUnopened("pre-teardown apply")
			resources.assertRetained(t)
			report, code = gcReport(t, "--apply", "tele/finish")
			if code != 0 || report.Candidates[0].Outcome != "removed" || report.Candidates[0].Reason != tc.reason {
				t.Fatalf("retry: %d %+v", code, report)
			}
			resources.assertReleased(t)
			paths, err := filepath.Glob(filepath.Join(report.Candidates[0].Receipt, "disposals", "*", "removal-authorized.json"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("expected one authorized attempt: %v %v", paths, err)
			}
			body, err = os.ReadFile(paths[0])
			if err != nil {
				t.Fatal(err)
			}
			var auth struct {
				Inventory json.RawMessage
			}
			if err := json.Unmarshal(body, &auth); err != nil || string(auth.Inventory) != "[]" {
				t.Fatalf("expected an empty authorized inventory: %s %v", body, err)
			}
			t.Logf("moe clone gc tele/finish: %s", strings.TrimSpace(output.String()))
			t.Logf("moe clone gc --json --apply tele/finish: first exit 1 (teardown_failed), retry exit %d: removed (%s), authorization inventory %s", code, tc.reason, auth.Inventory)
		})
	}
}

func TestCloneGCTerminalStillRequiresAuthorityAndConfinement(t *testing.T) {
	for _, kind := range []string{"uncommitted", "contradictory", "future", "session", "pending-close", "owner", "unknown-generation", "replacement", "shell"} {
		t.Run(kind, func(t *testing.T) {
			root, path := gcFixture(t, run.StatusClosed, time.Now().UTC().Add(-time.Hour))
			want := ""
			switch kind {
			case "uncommitted":
				commitGCState(t, root, run.StatusInProgress, time.Now().UTC().Add(-time.Minute))
				md := loadRun(t, root, "tele", "finish")
				md.Status = run.StatusClosed
				if err := run.Save(root, md); err != nil {
					t.Fatal(err)
				}
				want = "terminal_history_unproven"
			case "contradictory":
				commitGCState(t, root, run.StatusPromoted, time.Now().UTC().Add(-time.Minute))
				commitGCState(t, root, run.StatusClosed, time.Now().UTC().Add(-time.Minute))
				want = "terminal_history_unproven"
			case "future":
				commitGCState(t, root, run.StatusInProgress, time.Now().UTC())
				commitGCState(t, root, run.StatusClosed, time.Now().UTC().Add(time.Hour))
				want = "terminal_history_unproven"
			case "session":
				gittest.Run(t, root, "update-ref", "refs/heads/session/tele/finish/old/claude", "HEAD")
				want = "lifecycle_evidence_missing"
			case "pending-close":
				writeFile(t, filepath.Join(root, ".moe", "session-closes", "tele", "finish", "old.json"), "{}")
				want = "lifecycle_evidence_missing"
			case "owner":
				h, err := runowner.Acquire(root, "tele", "finish")
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
				want = "owner_busy"
			case "unknown-generation":
				if err := os.Remove(filepath.Join(path, ".moe", "clone-identity.json")); err != nil {
					t.Fatal(err)
				}
				want = "generation_evidence_invalid"
			case "replacement":
				if err := os.Rename(path, path+"-original"); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(path, "replacement"), "survives")
				want = "generation_evidence_invalid"
			case "shell":
				h, err := runowner.Acquire(root, "tele", "finish")
				if err != nil {
					t.Fatal(err)
				}
				r, err := clonereclaim.LoadRegistry(h)
				if err != nil {
					t.Fatal(err)
				}
				id := strings.Repeat("e", 32)
				body := `{"version":1,"generation":"` + r.Identity.Generation + `","id":"` + id + `","shell":"/bin/sh"}`
				writeFile(t, filepath.Join(r.Receipt(), "shells", id, "start.json"), body)
				if err := os.Chmod(filepath.Join(r.Receipt(), "shells"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Join(r.Receipt(), "shells", id), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Join(r.Receipt(), "shells", id, "start.json"), 0600); err != nil {
					t.Fatal(err)
				}
				r.Close()
				h.Release()
				want = "cleanup_probe_failed"
			}
			report, code := gcReport(t, "--apply", "tele/finish")
			result := report.Candidates[0]
			outcome := "held"
			if kind == "shell" {
				outcome = "failed"
			}
			if result.Outcome != outcome || result.Reason != want {
				t.Fatalf("guard %s: %+v", kind, result)
			}
			t.Logf("moe clone gc --json --apply tele/finish exit %d: %s (%s)", code, result.Outcome, result.Reason)
			if _, err := os.Stat(path); err != nil {
				t.Fatal("guard lost tree", err)
			}
		})
	}
}

func TestCloneGCResumesLegacyTerminalRemoval(t *testing.T) {
	for _, change := range []string{"early", "expired", "reopened", "new-transition", "disagree", "unknown-field"} {
		t.Run(change, func(t *testing.T) {
			root, path := gcFixture(t, run.StatusInProgress, time.Now().UTC())
			installCloseResourceHooks(t, root, "tele")
			resources := allocateCloseResources(t, root, "tele", "finish")
			age := time.Hour
			if change == "expired" {
				age = 30 * 24 * time.Hour
			}
			commitGCState(t, root, run.StatusClosed, time.Now().UTC().Add(-age))
			md := loadRun(t, root, "tele", "finish")
			h, err := runowner.Acquire(root, "tele", "finish")
			if err != nil {
				t.Fatal(err)
			}
			r, err := clonereclaim.LoadRegistry(h)
			if err != nil {
				h.Release()
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			evidence, err := run.LatestTerminalTransition(ctx, root, md, time.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(path, "partial"), "before deletion")
			scripts, err := ownedDevEnvScripts(root, "tele", devEnvTeardownDirRel)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := r.PlanCleanup(h, "terminal", scripts, false)
			if err != nil {
				t.Fatal(err)
			}
			basis := clonereclaim.DisposalBasis{Purpose: "terminal"}
			basis.Terminal.TerminalEvidence = evidence
			d, err := r.BeginDisposal(h, basis, plan)
			if err != nil {
				t.Fatal(err)
			}
			if err := devEnvTeardownOwned(ctx, h, md, "terminal", false, io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			plan, err = r.PlanCleanup(h, "terminal", scripts, true)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.AuthorizeRemoval(h, d, plan); err != nil {
				t.Fatal(err)
			}
			attempt := filepath.Join(r.Receipt(), "disposals", d.ID)
			inventory := []clonereclaim.TreeEntry{}
			if change != "expired" {
				inventory, err = r.CheckTree(h, true)
				if err != nil || len(inventory) == 0 {
					t.Fatalf("early receipt needs a populated inventory: %v", err)
				}
				d.Basis.Preservation = "independently_preserved"
			}
			deadline := evidence.At.Add(168 * time.Hour)
			expired := change == "expired"
			d.Basis.Terminal.LegacyDeadline = &deadline
			d.Basis.LegacyExpired = &expired
			writeRecord := func(name string, record any) {
				t.Helper()
				body, err := json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(attempt, name), body, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			writeRecord("intent.json", d)
			if change == "disagree" {
				otherDeadline := deadline.Add(time.Hour)
				d.Basis.Terminal.LegacyDeadline = &otherDeadline
			}
			writeRecord("removal-authorized.json", map[string]any{
				"disposal": d, "identity": r.Identity, "inventory": inventory,
			})
			if change == "unknown-field" {
				intentPath := filepath.Join(attempt, "intent.json")
				body, err := os.ReadFile(intentPath)
				if err != nil {
					t.Fatal(err)
				}
				body = []byte(strings.Replace(string(body), `"retention_deadline":`, `"unexpected":true,"retention_deadline":`, 1))
				if err := os.WriteFile(intentPath, body, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			tree := filepath.Join(attempt, "tree")
			if err := os.Rename(path, tree); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(tree, "partial")); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(tree, "new-output"), "disposable")
			writeFile(t, filepath.Join(path, "replacement"), "survives")
			r.Close()
			h.Release()
			if change == "reopened" || change == "new-transition" {
				commitGCState(t, root, run.StatusInProgress, time.Now().UTC().Add(-time.Minute))
				if change == "new-transition" {
					commitGCState(t, root, run.StatusClosed, time.Now().UTC().Add(-time.Minute))
				}
			}
			for _, apply := range []bool{false, true} {
				args := []string{"tele/finish"}
				if apply {
					args = append(args, "--apply")
				}
				report, code := gcReport(t, args...)
				result := report.Candidates[0]
				wantCode, want, reason := 0, "held", "nonterminal"
				resumes := change == "early" || change == "expired"
				if resumes {
					want, reason = "eligible", "pending_removal"
					if apply {
						want = "removed"
					}
				}
				if change == "new-transition" || change == "disagree" {
					reason = "pending_removal_unproven"
				}
				if change == "unknown-field" {
					wantCode, want, reason = 1, "failed", "receipt_probe_failed"
				}
				if code != wantCode || result.Outcome != want || result.Reason != reason {
					t.Fatalf("pending retry: %d %+v", code, result)
				}
				_, err := os.Stat(tree)
				if resumes && apply {
					if !os.IsNotExist(err) {
						t.Fatal("pending tree survives", err)
					}
				} else if err != nil {
					t.Fatal("inspection/refusal lost tree", err)
				}
				if b, err := os.ReadFile(filepath.Join(path, "replacement")); err != nil || string(b) != "survives" {
					t.Fatal("replacement lost", err)
				}
				t.Logf("moe clone gc --json %s exit %d: %s (%s)", strings.Join(args, " "), code, result.Outcome, result.Reason)
			}
			if b, err := os.ReadFile(resources.receipt); err != nil || string(b) != resources.owned+"\n" {
				t.Fatalf("completed hook was replayed: %q %v", b, err)
			}
			if _, err := os.Stat(resources.owned); !os.IsNotExist(err) {
				t.Fatalf("owned dev root survived teardown: %v", err)
			}
		})
	}
}

func TestMergedTerminalCleanupDisposesHookOutput(t *testing.T) {
	for _, route := range []string{"direct", "reconcile"} {
		t.Run(route, func(t *testing.T) {
			var root, p, id string
			var pf *pushFixture
			var sf *reconcileFixture
			if route == "direct" {
				pf = newPushFixture(t)
				root, p, id = pf.root, pf.projectID, pf.runID
			} else {
				sf = newReconcileFixture(t, run.StatusPushed)
				root, p, id = sf.root, sf.projectID, sf.runID
			}
			t.Setenv("MOE_HOME", root)
			installCloseResourceHooks(t, root, p)
			script := filepath.Join(root, "projects", p, "hooks", devEnvTeardownDirRel, "10-resources.sh")
			body, err := os.ReadFile(script)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, script, string(body)+"printf 'disposable hook output\\n' > \"$MOE_SANDBOX/after-hook\"\n")
			gittest.Run(t, root, "add", script)
			gittest.Commit(t, root, "teardown emits disposable output")
			resources := allocateCloseResources(t, root, p, id)
			if pf != nil {
				out, errb, code := pf.runInRoot("sdlc", "push", p+"/"+id)
				if code != 0 || !strings.Contains(out, "merged "+p+"/"+id) {
					t.Fatalf("direct merge: %d %s %s", code, out, errb)
				}
			} else {
				// Reconciliation receives merge truth from GitHub; local leftovers have
				// not necessarily been fetched into canonical source storage.
				writeFile(t, filepath.Join(resources.clone, "local-notes"), "disposable")
				fakeGh(t, map[string]string{sf.prURL: `{"state":"MERGED","mergeCommit":{"oid":"abc1234deadbeef"}}`})
				var out, errb strings.Builder
				moved, err := reconcilePushedRuns(root, "", reconcileVia{}, &out, &errb)
				if err != nil || moved != 1 || !strings.Contains(out.String(), "pushed -> merged") {
					t.Fatalf("reconcile: %d %v %s %s", moved, err, &out, &errb)
				}
			}
			resources.assertReleased(t)
			md := loadRun(t, root, p, id)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			evidence, err := run.LatestTerminalTransition(ctx, root, md, time.Now().UTC())
			if err != nil || evidence.Status != run.StatusMerged {
				t.Fatalf("missing merged journal: %+v %v", evidence, err)
			}
		})
	}
}

func TestMergedTerminalTeardownFailureCanRetryGC(t *testing.T) {
	for _, route := range []string{"direct", "reconcile"} {
		t.Run(route, func(t *testing.T) {
			var root, p, id string
			var pf *pushFixture
			var sf *reconcileFixture
			if route == "direct" {
				pf = newPushFixture(t)
				root, p, id = pf.root, pf.projectID, pf.runID
			} else {
				sf = newReconcileFixture(t, run.StatusPushed)
				root, p, id = sf.root, sf.projectID, sf.runID
			}
			t.Setenv("MOE_HOME", root)
			parent := installCloseResourceHooks(t, root, p)
			script := filepath.Join(root, "projects", p, "hooks", devEnvTeardownDirRel, "10-resources.sh")
			body, err := os.ReadFile(script)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, script, strings.Replace(string(body), "set -eu\n", "set -eu\nif [ -f \"$TEST_CLOSE_PARENT/fail\" ]; then exit 21; fi\n", 1))
			gittest.Run(t, root, "add", script)
			gittest.Commit(t, root, "retryable teardown failure")
			resources := allocateCloseResources(t, root, p, id)
			writeFile(t, filepath.Join(parent, "fail"), "fail")
			if pf != nil {
				var log strings.Builder
				code := Run([]string{"sdlc", "push", p + "/" + id}, &log, &log)
				success := strings.Index(log.String(), "merged "+p+"/"+id+" at ")
				failure := strings.Index(log.String(), "is merged; cleanup failed")
				if code != 1 || success < 0 || failure <= success || !strings.Contains(log.String(), "teardown_failed") {
					t.Fatalf("direct merge ordering: %d %s", code, &log)
				}
				if pf.originHead() != pf.tipSHA || pendingRecordExists(pf) {
					t.Fatal("cleanup failure changed merge truth")
				}
			} else {
				fakeGh(t, map[string]string{sf.prURL: `{"state":"MERGED","mergeCommit":{"oid":"abc1234deadbeef"}}`})
				var out, errb strings.Builder
				moved, err := reconcilePushedRuns(root, "", reconcileVia{}, &out, &errb)
				if moved != 1 || err == nil || !strings.Contains(out.String(), "pushed -> merged") || !strings.Contains(err.Error(), "is merged; cleanup failed") || !strings.Contains(err.Error(), "teardown_failed") {
					t.Fatalf("reconcile failure: %d %v %s %s", moved, err, &out, &errb)
				}
			}
			resources.assertRetained(t)
			md := loadRun(t, root, p, id)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := run.LatestTerminalTransition(ctx, root, md, time.Now().UTC()); err != nil || md.Status != run.StatusMerged {
				t.Fatal("failed teardown lost journal truth", err)
			}
			if err := os.Remove(filepath.Join(parent, "fail")); err != nil {
				t.Fatal(err)
			}
			report, code := gcReport(t, "--apply", p+"/"+id)
			if code != 0 || report.Candidates[0].Outcome != "removed" || report.Candidates[0].Reason != "merged_disposable" {
				t.Fatalf("GC retry: %d %+v", code, report)
			}
			resources.assertReleased(t)
		})
	}
}
