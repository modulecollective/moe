package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

func newDiscoveryPeer(t *testing.T, root string) (origin, peer string) {
	t.Helper()
	origin = initBureaucracyOriginAt(t, root)
	peer = t.TempDir()
	gittest.Run(t, "", "clone", "-b", "main", origin, peer)
	return origin, peer
}

func boundHeartbeat(t *testing.T, root string) serve.Options {
	t.Helper()
	opts := serveOptions(root, io.Discard, io.Discard)
	opts.Dynamic = true
	if _, err := serve.New(opts); err != nil {
		t.Fatal(err)
	}
	return opts
}

func discoveryBacklogRows(t *testing.T, opts serve.Options) []dash.Row {
	t.Helper()
	rows, _, _, err := opts.GatherDash()
	if err != nil {
		t.Fatal(err)
	}
	var backlog []dash.Row
	for _, row := range rows {
		if row.Bucket == dash.BucketBacklog {
			backlog = append(backlog, row)
		}
	}
	return backlog
}

func assertIdleDiscovery(t *testing.T, decisions []serve.HeartbeatDecision) {
	t.Helper()
	if len(decisions) != 1 || decisions[0].Project != serve.DocketSubject ||
		decisions[0].Ride || decisions[0].Held || decisions[0].Reason != "the docket is empty" {
		t.Fatalf("idle decisions = %+v", decisions)
	}
}

func TestDocketDiscoveryRefreshesParkedSeed(t *testing.T) {
	for _, caller := range []string{"heartbeat", "ride"} {
		t.Run(caller, func(t *testing.T) {
			root, stages, _ := kickFixture(t)
			docketRuns(t, root)
			origin, peer := newDiscoveryPeer(t, root)
			// Track a branch with a slash whose tracking ref has disappeared.
			const branch = "seeds/inbox"
			gittest.Run(t, peer, "checkout", "-b", branch)
			gittest.Run(t, peer, "push", "-u", "origin", branch)
			gittest.Run(t, root, "fetch", "origin")
			gittest.Run(t, root, "branch", "--set-upstream-to=origin/"+branch)
			gittest.Run(t, root, "update-ref", "-d", "refs/remotes/origin/"+branch)
			base := gittest.HeadSHA(t, root)

			opts := boundHeartbeat(t, root)
			if got := discoveryBacklogRows(t, opts); len(got) != 0 {
				t.Fatalf("warm Backlog = %+v", got)
			}
			if caller == "heartbeat" {
				assertIdleDiscovery(t, opts.Heartbeat.Due(io.Discard))
				gittest.Run(t, root, "update-ref", "-d", "refs/remotes/origin/"+branch)
			}

			// Publish a seed from another checkout while this checkout has a
			// separate committed journal write and untracked scratch.
			if _, err := run.New(peer, "moe", parkedRunOptions("imported", "# A brief from the peer\n")); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, peer, "push")
			remote := gittest.HeadSHA(t, peer)
			const trailer = "MoE-Kind: bookkeeping"
			gittest.WriteAndCommit(t, root, "local.txt", "local journal bytes\n", "Local journal entry\n\n"+trailer)
			gittest.WriteFile(t, filepath.Join(root, "scratch"), "scratch bytes\n")
			local := gittest.HeadSHA(t, root)
			if got := discoveryBacklogRows(t, opts); len(got) != 0 {
				t.Fatalf("Backlog before discovery = %+v", got)
			}
			var stdout, stderr bytes.Buffer
			if code := Run([]string{"docket", "list"}, &stdout, &stderr); code != 0 {
				t.Fatalf("docket list exit %d: %s", code, &stderr)
			}
			if got := gittest.HeadSHA(t, root); got != local {
				t.Fatalf("read-only board/docket moved HEAD: %s -> %s", local, got)
			}

			discover := func() {
				t.Helper()
				stdout.Reset()
				stderr.Reset()
				if caller == "heartbeat" {
					assertIdleDiscovery(t, opts.Heartbeat.Due(&stderr))
					if stderr.Len() != 0 {
						t.Fatalf("successful tick logged %s", &stderr)
					}
					return
				}
				if code := Run([]string{"docket", "ride"}, &stdout, &stderr); code != 0 ||
					stdout.Len() != 0 || stderr.String() != "docket: the docket is empty\n" {
					t.Fatalf("ride exit %d, stdout %q, stderr %q", code, &stdout, &stderr)
				}
			}
			discover()
			got := discoveryBacklogRows(t, opts)
			if len(got) != 1 || got[0].Run != "imported" || got[0].Title != "A brief from the peer" || got[0].DocketRank != 0 {
				t.Fatalf("discovered Backlog = %+v", got)
			}
			rebased := gittest.HeadSHA(t, root)
			if parent := gittest.Output(t, root, "show", "-s", "--format=%P", "HEAD"); parent != remote || rebased == local {
				t.Fatalf("rebased HEAD %s parent %q, want one parent %s", rebased, parent, remote)
			}
			if body := gittest.Output(t, root, "show", "-s", "--format=%B", "HEAD"); !strings.Contains(body, trailer) {
				t.Fatalf("rebased commit lost its trailer: %s", body)
			}
			if got := gittest.Output(t, root, "show", "HEAD:local.txt"); got != "local journal bytes" {
				t.Fatalf("rebased journal bytes = %q", got)
			}
			if got := gittest.Output(t, root, "status", "--porcelain"); got != "?? scratch" {
				t.Fatalf("status after refresh = %q", got)
			}
			if got, err := os.ReadFile(filepath.Join(root, "scratch")); err != nil || string(got) != "scratch bytes\n" {
				t.Fatalf("scratch after refresh = %q, %v", got, err)
			}

			discover()
			doc, err := docket.Read(root)
			if err != nil || len(doc.Entries) != 0 || len(*stages) != 0 || gittest.HeadSHA(t, root) != rebased {
				t.Fatalf("repeat discovery changed state: docket=%+v err=%v stages=%v", doc, err, kickStages(*stages))
			}
			if gittest.HeadSHA(t, origin) != base ||
				gittest.Output(t, origin, "rev-parse", "refs/heads/"+branch) != remote {
				t.Fatal("discovery changed the remote")
			}
			t.Logf("imported %s once at Backlog rank %d; retained journal commit above %s", got[0].Title, got[0].DocketRank, remote)
		})
	}
}

func TestDocketDiscoveryRefreshesAdmissionInChild(t *testing.T) {
	root, stages, _ := kickFixture(t)
	checkCascadeStageGate = func(*workflowDef, *run.Metadata, string, io.Writer) (bool, int) { return false, 1 }
	(&fakeBranchCI{}).install(t)
	docketRuns(t, root)
	_, peer := newDiscoveryPeer(t, root)
	opts := boundHeartbeat(t, root)
	assertIdleDiscovery(t, opts.Heartbeat.Due(io.Discard))
	seedParkedRun(t, peer, "spark")
	docketRuns(t, peer, "moe/spark")
	gittest.Run(t, peer, "push")
	if got := opts.Heartbeat.Due(io.Discard); len(got) == 0 || !got[0].Ride || !strings.Contains(got[0].Reason, "moe/spark") {
		t.Fatalf("tick did not offer the remote head: %+v", got)
	}

	// The offer has been made. The child receives no stale pick and sees a
	// separate operator action removing the entry before it starts.
	docketRuns(t, peer)
	gittest.Run(t, peer, "push")
	emitPath := filepath.Join(t.TempDir(), "ride")
	var log bytes.Buffer
	if code := Run([]string{"docket", "ride", "--emit-run", emitPath}, io.Discard, &log); code != 0 || len(*stages) != 0 {
		t.Fatalf("child exit %d, stages %v: %s", code, kickStages(*stages), &log)
	}
	if _, err := os.Stat(emitPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child emitted a stale pick: %v", err)
	}
	if !strings.Contains(log.String(), "the docket is empty") || gittest.HeadSHA(t, root) != gittest.HeadSHA(t, peer) {
		t.Fatalf("child did not fetch the removal: %s", &log)
	}

	docketRuns(t, peer, "moe/spark")
	gittest.Run(t, peer, "push")
	if code := Run([]string{"docket", "ride"}, io.Discard, &log); code != 0 {
		t.Fatalf("standalone ride exit %d: %s", code, &log)
	}
	if got := kickStages(*stages); len(got) != 1 || got[0] != "spark:design" || !(*stages)[0].headless {
		t.Fatalf("stage dispatches = %+v", *stages)
	}
	t.Log("tick offered moe/spark; child observed its removal and emitted nothing; standalone ride dispatched spark:design once")
}

func TestDocketDiscoveryTransportFailureDefersBookkeeping(t *testing.T) {
	root, stages, _ := kickFixture(t)
	seedParkedRun(t, root, "spark")
	docketRuns(t, root, "moe/spark")
	writeChoreDefinition(t, root, "moe", "readme-refresh")
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "work: touch\n\nMoE-Chore-Touched: moe/readme-refresh\n")
	trailerstest.SeedRun(t, root, "ended-project", "ended", sdlcWorkflow, run.StatusMerged)
	orphan, err := session.Open(root, "ended-project", "ended", "design")
	if err != nil {
		t.Fatal(err)
	}
	orphanRef := "refs/heads/" + orphan.Branch
	origin := initBureaucracyOriginAt(t, root)
	gittest.Run(t, root, "remote", "set-url", "origin", origin+".missing")
	head := gittest.HeadSHA(t, root)
	branchCI := &fakeBranchCI{}
	branchCI.install(t)
	opts := boundHeartbeat(t, root)
	var log bytes.Buffer
	if got := opts.Heartbeat.Due(&log); len(got) != 1 || got[0].Project != serve.DocketSubject ||
		!got[0].Held || got[0].Ride || got[0].Reason != "bureaucracy sync failed" || len(got[0].PRStates) != 0 {
		t.Fatalf("unreachable upstream decisions = %+v", got)
	}
	requireSyncText(t, log.String(), "heartbeat: bureaucracy sync", "git", "pull", ".missing")
	if !git.HasRef(root, orphanRef) {
		t.Fatal("failed refresh allowed session GC")
	}
	t.Logf("tick diagnostic: %s", strings.TrimSpace(log.String()))
	log.Reset()
	emitPath := filepath.Join(t.TempDir(), "ride")
	if code := Run([]string{"docket", "ride", "--emit-run", emitPath}, io.Discard, &log); code != 1 {
		t.Fatalf("unreachable upstream ride exit %d: %s", code, &log)
	}
	requireSyncText(t, log.String(), "docket: bureaucracy sync", "git", "pull", ".missing")
	if _, err := os.Stat(emitPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed ride emitted a run: %v", err)
	}
	if gittest.HeadSHA(t, root) != head || len(*stages) != 0 || len(branchCI.reads) != 0 {
		t.Fatalf("failed refresh ran bookkeeping: stages %v, branch CI reads %v", kickStages(*stages), branchCI.reads)
	}

	gittest.Run(t, root, "remote", "set-url", "origin", origin)
	if got := opts.Heartbeat.Due(io.Discard); len(got) == 0 || !got[0].Ride || len(branchCI.reads) != 1 {
		t.Fatalf("restored upstream decisions = %+v; branch CI reads %v", got, branchCI.reads)
	}
	if git.HasRef(root, orphanRef) {
		t.Fatal("session GC did not resume after refresh recovered")
	}
	log.Reset()
	if code := Run([]string{"docket", "ride", "--emit-run", emitPath}, io.Discard, &log); code != 0 {
		t.Fatalf("restored upstream ride exit %d: %s", code, &log)
	}
	doc, err := docket.Read(root)
	if err != nil || len(doc.Entries) != 2 || doc.Entries[0].Key() != "moe/spark" || !strings.HasPrefix(doc.Entries[1].Slug, "readme-refresh") {
		t.Fatalf("restored bookkeeping did not append the due chore: %+v, %v", doc, err)
	}
	if got, err := os.ReadFile(emitPath); err != nil || string(got) != "moe/spark\n" {
		t.Fatalf("restored ride emit = %q, %v", got, err)
	}
	t.Log("failed refresh deferred session GC and bookkeeping; restored transport removed the orphan, opened the due chore, and emitted moe/spark")
}

func TestDocketDiscoveryFailureBreaksGreenStreak(t *testing.T) {
	f := newMergeFixture(t)
	origin := initBureaucracyOriginAt(t, f.root)
	if _, err := serve.New(serve.Options{Root: f.root, Dynamic: true, Heartbeat: f.gate}); err != nil {
		t.Fatal(err)
	}
	f.gate.Due(&f.log)
	if len(f.gh.merges) != 0 || len(f.gate.greenSeen) != 1 || len(f.gate.tickPRs) != 1 {
		t.Fatalf("first tick did not record one green observation: %s", &f.log)
	}
	// Refusal pacing is independent of continuity of PR observations.
	attempt := mergeAttempt{head: f.head, at: time.Now(), reason: "earlier refusal"}
	f.gate.mergeTried["moe/fix-ci"] = attempt
	views := f.gh.views
	gittest.Run(t, f.root, "remote", "set-url", "origin", origin+".missing")
	if got := f.gate.Due(&f.log); len(got) != 1 || !got[0].Held || got[0].Ride || len(got[0].PRStates) != 0 {
		t.Fatalf("failed tick decisions = %+v", got)
	}
	if len(f.gate.greenSeen) != 0 || len(f.gate.tickPRs) != 0 || f.gh.views != views || len(f.gh.merges) != 0 ||
		f.gate.mergeTried["moe/fix-ci"] != attempt {
		t.Fatalf("failed tick reused PR evidence or changed refusal pacing: %s", &f.log)
	}
	delete(f.gate.mergeTried, "moe/fix-ci") // isolate the consecutive-green rule
	gittest.Run(t, f.root, "remote", "set-url", "origin", origin)
	f.gate.Due(&f.log)
	if len(f.gh.merges) != 0 || len(f.gate.greenSeen) != 1 {
		t.Fatalf("first green after failure reused the earlier green tick: %s", &f.log)
	}
	f.gate.Due(&f.log)
	if len(f.gh.merges) != 1 {
		t.Fatalf("second consecutive green tick did not merge: %s", &f.log)
	}
	t.Log("green, transport failure, green, green produced merge counts 0, 0, 0, 1")
}

func TestDocketDiscoveryWaitsForServeJournalWriter(t *testing.T) {
	root, _, _ := kickFixture(t)
	_, peer := newDiscoveryPeer(t, root)
	seedParkedRun(t, peer, "spark")
	docketRuns(t, peer, "moe/spark")
	gittest.Run(t, peer, "push")
	opts := boundHeartbeat(t, root)
	g := opts.Heartbeat.(*heartbeatGate)
	shared := g.journalGate
	attempted := make(chan struct{})
	signalAttempt := sync.OnceFunc(func() { close(attempted) })
	g.SetJournalWriteGate(func(fn func() error) error {
		signalAttempt()
		return shared(fn)
	})
	// A provider read can take the independent writer gate and repo lock
	// again, once the refresh is done. Do this at the first branch CI read.
	var outsideRefresh bool
	prev := runGH
	runGH = func(args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "run" && args[1] == "list" {
			err := shared(func() error {
				return repolock.With(root, repolock.Options{Purpose: "prove-refresh-released"}, func() error {
					outsideRefresh = true
					return nil
				})
			})
			return []byte("[]"), err
		}
		return prev(args...)
	}
	t.Cleanup(func() { runGH = prev })

	locked, release := make(chan struct{}), make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		writerDone <- shared(func() error {
			return repolock.With(root, repolock.Options{Purpose: "conversation-checkpoint"}, func() error {
				close(locked)
				<-release
				if err := os.WriteFile(filepath.Join(root, "checkpoint.txt"), []byte("conversation write\n"), 0o600); err != nil {
					return err
				}
				if err := git.Run(root, "add", "checkpoint.txt"); err != nil {
					return err
				}
				return git.Run(root, "commit", "-m", "Conversation checkpoint")
			})
		})
	}()
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	select {
	case <-locked:
	case <-time.After(10 * time.Second):
		t.Fatal("conversation writer did not acquire the lock")
	}
	var log bytes.Buffer
	done := make(chan []serve.HeartbeatDecision, 1)
	go func() { done <- g.Due(&log) }()
	select {
	case <-attempted:
	case <-done:
		t.Fatal("refresh bypassed the conversation gate")
	case <-time.After(10 * time.Second):
		t.Fatal("refresh did not reach the conversation gate")
	}
	before := gittest.HeadSHA(t, root)
	if got := gittest.Output(t, root, "rev-parse", "@{u}"); got == gittest.HeadSHA(t, peer) {
		t.Fatal("refresh fetched while the journal writer held the gate")
	}
	unblock()
	if err := <-writerDone; err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if len(got) == 0 || !got[0].Ride || !outsideRefresh {
			t.Fatalf("decisions = %+v, provider read outside refresh = %v, log = %s", got, outsideRefresh, &log)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("refresh did not release the journal gate before bookkeeping")
	}
	if gittest.HeadSHA(t, root) == before ||
		gittest.Output(t, root, "show", "HEAD:checkpoint.txt") != "conversation write" ||
		gittest.Output(t, root, "rev-parse", "HEAD^") != gittest.HeadSHA(t, peer) {
		t.Fatal("refresh did not rebase the conversation write onto the peer")
	}
	t.Log("refresh waited for the writer, rebased its checkpoint, and released both locks before branch CI")
}
