package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/session"
)

func TestServeHeartbeatMutationsShareConversationWriteGate(t *testing.T) {
	for _, kind := range []string{"reap", "gc"} {
		t.Run(kind, func(t *testing.T) {
			var s *session.Session
			if kind == "reap" {
				s = reapCandidate(t)
			} else {
				root := seedCloseFixture(t, "tele", "work", "sdlc", run.StatusMerged)
				var err error
				s, err = session.Open(root, "tele", "work", "design")
				if err != nil {
					t.Fatal(err)
				}
			}
			opts := serveOptions(s.Root, io.Discard, io.Discard)
			g := opts.Heartbeat.(*heartbeatGate)
			if _, err := serve.New(opts); err != nil {
				t.Fatal(err)
			}
			shared := g.journalGate
			if shared == nil {
				t.Fatal("serve did not bind its journal write gate")
			}
			attempted := make(chan struct{})
			var attempt sync.Once
			g.SetJournalWriteGate(func(fn func() error) error { attempt.Do(func() { close(attempted) }); return shared(fn) })
			locked, release := make(chan struct{}), make(chan struct{})
			writerDone, jobDone := make(chan error, 1), make(chan struct{})
			go func() {
				writerDone <- shared(func() error {
					return repolock.With(s.Root, repolock.Options{Purpose: "conversation-checkpoint"}, func() error { close(locked); <-release; return nil })
				})
			}()
			var finishOnce sync.Once
			finish := func() {
				finishOnce.Do(func() {
					close(release)
					select {
					case err := <-writerDone:
						if err != nil {
							t.Error(err)
						}
					case <-time.After(15 * time.Second):
						t.Error("canonical writer did not finish")
					}
					select {
					case <-jobDone:
					case <-time.After(15 * time.Second):
						t.Error("heartbeat writer did not finish")
					}
				})
			}
			t.Cleanup(finish)
			select {
			case <-locked:
			case <-time.After(10 * time.Second):
				t.Fatal("canonical writer did not take the lock")
			}
			var log bytes.Buffer
			go func() {
				defer close(jobDone)
				if kind == "reap" {
					g.reap(&log)
				} else {
					g.gc(&log)
				}
			}()
			select {
			case <-attempted:
			case <-jobDone:
				t.Fatal("heartbeat bypassed the conversation write gate")
			case <-time.After(10 * time.Second):
				t.Fatal("heartbeat did not reach its mutation boundary")
			}
			select {
			case <-jobDone:
				t.Fatal("heartbeat did not wait for the in-process journal writer")
			default:
			}
			finish()
			if git.HasRef(s.Root, "refs/heads/"+s.Branch) || strings.Contains(log.String(), "nested") {
				t.Fatalf("serialized heartbeat did not finish its real mutation: %s", log.String())
			}
		})
	}
}

func TestServeSessionCleanupHooksDoNotHoldConversationGate(t *testing.T) {
	root := newSessionTestRoot(t)
	dir, _ := residueFixture(t, root, "telomere")
	ready, release, done := filepath.Join(root, ".moe", "hook-ready"), filepath.Join(root, ".moe", "hook-release"), filepath.Join(root, ".moe", "hook-done")
	t.Setenv("MOE_BOTS_HOOK_READY", ready)
	t.Setenv("MOE_BOTS_HOOK_RELEASE", release)
	t.Setenv("MOE_BOTS_HOOK_DONE", done)
	writeCleanupHook(t, root, "telomere", "10-fix.sh", `trap 'touch "$MOE_BOTS_HOOK_DONE"' EXIT
chmod -R u+w "$MOE_SESSION_DIR"
touch "$MOE_BOTS_HOOK_READY"
i=0
while [ ! -e "$MOE_BOTS_HOOK_RELEASE" ]; do
 i=$((i+1))
 [ "$i" -lt 500 ] || exit 7
 sleep 0.01
done
`)
	opts := serveOptions(root, io.Discard, io.Discard)
	g := opts.Heartbeat.(*heartbeatGate)
	if _, err := serve.New(opts); err != nil {
		t.Fatal(err)
	}
	shared := g.journalGate
	if shared == nil {
		t.Fatal("serve did not bind its journal gate")
	}
	var holds atomic.Int32
	g.SetJournalWriteGate(func(fn func() error) error { holds.Add(1); return shared(fn) })
	jobDone := make(chan struct{})
	var log bytes.Buffer
	go func() { defer close(jobDone); g.gc(&log) }()
	var finishOnce sync.Once
	finish := func() {
		finishOnce.Do(func() {
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Error(err)
			}
			select {
			case <-jobDone:
			case <-time.After(15 * time.Second):
				t.Error("cleanup hook did not finish")
			}
		})
	}
	t.Cleanup(finish)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cleanup hook never reached its live boundary")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Reaching this callback while the hook's exit marker is absent proves the
	// journal gate is available; elapsed time alone would not prove it.
	if err := shared(func() error {
		if _, err := os.Stat(done); !os.IsNotExist(err) {
			t.Error("cleanup hook retained the conversation gate until it exited")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	finish()
	if holds.Load() != 2 {
		t.Fatalf("GC used %d guarded lock spans, want 2", holds.Load())
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("real cleanup failed: %v %s", err, log.String())
	}
}
