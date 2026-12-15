package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/session"
)

func TestClockCooldownReadsOnceWithoutWaiting(t *testing.T) {
	defer withClockInvoked()()
	for _, name := range []string{"94", "95", "weekly", "multiple", "missing", "past", "denied", "unresolved", "transport", "malformed", "bypass"} {
		t.Run(name, func(t *testing.T) {
			g, now, _ := testCooldown(t)
			q, wantCode, wantRetry := quota(95, now.Add(time.Hour)), exitQuotaDeferred, now.Add(time.Hour+cooldownResetSlack)
			var readErr error
			switch name {
			case "94":
				q.Windows[0].UsedPercent, wantCode = 94, 0
			case "weekly":
				q.Windows[0].ResetsAt, wantRetry = now.Add(7*24*time.Hour), now.Add(7*24*time.Hour+cooldownResetSlack)
			case "multiple":
				q.Windows = append(q.Windows, agent.QuotaWindow{ID: "weekly", UsedPercent: 98, ResetsAt: now.Add(48 * time.Hour)})
				wantRetry = now.Add(48*time.Hour + cooldownResetSlack)
			case "missing":
				q.Windows = append(q.Windows, agent.QuotaWindow{ID: "other", UsedPercent: 96})
				wantRetry = *now
			case "past":
				q.Windows[0].ResetsAt, wantRetry = now.Add(-time.Minute), *now
			case "denied":
				q = agent.Quota{Denied: true, Reason: "exhausted"}
				wantRetry = *now
			case "unresolved":
				q = agent.Quota{Unresolved: q.Windows}
				wantCode = exitNotStarted
			case "transport":
				readErr, wantCode = errors.New("offline"), exitNotStarted
			case "malformed":
				readErr, wantCode = agent.ErrQuotaMalformed, exitNotStarted
			case "bypass":
				cooldownSkipped.Store(true)
				wantCode = 0
			}
			reads := 0
			g.openControls = func() (<-chan cooldownControl, func()) { t.Fatal("clock opened terminal controls"); return nil, nil }
			g.after = func(time.Duration) <-chan time.Time { t.Fatal("clock slept"); return nil }
			g.read = func(ctx context.Context, name, model string) (agent.Quota, error) {
				reads++
				if name != "codex" || model != "model" {
					t.Fatalf("wrong selection: %s %s", name, model)
				}
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > cooldownReadTimeout {
					t.Fatal("quota read unbounded")
				}
				return q, readErr
			}
			a, m := "codex", "model"
			code := stageCooldown(g, &a, &m, func(*run.Metadata) (string, string, error) { t.Fatal("re-resolved after no wait"); return "", "", nil }, func() (*run.Metadata, error) { t.Fatal("reconciled after no wait"); return nil, nil }, io.Discard)
			wantReads := 1
			if name == "bypass" {
				wantReads = 0
			}
			if code != wantCode || reads != wantReads {
				t.Fatalf("code=%d reads=%d; want %d/%d", code, reads, wantCode, wantReads)
			}
			if code == exitQuotaDeferred && (g.deferred == nil || !g.deferred.retryAt.Equal(wantRetry)) {
				t.Fatalf("deferral=%+v want %s", g.deferred, wantRetry)
			}
		})
	}
}

func TestClockCooldownCancellation(t *testing.T) {
	g, _, _ := testCooldown(t)
	ctx, cancel := context.WithCancel(context.Background())
	g.read = func(ctx context.Context, _, _ string) (agent.Quota, error) {
		cancel()
		<-ctx.Done()
		return agent.Quota{}, ctx.Err()
	}
	if got := g.yield(ctx, "claude", ""); got != cooldownCancel || g.deferred != nil {
		t.Fatalf("outcome=%v deferral=%v", got, g.deferred)
	}
}

func TestQuotaCleanupFailureIsAnError(t *testing.T) {
	root := newTestBureaucracy(t)
	var log bytes.Buffer
	code := runStageTurn(root, stageTurnInputs{
		Project: "tele", RunSlug: "r", DocID: "build", LockPurpose: "test",
		Admit: func(s *session.Session) int {
			gittest.WriteFile(t, filepath.Join(s.WorktreePath, "unexpected.txt"), "preserve me")
			return exitQuotaDeferred
		},
		BuildSpec: func(string) (stageTurnSpec, error) { t.Fatal("unadmitted stage ran"); return stageTurnSpec{}, nil },
	}, io.Discard, &log)
	if code != 1 || !strings.Contains(log.String(), "preserved") {
		t.Fatalf("code=%d log=%s", code, &log)
	}
}

func TestClockAdmissionPreservesInputAndResumedDirtyWork(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Chdir(root)
	md, err := run.New(root, "tele", run.Options{ID: "work", Workflow: sdlcWorkflow})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := input.Add(root, "tele", md.ID, "keep this note"); err != nil {
		t.Fatal(err)
	}
	in := stageTurnInputs{Project: "tele", RunSlug: md.ID, DocID: "build", LockPurpose: "test"}
	sess, _, cancel, err := openStageSession(root, in, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteFile(t, filepath.Join(sess.WorktreePath, "saved.txt"), "saved")
	if err := cancel(); err == nil {
		t.Fatal("fresh dirty reservation unexpectedly removed")
	}
	writeDeadClaim(t, sess, false)
	defer withClockInvoked()()
	prev := readStageQuota
	readStageQuota = func(context.Context, string, string, []string) (agent.Quota, error) {
		return quota(99, time.Now().Add(time.Hour)), nil
	}
	t.Cleanup(func() { readStageQuota = prev })
	before, _ := git.HEAD(root)
	started := false
	code := runStageSession("tele", md.ID, "build", stageSessionOpts{Headless: true, OnAgentStart: func() { started = true }}, io.Discard, io.Discard)
	after, _ := git.HEAD(root)
	if code != exitQuotaDeferred || started || before != after {
		t.Fatalf("code=%d started=%v journal changed=%v", code, started, before != after)
	}
	if body, err := os.ReadFile(filepath.Join(sess.WorktreePath, "saved.txt")); err != nil || string(body) != "saved" {
		t.Fatalf("lost resumed work: %s %v", body, err)
	}
	f, err := input.Load(root, "tele", md.ID)
	if err != nil || len(f.Pending()) != 1 {
		t.Fatal("quota deferral consumed operator input")
	}
}

type quotaTestAgent struct {
	fakeAgent
	exec func(agent.OneShotRequest) (string, error)
}

func (a *quotaTestAgent) ExecuteOneShot(r agent.OneShotRequest) (string, error) { return a.exec(r) }
