package serve

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

func TestQuotaDeferralCompletionAcrossHosts(t *testing.T) {
	for _, host := range []string{"local", "rex", "adopted rex"} {
		t.Run(host, func(t *testing.T) {
			root := t.TempDir()
			seedRun(t, root, "alpha", "fix-it", "sdlc")
			gittest.InitAt(t, root)
			gittest.Run(t, root, "add", "-A")
			gittest.Commit(t, root, "seed")
			// The ride deferred alpha/fix-it and named it in its emit file.
			payload, err := json.Marshal(run.QuotaRetry{Project: "alpha", Token: "alpha/fix-it", NotBefore: time.Now().Add(time.Hour).UTC(), Targets: []run.QuotaTarget{{Project: "alpha", Stage: "build", Backend: "codex", Reason: "spent"}}})
			if err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "commit", "--allow-empty", "-m", "quota retry\n\n"+trailers.Block{Project: "alpha", Consent: "dynamic", QuotaRetry: string(payload)}.String())
			if err := os.MkdirAll(filepath.Join(root, ".moe"), 0o755); err != nil {
				t.Fatal(err)
			}
			emit := func() {
				t.Helper()
				if err := os.WriteFile(sweepRunPath(root, DocketSubject), []byte("alpha/fix-it\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			gate := &fakeHeartbeat{due: []string{DocketSubject}}
			var log syncBuf
			var s *Server
			var fake *fakeRex
			if host == "local" {
				// The child names the run it deferred, as the ride does.
				bin := filepath.Join(t.TempDir(), "fake-moe")
				script := "#!/bin/sh\nprintf 'alpha/fix-it\\n' > " + sweepRunPath(root, DocketSubject) + "\nexit " + strconv.Itoa(run.ExitQuotaDeferred) + "\n"
				if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
				s = newTestServer(t, Options{Root: root, MoeBin: bin, Heartbeat: gate, Logger: &log})
			} else {
				fake = newFakeRex(t)
				fake.hold("wait")
				fake.reply("run", `{"block_ids":["block:A"]}`, 0)
				fake.reply("wait", `{"exit_code":76}`, 1)
				fake.reply("capture", "quota exhausted", 0)
				fake.reply("block-ls", `{"blocks":[{"block_id":"block:A","label":"heartbeat:docket"}]}`, 0)
				s = rexServer(t, fake, Options{Root: root, MoeBin: "/bin/true", Heartbeat: gate, Logger: &log})
			}
			var notifications atomic.Int32
			s.children.notify = func(string, error) { notifications.Add(1) }
			// Exercise both ordinary pacing and pre-existing failure history.
			wantHistory := 0
			if host != "local" {
				s.heartbeat.record(DocketSubject, true)
				s.heartbeat.record(DocketSubject, true)
				wantHistory = 2
			}
			if host == "adopted rex" {
				if err := testRex(s.children).adopt(); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := s.children.spawn("heartbeat:docket", s.opts.MoeBin, nil, root, io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			if fake != nil {
				emit()
				fake.release("wait")
			}
			c, ok := s.children.get("heartbeat:docket")
			if !ok {
				t.Fatal("no child")
			}
			waitFor(t, "deferred completion", c.isSettled)
			if fake != nil {
				waitRexWorkers(t, testRex(s.children))
			}
			if !quotaDeferred(c.exitErr) || notifications.Load() != 0 {
				t.Fatalf("exit=%v notifications=%d", c.exitErr, notifications.Load())
			}
			if s.heartbeat.fails[DocketSubject] != wantHistory || s.heartbeat.skip[DocketSubject] != wantHistory {
				t.Fatalf("failure history changed: %v %v", s.heartbeat.fails, s.heartbeat.skip)
			}
			if clean := gate.cleanList(); len(clean) != 1 || clean[0] {
				t.Fatalf("deferred survey acknowledged: %v", clean)
			}
			p := s.activity.snapshot(time.Now()).Projects[0]
			if !p.SweepDeferred || p.SweepClean || p.Failed() || p.Cooling() || !strings.Contains(p.Decision, "alpha/fix-it deferred for quota until") {
				t.Fatalf("activity=%+v", p)
			}
			panel := s.activity.panel(time.Now())
			if len(panel.Projects) != 1 || panel.Projects[0].State != "deferred" || panel.Projects[0].Failed || panel.Projects[0].Run != "alpha/fix-it" {
				t.Fatalf("deferral rendered as a failure or disappeared: %+v", panel.Projects)
			}
			for _, ev := range panel.Events {
				if ev.Kind == "exit" && (ev.Failed || !strings.Contains(ev.Text, "deferred for quota")) {
					t.Fatalf("exit event=%+v", ev)
				}
			}
			if !strings.Contains(log.String(), "deferred for quota until") || strings.Contains(log.String(), "ride failed") || strings.Contains(log.String(), "ride clean") {
				t.Fatal(log.String())
			}
			if fake != nil && !fake.called("block close block:A") {
				t.Fatalf("quota deferral kept a failed screen: %q", fake.calls())
			}
		})
	}
}
