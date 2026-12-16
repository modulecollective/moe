package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/scratch"
	"github.com/modulecollective/moe/internal/session"
)

// scratchAgentScript is a fake claude / codex. Every invocation appends
// one record to $MOE_TEST_SCRATCH_LOG (outside scratch): which process
// it is, its TMPDIR and CLAUDE_CODE_TMPDIR, and what its TMPDIR held on
// arrival. It then leaves nested files with ordinary mktemp under
// read-only directories (a Go module cache's shape), a symlink
// to $MOE_TEST_SCRATCH_EXTERNAL and, as Claude, its per-user subtree
// under CLAUDE_CODE_TMPDIR. A Codex app-server records and exits before
// listening, so the stage falls back to the embedded TUI.
const scratchAgentScript = `#!/bin/sh
set -eu
kind=$(basename "$0")
[ "${1:-}" = app-server ] && kind=codex-app-server
printf '%s|%s|%s|%s\n' "$kind" "${TMPDIR:-}" "${CLAUDE_CODE_TMPDIR:-}" "$(ls -A "$TMPDIR" | tr '\n' ' ')" >> "$MOE_TEST_SCRATCH_LOG"
[ "$kind" = codex-app-server ] && exit 1
d=$(mktemp -d)
mkdir -p "$d/a/b"
echo x > "$d/a/b/f"
chmod 0555 "$d/a/b" "$d/a"
mktemp > /dev/null
ln -s "$MOE_TEST_SCRATCH_EXTERNAL" "$TMPDIR/link"
if [ "$kind" = claude ]; then
  mkdir -p "$CLAUDE_CODE_TMPDIR/claude-$(id -u)/cwd"
  echo y > "$CLAUDE_CODE_TMPDIR/claude-$(id -u)/cwd/f"
  prompt=
  next=0
  for a in "$@"; do
    if [ "$next" = 1 ]; then prompt=$a; next=0; fi
    case "$a" in --append-system-prompt) next=1 ;; esac
  done
  canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
else
  canvas=$MOE_TEST_SCRATCH_CANVAS
  case " $* " in
    *" exec "*)
      printf '{"type":"thread.started","thread_id":"scratch-fixture"}\n{"type":"turn.completed"}\n' ;;
    *)
      id=$(cat /proc/sys/kernel/random/uuid)
      mkdir -p "$CODEX_HOME/sessions/2026/12/16"
      printf '{"type":"session_meta","payload":{"id":"%s","cwd":"%s","source":"cli"}}\n' "$id" "$PWD" > "$CODEX_HOME/sessions/2026/12/16/rollout-2026-12-16T00-00-00-$id.jsonl" ;;
  esac
fi
printf '# scratch turn %s\n' "$(date +%s%N)" > "$canvas"
exit "${MOE_TEST_SCRATCH_EXIT:-0}"
`

type scratchRecord struct{ kind, tmpdir, claudeTmpdir, arrived string }

func readScratchLog(t *testing.T, path string) []scratchRecord {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []scratchRecord
	for line := range strings.SplitSeq(strings.TrimSuffix(string(b), "\n"), "\n") {
		f := strings.SplitN(line, "|", 4)
		if len(f) != 4 {
			t.Fatalf("bad record %q", line)
		}
		out = append(out, scratchRecord{f[0], f[1], f[2], strings.TrimSpace(f[3])})
	}
	return out
}

type scratchEnvFixture struct {
	root, log, external, inherited string
	sibling                        *scratch.Dir
}

// scratchFixture seeds the tele/fix-it design run and puts the fake on
// PATH as both backends, with conflicting TMPDIR / CLAUDE_CODE_TMPDIR
// inherited from the parent and a sibling allocation held open.
func scratchFixture(t *testing.T) scratchEnvFixture {
	t.Helper()
	root, _ := setupResumeFixture(t, "unused-scratch")
	agenttest.FakeOnPath(t, "claude", scratchAgentScript)
	agenttest.FakeOnPath(t, "codex", scratchAgentScript)
	f := scratchEnvFixture{root: root, log: filepath.Join(t.TempDir(), "log"), external: t.TempDir(), inherited: t.TempDir()}
	if err := os.WriteFile(filepath.Join(f.external, "keep"), []byte("external"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOE_TEST_SCRATCH_LOG", f.log)
	t.Setenv("MOE_TEST_SCRATCH_EXTERNAL", f.external)
	t.Setenv("MOE_TEST_SCRATCH_CANVAS", run.ContentPath("tele", "fix-it", "design"))
	t.Setenv("MOE_TEST_SCRATCH_EXIT", "0")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	// The inherited values the turn must override for the agent and
	// leave alone for MoE itself.
	t.Setenv("TMPDIR", f.inherited)
	t.Setenv("CLAUDE_CODE_TMPDIR", f.inherited)
	sibling, err := scratch.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sibling.Remove() })
	if err := os.WriteFile(filepath.Join(sibling.Path, "sibling"), []byte("held"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.sibling = sibling
	return f
}

// checkUntouched asserts the turn left alone everything that is not
// its own scratch: the held-open sibling, the symlink's external
// target, and the parent's own environment and temp directory.
func (f scratchEnvFixture) checkUntouched(t *testing.T, retainedCapture bool) {
	t.Helper()
	if b, err := os.ReadFile(filepath.Join(f.sibling.Path, "sibling")); err != nil || string(b) != "held" {
		t.Fatalf("sibling allocation touched: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(f.external, "keep")); err != nil || string(b) != "external" {
		t.Fatalf("symlink target followed: %q %v", b, err)
	}
	if os.Getenv("TMPDIR") != f.inherited || os.Getenv("CLAUDE_CODE_TMPDIR") != f.inherited {
		t.Fatalf("parent environment changed: TMPDIR=%s CLAUDE_CODE_TMPDIR=%s", os.Getenv("TMPDIR"), os.Getenv("CLAUDE_CODE_TMPDIR"))
	}
	// MoE's own temp files (raw capture, app-server socket) and, when /tmp
	// is read-only, the scratch fallback live here. Only the held sibling
	// and, after a failed turn, Codex's retained raw capture may remain.
	entries, err := os.ReadDir(f.inherited)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if filepath.Join(f.inherited, e.Name()) == f.sibling.Path {
			continue
		}
		if retainedCapture && strings.HasPrefix(e.Name(), "moe-codex-exec-") {
			continue
		}
		t.Fatalf("inherited temp dir not left clean: %s", e.Name())
	}
}

// Drive the real Claude and Codex executors, interactive and headless,
// through two turns of the same stage. Each turn's agent gets a fresh,
// empty, private TMPDIR that wins over the inherited one, and the turn
// removes it with everything the agent left there.
func TestStageScratchThroughRealBackends(t *testing.T) {
	for _, backend := range []string{"claude", "codex"} {
		for _, headless := range []bool{true, false} {
			name := backend + "/interactive"
			if headless {
				name = backend + "/headless"
			}
			t.Run(name, func(t *testing.T) {
				f := scratchFixture(t)
				defer withRideMode(rideDynamic)()
				var prevScratch string
				prevRecs := 0
				for turn := 1; turn <= 2; turn++ {
					var out, errb bytes.Buffer
					code := runStageSession("tele", "fix-it", "design", stageSessionOpts{Agent: backend, Headless: headless, SkipNextStage: true}, &out, &errb)
					if code != 0 {
						t.Fatalf("turn %d exit %d:\n%s%s", turn, code, &out, &errb)
					}
					if strings.Contains(errb.String(), "scratch") {
						t.Fatalf("turn %d reported a scratch problem: %s", turn, &errb)
					}
					recs := readScratchLog(t, f.log)
					var agentRec, server *scratchRecord
					for i := prevRecs; i < len(recs); i++ {
						if recs[i].kind == "codex-app-server" {
							server = &recs[i]
						} else {
							agentRec = &recs[i]
						}
					}
					prevRecs = len(recs)
					if agentRec == nil {
						t.Fatalf("turn %d: agent never ran", turn)
					}
					s := agentRec.tmpdir
					if s == "" || s == f.inherited || !strings.HasPrefix(filepath.Base(s), "moe-") {
						t.Fatalf("turn %d: agent TMPDIR %q", turn, s)
					}
					if s == prevScratch {
						t.Fatalf("re-entry reused scratch %s", s)
					}
					prevScratch = s
					if agentRec.arrived != "" {
						t.Fatalf("turn %d: scratch not empty on arrival: %q", turn, agentRec.arrived)
					}
					wantClaude := f.inherited
					if backend == "claude" {
						wantClaude = s
					}
					if agentRec.claudeTmpdir != wantClaude {
						t.Fatalf("turn %d: CLAUDE_CODE_TMPDIR=%q want %q", turn, agentRec.claudeTmpdir, wantClaude)
					}
					if backend == "codex" && !headless {
						if server == nil || server.tmpdir != s || server.claudeTmpdir != agentRec.claudeTmpdir {
							t.Fatalf("turn %d: app-server env %+v differs from TUI %+v", turn, server, agentRec)
						}
					} else if server != nil {
						t.Fatalf("unexpected app-server launch: %+v", server)
					}
					if _, err := os.Lstat(s); !os.IsNotExist(err) {
						t.Fatalf("turn %d: scratch %s survived: %v", turn, s, err)
					}
					f.checkUntouched(t, false)
				}
				if err := session.RequireUnreserved(f.root, "tele", "fix-it"); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// A nonzero agent exit keeps its exit code and still loses its scratch.
func TestStageScratchRemovedOnAgentFailure(t *testing.T) {
	for _, backend := range []string{"claude", "codex"} {
		t.Run(backend, func(t *testing.T) {
			f := scratchFixture(t)
			defer withRideMode(rideDynamic)()
			t.Setenv("MOE_TEST_SCRATCH_EXIT", "3")
			var out, errb bytes.Buffer
			code := runStageSession("tele", "fix-it", "design", stageSessionOpts{Agent: backend, Headless: true, SkipNextStage: true}, &out, &errb)
			if code == 0 {
				t.Fatalf("failed agent exited 0: %s", &errb)
			}
			recs := readScratchLog(t, f.log)
			s := recs[len(recs)-1].tmpdir
			if _, err := os.Lstat(s); !os.IsNotExist(err) {
				t.Fatalf("scratch %s survived a failed turn: %v", s, err)
			}
			f.checkUntouched(t, true)
		})
	}
}

// scratchTurn drives runStageTurn directly with a recording fake, so a
// test can steer BuildSpec's environment, the agent's result and the
// commit, and see the order they observe.
type scratchTurnAgent struct {
	fakeAgent
	err     error
	env     []string
	present bool
}

func (a *scratchTurnAgent) ExecuteOneShot(r agent.OneShotRequest) (string, error) {
	if err := a.writeCanvas(r.Root); err != nil {
		return "", err
	}
	a.env = r.ExtraEnv
	dir := leaveScratch(r.ExtraEnv)
	_, err := os.Stat(filepath.Join(dir, "left", "behind", "file"))
	a.present = err == nil
	return "", a.err
}

func (a *scratchTurnAgent) Execute(r agent.Request) (string, error) {
	return a.ExecuteOneShot(agent.OneShotRequest{Root: r.Root, ExtraEnv: r.ExtraEnv})
}

// commitAll stands in for a stage's commit stager: it records the
// turn's worktree edits so the session can land.
func commitAll(t *testing.T, workRoot string) error {
	gittest.Run(t, workRoot, "add", "-A")
	gittest.Run(t, workRoot, "commit", "-q", "-m", "turn")
	return nil
}

func lastEnv(env []string, key string) string {
	v := ""
	for _, kv := range env {
		if after, ok := strings.CutPrefix(kv, key+"="); ok {
			v = after
		}
	}
	return v
}

// The scratch entries ride after the dev-env exports, so they win; the
// directory is gone before the commit stager runs; and each way a turn
// can end keeps its exit code.
func TestStageScratchPrecedenceAndSettlement(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		headless bool
		want     int
	}{
		{"success", nil, true, 0},
		{"interactive", nil, false, 0},
		{"timeout", &agent.TimeoutError{Label: "claude: -p", Timeout: headlessTurnTimeout}, true, 1},
		{"interrupt", agent.ErrInterrupted, false, exitInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newTestBureaucracy(t)
			a := &scratchTurnAgent{err: tc.err}
			a.canvasRel = run.ContentPath("tele", "r", "design")
			agent.Register("tmp-turn-test", a)
			defer agent.Unregister("tmp-turn-test")
			var atCommit error
			committed := false
			in := stageTurnInputs{Project: "tele", RunSlug: "r", DocID: "design", LockPurpose: "test"}
			in.BuildSpec = func(string) (stageTurnSpec, error) {
				return stageTurnSpec{
					Agent:       "tmp-turn-test",
					Headless:    tc.headless,
					ExtraEnv:    []string{"TMPDIR=/dev-env/tmp", "DATABASE_URL=x"},
					BuildPrompt: func(string) (string, error) { return "test", nil },
					CommitStager: func(workRoot string, _ error) error {
						committed = true
						_, atCommit = os.Lstat(lastEnv(a.env, "TMPDIR"))
						return commitAll(t, workRoot)
					},
				}, nil
			}
			var errb bytes.Buffer
			code := runStageTurn(root, in, io.Discard, &errb)
			if code != tc.want {
				t.Fatalf("exit %d want %d: %s", code, tc.want, &errb)
			}
			s := lastEnv(a.env, "TMPDIR")
			if s == "/dev-env/tmp" || !strings.HasPrefix(filepath.Base(s), "moe-") || !a.present {
				t.Fatalf("agent TMPDIR %q (present=%v) from %v", s, a.present, a.env)
			}
			if lastEnv(a.env, "DATABASE_URL") != "x" {
				t.Fatalf("dev-env exports lost: %v", a.env)
			}
			if lastEnv(a.env, "CLAUDE_CODE_TMPDIR") != "" {
				t.Fatalf("non-Claude backend got CLAUDE_CODE_TMPDIR: %v", a.env)
			}
			if !committed || !errors.Is(atCommit, os.ErrNotExist) {
				t.Fatalf("scratch still present when the commit ran: committed=%v %v", committed, atCommit)
			}
			if strings.Contains(errb.String(), s) {
				t.Fatalf("unexpected scratch report: %s", &errb)
			}
		})
	}
}

// A turn whose scratch cannot be allocated starts no agent, releases a
// fresh reservation, keeps a resumed session's worktree, and exits 1.
func TestStageScratchAllocationFailure(t *testing.T) {
	root := newTestBureaucracy(t)
	orig := allocateAgentScratch
	allocateAgentScratch = func() (*scratch.Dir, error) { return nil, errors.New("allocate agent scratch: disk full") }
	defer func() { allocateAgentScratch = orig }()
	built := false
	in := stageTurnInputs{Project: "tele", RunSlug: "r", DocID: "design", LockPurpose: "test",
		BuildSpec: func(string) (stageTurnSpec, error) { built = true; return stageTurnSpec{}, nil }}
	var errb bytes.Buffer
	if code := runStageTurn(root, in, io.Discard, &errb); code != 1 || built {
		t.Fatalf("code=%d built=%v: %s", code, built, &errb)
	}
	if !strings.Contains(errb.String(), "allocate agent scratch: disk full") {
		t.Fatalf("allocation failure not reported: %s", &errb)
	}
	if err := session.RequireUnreserved(root, "tele", "r"); err != nil {
		t.Fatalf("fresh reservation kept: %v", err)
	}

	// A resumed session (one with a worktree already in use) keeps it.
	s, stop, err := session.Reserve(root, "tele", "r", "design", false)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if err := os.WriteFile(filepath.Join(s.WorktreePath, "work.md"), []byte("resumed work"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := session.ReleaseOwnership(s); err != nil {
		t.Fatal(err)
	}
	errb.Reset()
	if code := runStageTurn(root, in, io.Discard, &errb); code != 1 || built {
		t.Fatalf("resumed: code=%d built=%v: %s", code, built, &errb)
	}
	if b, err := os.ReadFile(filepath.Join(s.WorktreePath, "work.md")); err != nil || string(b) != "resumed work" {
		t.Fatalf("resumed work lost: %q %v", b, err)
	}
}

// A scratch path replaced while the agent ran survives, with a
// diagnostic naming it, and the turn's result is unchanged.
func TestStageScratchReplacedIsReportedNotRemoved(t *testing.T) {
	root := newTestBureaucracy(t)
	var replaced string
	a := &replacingAgent{replaced: &replaced}
	a.canvasRel = run.ContentPath("tele", "r", "design")
	agent.Register("tmp-replace-test", a)
	defer agent.Unregister("tmp-replace-test")
	in := stageTurnInputs{Project: "tele", RunSlug: "r", DocID: "design", LockPurpose: "test"}
	in.BuildSpec = func(string) (stageTurnSpec, error) {
		return stageTurnSpec{Agent: "tmp-replace-test", Headless: true,
			BuildPrompt:  func(string) (string, error) { return "test", nil },
			CommitStager: func(workRoot string, _ error) error { return commitAll(t, workRoot) }}, nil
	}
	var errb bytes.Buffer
	if code := runStageTurn(root, in, io.Discard, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, &errb)
	}
	defer os.RemoveAll(replaced)
	if b, err := os.ReadFile(filepath.Join(replaced, "keep")); err != nil || string(b) != "replacement" {
		t.Fatalf("replacement removed: %q %v", b, err)
	}
	if !strings.Contains(errb.String(), replaced) || !strings.Contains(errb.String(), "replaced") {
		t.Fatalf("no diagnostic for replaced scratch: %s", &errb)
	}
}

type replacingAgent struct {
	fakeAgent
	replaced *string
}

func (a *replacingAgent) ExecuteOneShot(r agent.OneShotRequest) (string, error) {
	if err := a.writeCanvas(r.Root); err != nil {
		return "", err
	}
	dir := lastEnv(r.ExtraEnv, "TMPDIR")
	*a.replaced = dir
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	return "", os.WriteFile(filepath.Join(dir, "keep"), []byte("replacement"), 0o600)
}

// The close-side rebase resolver is its own Claude invocation with its
// own scratch, removed when it returns.
func TestRebaseResolveGetsItsOwnScratch(t *testing.T) {
	log := filepath.Join(t.TempDir(), "env")
	agenttest.FakeOnPath(t, "claude", fmt.Sprintf("#!/bin/sh\nprintf '%%s|%%s\\n' \"$TMPDIR\" \"$CLAUDE_CODE_TMPDIR\" > %q\nmkdir -p \"$TMPDIR/x/y\" && touch \"$TMPDIR/x/y/z\" && chmod 0555 \"$TMPDIR/x/y\" \"$TMPDIR/x\"\n", log))
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	wt := t.TempDir()
	var errb bytes.Buffer
	if err := launchRebaseResolve(wt, "resolve", io.Discard, &errb); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(errb.String(), "scratch") {
		t.Fatalf("resolver reported a scratch problem: %s", &errb)
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	tmp, claudeTmp, _ := strings.Cut(strings.TrimSpace(string(b)), "|")
	if tmp == "" || tmp != claudeTmp || !strings.HasPrefix(filepath.Base(tmp), "moe-") {
		t.Fatalf("resolver env TMPDIR=%q CLAUDE_CODE_TMPDIR=%q", tmp, claudeTmp)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("resolver scratch %s survived: %v", tmp, err)
	}
}
