package cli

// Live delivery: operator input sent while an interactive stage session
// is open reaches that session's model without anyone typing in the
// terminal. One routine waits for pending input, renders the same
// `## Operator input` block a stage prompt carries, and stamps what the
// session acknowledged delivered through input.MarkDelivered. The
// hand-over is the backend's: Claude Code arms `moe input wait` as an
// asyncRewake Stop hook, whose exit 2 wakes the session with its stderr;
// Codex calls turn/start or turn/steer on its app-server in-process.
//
// Delivery is at least once. The hook waiter records what it handed over
// and exits; the next stop's arms, which only run if the session survived
// to stop again, stamp those entries. A session that ends first leaves
// them pending, and the stage-end check re-enters the stage with them.
//
// A session keeps a standby beside its waiter, because only a stop arms
// a new hook and a turn the operator interrupts never stops: without one,
// the wake a hand-over starts leaves the session with no waiter until
// some later turn completes. Each arm takes the waiter slot if it is
// free, else the standby slot, else exits; a standby takes the waiter
// slot once its holder hands over. Claude Code runs an identical hook
// command once per event, so the second hook entry carries --standby,
// which changes nothing about what the process does.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
)

// inputWaitPoll is how often a waiter reads the record. A variable so
// tests run fast.
var inputWaitPoll = time.Second

// inputWaiter is the delivery routine for one stage session. root is the
// canonical bureaucracy root, where operator writes land; workRoot is the
// checkout the agent works in, which names its reply file.
type inputWaiter struct {
	root, workRoot string
	md             *run.Metadata
	docID          string
	// skip holds entries the session already has and this waiter must not
	// hand over again: those the stage prompt carried, which only the
	// turn's settle stamps, and those handed over and not yet stamped.
	skip []int
	// state, for the hook waiter, is the session's waiter state. Its
	// prompt and hand-over records join skip at every poll: a waiter
	// promoted from standby must see what its predecessor handed over
	// after it armed.
	state string
}

var _ agent.Waiter = (*inputWaiter)(nil)

// pending returns the run's pending entries the session has not been
// handed, and the block that hands them over.
func (w *inputWaiter) pending() (string, []int, error) {
	skip := w.skip
	if w.state != "" {
		// Before the input record: a stamp marks entries delivered before
		// it drops them from the hand-over record, so in this order an
		// entry is never missing from both.
		prompt, err := readIDs(w.state, promptFile)
		if err != nil {
			return "", nil, err
		}
		handed, err := readIDs(w.state, handedFile)
		if err != nil {
			return "", nil, err
		}
		skip = slices.Concat(w.skip, prompt, handed)
	}
	f, err := input.Load(w.root, w.md.Project, w.md.ID)
	if err != nil {
		return "", nil, err
	}
	var entries []input.Entry
	var ids []int
	for _, e := range f.Pending() {
		if slices.Contains(skip, e.ID) {
			continue
		}
		entries = append(entries, e)
		ids = append(ids, e.ID)
	}
	if len(entries) == 0 {
		return "", nil, nil
	}
	var b strings.Builder
	b.WriteString("## Operator input\n\n")
	b.WriteString("The operator sent this while your session was open.\n\n")
	writeOperatorInput(&b, w.workRoot, w.md, entries)
	return b.String(), ids, nil
}

// Next is agent.Waiter's Next: poll the record, holding no lock while it
// waits, until something is pending.
func (w *inputWaiter) Next(ctx context.Context) (string, []int, error) {
	t := time.NewTicker(inputWaitPoll)
	defer t.Stop()
	for {
		text, ids, err := w.pending()
		if err != nil || len(ids) > 0 {
			if len(ids) > 0 {
				w.skip = append(w.skip, ids...)
			}
			return text, ids, err
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-t.C:
		}
	}
}

// Handed is agent.Waiter's Handed: stamp the acknowledged entries.
func (w *inputWaiter) Handed(ids []int) error {
	if err := input.MarkDelivered(w.root, w.md.Project, w.md.ID, w.docID, ids, ""); err != nil {
		return err
	}
	w.skip = slices.DeleteFunc(w.skip, func(id int) bool { return slices.Contains(ids, id) })
	return nil
}

// inputWaitDir is a session's waiter state under the canonical root's
// .moe/: the prompt's entries, the hand-over record, the waiter and
// standby slot markers and the locks over them.
func inputWaitDir(root, projectID, runID, docID string) string {
	return filepath.Join(root, ".moe", "input-wait", projectID, runID, docID)
}

const (
	promptFile  = "prompt.json"
	handedFile  = "handed.json"
	waiterFile  = "waiter.pid"
	standbyFile = "standby.pid"
	slotsLock   = "slots.lock"
	handedLock  = "handed.lock"
)

// primeInputWait resets a session's waiter state before launch and
// records the entries the stage prompt itself carries, apart from the
// hand-over record. A waiter skips them and never stamps them: they stay
// pending until the turn settles, which stamps them only on success, so
// a failed or interrupted turn redelivers them.
func primeInputWait(dir string, rendered []int) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return writeIDs(dir, promptFile, rendered)
}

// writeIDs atomically records a list of entry IDs as the named file in a
// session's waiter state.
func writeIDs(dir, name string, ids []int) error {
	if len(ids) == 0 {
		return nil
	}
	body, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, name+".tmp")
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, name))
}

// readIDs reads a list writeIDs recorded; an absent file is an empty list.
func readIDs(dir, name string) ([]int, error) {
	body, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []int
	return ids, json.Unmarshal(body, &ids)
}

// liveHolder is the pid a slot marker names, if that process is alive,
// and 0 otherwise: no marker, an unreadable one, or one a dead holder
// left behind.
func liveHolder(path string) int {
	body, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(body)))
	if err != nil || pid <= 0 || syscall.Kill(pid, 0) != nil {
		return 0
	}
	return pid
}

// lockState takes the named lock in a session's waiter state and returns
// its release. A state directory settle has removed fails with
// os.ErrNotExist.
func lockState(dir, name string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// claimSlot makes this process the holder of the named slot, the waiter
// or the standby. False means a live process holds it; a marker left by
// a dead one is taken over. Claims and releases run under one lock, so a
// slot never has two holders.
func claimSlot(dir, name string) (bool, func(), error) {
	unlock, err := lockState(dir, slotsLock)
	if err != nil {
		return false, nil, err
	}
	defer unlock()
	path := filepath.Join(dir, name)
	if liveHolder(path) != 0 {
		return false, nil, nil
	}
	me := os.Getpid()
	if err := os.WriteFile(path, fmt.Appendf(nil, "%d\n", me), 0o644); err != nil {
		return false, nil, err
	}
	return true, func() {
		unlock, err := lockState(dir, slotsLock)
		if err != nil {
			return // settle removed the state, marker and all
		}
		defer unlock()
		if body, _ := os.ReadFile(path); strings.TrimSpace(string(body)) == strconv.Itoa(me) {
			os.Remove(path)
		}
	}, nil
}

// awaitWaiterSlot is a standby's wait: poll until the waiter slot is
// free, because its holder handed over and exited or died, and take it.
func awaitWaiterSlot(ctx context.Context, dir string) (func(), error) {
	t := time.NewTicker(inputWaitPoll)
	defer t.Stop()
	for {
		mine, release, err := claimSlot(dir, waiterFile)
		if err != nil || mine {
			return release, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// recordHanded adds ids to the hand-over record, under the record's lock.
func recordHanded(dir string, ids []int) error {
	unlock, err := lockState(dir, handedLock)
	if err != nil {
		return err
	}
	defer unlock()
	prev, err := readIDs(dir, handedFile)
	if err != nil {
		return err
	}
	return writeIDs(dir, handedFile, append(prev, ids...))
}

// stampHanded stamps what the hand-over record holds and drops exactly
// those ids from it, all under the record's lock: a waiter handing over
// meanwhile waits to record its ids, and they survive the stamp.
func stampHanded(dir string, stamp func([]int) error) error {
	unlock, err := lockState(dir, handedLock)
	if err != nil {
		return err
	}
	defer unlock()
	ids, err := readIDs(dir, handedFile)
	if err != nil || len(ids) == 0 {
		return err
	}
	if err := stamp(ids); err != nil {
		return err
	}
	now, err := readIDs(dir, handedFile)
	if err != nil {
		return err
	}
	rest := slices.DeleteFunc(now, func(id int) bool { return slices.Contains(ids, id) })
	if len(rest) == 0 {
		if err := os.Remove(filepath.Join(dir, handedFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeIDs(dir, handedFile, rest)
}

// waitHookCommand is the argv Claude Code's SessionStart and Stop hooks
// run; the second entry per event appends --standby.
func waitHookCommand(root, workRoot string, md *run.Metadata, docID string) []string {
	bin, err := os.Executable()
	if err != nil {
		bin = "moe"
	}
	return []string{bin, "input", "wait", md.Project + "/" + md.ID, "--doc", docID, "--root", root, "--work", workRoot}
}

// runInputWait is the hook: at a stop, stamp what earlier wakes handed
// over; take the waiter slot, or the standby slot and wait for the waiter
// slot; then, skipping what the stage prompt carried and what is handed
// over and unstamped, wait for pending input and hand it over by exiting
// 2 with it on stderr. It exits 0, quietly, when both slots are held by
// live processes or the session is gone.
func runInputWait(args []string, stdout, stderr io.Writer) int {
	return runInputWaitFrom(os.Stdin, args, stdout, stderr)
}

// sessionStartEvent reports whether the hook payload on stdin is Claude
// Code's SessionStart event. Anything else, an empty or unreadable
// payload included, is a stop.
func sessionStartEvent(stdin io.Reader) bool {
	if stdin == nil {
		return false
	}
	if f, ok := stdin.(*os.File); ok {
		if fi, err := f.Stat(); err != nil || fi.Mode()&os.ModeCharDevice != 0 {
			return false
		}
	}
	var payload struct {
		Event string `json:"hook_event_name"`
	}
	if json.NewDecoder(io.LimitReader(stdin, 1<<20)).Decode(&payload) != nil {
		return false
	}
	return payload.Event == "SessionStart"
}

func runInputWaitFrom(stdin io.Reader, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("input wait", flag.ContinueOnError)
	fs.SetOutput(stderr)
	docID := fs.String("doc", "", "stage document")
	root := fs.String("root", "", "canonical bureaucracy root")
	work := fs.String("work", "", "the session's working checkout")
	_ = fs.Bool("standby", false, "the second hook entry's mark; changes nothing")
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 1
	}
	if fs.NArg() != 1 || *docID == "" || *root == "" {
		moePrintln(stderr, "usage: moe input wait <project>/<run> --doc <stage> --root <root> [--work <checkout>] [--standby]")
		return 1
	}
	projectID, runID, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "input wait: %v\n", err)
		return 1
	}
	md, err := run.Load(*root, projectID, runID)
	if err != nil {
		moePrintf(stderr, "input wait: %v\n", err)
		return 1
	}
	workRoot := *work
	if workRoot == "" {
		workRoot = *root
	}
	dir := inputWaitDir(*root, projectID, runID, *docID)
	if _, err := os.Stat(dir); err != nil {
		return 0 // no live session primed this
	}
	fail := func(err error) int {
		if errors.Is(err, os.ErrNotExist) {
			return 0 // settle removed the session's waiter state
		}
		moePrintf(stderr, "input wait: %v\n", err)
		return 1
	}
	w := &inputWaiter{root: *root, workRoot: workRoot, md: md, docID: *docID, state: dir}
	// At a stop the session survived to stop again: what earlier wakes
	// handed over reached it. Every arm stamps, whichever slot it gets or
	// none. At session start no turn has run, so nothing is stamped yet.
	if !sessionStartEvent(stdin) {
		if err := stampHanded(dir, w.Handed); err != nil {
			return fail(fmt.Errorf("mark delivered: %w", err))
		}
	}
	slot := waiterFile
	mine, release, err := claimSlot(dir, waiterFile)
	if err == nil && !mine {
		slot = standbyFile
		mine, release, err = claimSlot(dir, standbyFile)
	}
	if err != nil {
		return fail(err)
	}
	if !mine {
		return 0
	}
	defer func() { release() }()
	// The arm returns only after its watcher has exited, so nothing the
	// watcher reads outlives the call (tests swap inputWaitPoll around it).
	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan struct{})
	go func() { defer close(gone); watchSessionGone(ctx, cancel, dir) }()
	defer func() { cancel(); <-gone }()
	if slot == standbyFile {
		waiter, err := awaitWaiterSlot(ctx, dir)
		if err != nil {
			if ctx.Err() != nil {
				return 0
			}
			return fail(err)
		}
		release()
		release = waiter
	}
	text, ids, err := w.Next(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		return fail(err)
	}
	// What an earlier arm handed over and nobody has stamped stays recorded.
	if err := recordHanded(dir, ids); err != nil {
		return fail(err)
	}
	fmt.Fprint(stderr, text)
	return 2
}

// watchSessionGone ends the wait when the session does: the hook's
// parent changes (Claude Code exited and the waiter was reparented) or
// the stage removed the waiter state at settle.
func watchSessionGone(ctx context.Context, cancel func(), dir string) {
	parent := os.Getppid()
	t := time.NewTicker(inputWaitPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if os.Getppid() != parent {
			cancel()
			return
		}
		if _, err := os.Stat(dir); err != nil {
			cancel()
			return
		}
	}
}
