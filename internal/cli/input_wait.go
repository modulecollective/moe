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
// and exits; the next arm, which only runs if the session survived to
// stop again, stamps those entries. A session that ends first leaves
// them pending, and the stage-end check re-enters the stage with them.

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
}

var _ agent.Waiter = (*inputWaiter)(nil)

// pending returns the run's pending entries the session has not been
// handed, and the block that hands them over.
func (w *inputWaiter) pending() (string, []int, error) {
	f, err := input.Load(w.root, w.md.Project, w.md.ID)
	if err != nil {
		return "", nil, err
	}
	var entries []input.Entry
	var ids []int
	for _, e := range f.Pending() {
		if slices.Contains(w.skip, e.ID) {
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
// .moe/: the prompt's entries, the hand-over record and the one-waiter
// marker.
func inputWaitDir(root, projectID, runID, docID string) string {
	return filepath.Join(root, ".moe", "input-wait", projectID, runID, docID)
}

const (
	promptFile = "prompt.json"
	handedFile = "handed.json"
	waiterFile = "waiter.pid"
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

// claimWaiter makes this process the session's one waiter. False means
// another live waiter holds it; a marker left by a dead one is taken over.
func claimWaiter(dir string) (bool, func(), error) {
	path := filepath.Join(dir, waiterFile)
	for range 3 {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
			return true, func() { os.Remove(path) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return false, nil, err
		}
		body, _ := os.ReadFile(path)
		if pid, perr := strconv.Atoi(strings.TrimSpace(string(body))); perr == nil && pid > 0 && syscall.Kill(pid, 0) == nil {
			return false, nil, nil
		}
		os.Remove(path)
	}
	return false, nil, errors.New("input wait: could not claim the waiter marker")
}

// waitHookCommand is the argv Claude Code's Stop hook runs.
func waitHookCommand(root, workRoot string, md *run.Metadata, docID string) []string {
	bin, err := os.Executable()
	if err != nil {
		bin = "moe"
	}
	return []string{bin, "input", "wait", md.Project + "/" + md.ID, "--doc", docID, "--root", root, "--work", workRoot}
}

// runInputWait is the hook: stamp what the previous wake handed over,
// skip what the stage prompt carried, then wait for pending input and
// hand it over by exiting 2 with it on stderr. It exits 0, quietly, when
// another waiter is alive or the session is gone.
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
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 1
	}
	if fs.NArg() != 1 || *docID == "" || *root == "" {
		moePrintln(stderr, "usage: moe input wait <project>/<run> --doc <stage> --root <root> [--work <checkout>]")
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
	mine, release, err := claimWaiter(dir)
	if err != nil {
		moePrintf(stderr, "input wait: %v\n", err)
		return 1
	}
	if !mine {
		return 0
	}
	defer release()
	w := &inputWaiter{root: *root, workRoot: workRoot, md: md, docID: *docID}
	// The prompt's entries are the session's from launch, and settle's to
	// stamp: every arm skips them.
	prompt, err := readIDs(dir, promptFile)
	if err != nil {
		moePrintf(stderr, "input wait: %v\n", err)
		return 1
	}
	handed, err := readIDs(dir, handedFile)
	if err != nil {
		moePrintf(stderr, "input wait: %v\n", err)
		return 1
	}
	w.skip = prompt
	// At a stop the session survived to stop again: what the last wake
	// handed over reached it. At session start no turn has run, so nothing
	// is stamped yet.
	if sessionStartEvent(stdin) {
		// Not yet received: never hand them over a second time.
		w.skip = append(w.skip, handed...)
	} else if len(handed) > 0 {
		if err := w.Handed(handed); err != nil {
			moePrintf(stderr, "input wait: mark delivered: %v\n", err)
			return 1
		}
		os.Remove(filepath.Join(dir, handedFile))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchSessionGone(ctx, cancel, dir)
	text, ids, err := w.Next(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		moePrintf(stderr, "input wait: %v\n", err)
		return 1
	}
	// What an earlier arm handed over and nobody has stamped stays recorded.
	prev, err := readIDs(dir, handedFile)
	if err != nil {
		moePrintf(stderr, "input wait: %v\n", err)
		return 1
	}
	if err := writeIDs(dir, handedFile, append(prev, ids...)); err != nil {
		moePrintf(stderr, "input wait: %v\n", err)
		return 1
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
