package cli

import (
	"errors"
	"flag"
	"io"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/session"
)

// runServeResolveRex is the offline recovery of a Rex handoff whose host exit
// is lost: the operator has confirmed the original execution can no longer
// run, and records that as a terminal launch event with no exit code. It
// holds the conversation lifetime guard (so serve is stopped) and the run's
// exclusive guard, and never calls Rex, edits earlier evidence or starts work.
func runServeResolveRex(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve resolve-rex", flag.ContinueOnError)
	fs.SetOutput(stderr)
	through := fs.Uint64("through", 0, "the launch's last event sequence, as `moe run diagnose` shows it")
	confirm := fs.String("confirm-stopped", "", "how you confirmed the original execution can no longer run")
	fs.Usage = func() {
		moePrintln(stderr, `usage: moe serve resolve-rex <project>/<run> <launch-id> --through <sequence> --confirm-stopped "<basis>"`)
		moePrintln(stderr, "")
		moePrintln(stderr, "Records that an unresolved Rex handoff stopped with its exit unknown.")
		moePrintln(stderr, "Stop serve first, and confirm independently that the original job can")
		moePrintln(stderr, "no longer run; exiting the shell its Rex block now shows proves nothing.")
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 2 || *through == 0 || strings.TrimSpace(*confirm) == "" {
		fs.Usage()
		return 2
	}
	projectID, runID, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 2
	}
	launchID := fs.Arg(1)
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	root, err = conversation.LiveRoot(root)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	owner, err := conversation.Acquire(root)
	if err != nil {
		moePrintf(stderr, "resolve-rex needs serve stopped: %v\n", err)
		return 1
	}
	defer owner.Close()
	release, err := ownRun(root, projectID, runID, false)
	if err != nil {
		if runowner.IsBusy(err) {
			moePrintf(stderr, "resolve-rex needs the run idle: %v\n", err)
		} else {
			moePrintf(stderr, "%v\n", err)
		}
		return 1
	}
	defer func() {
		if err := release(); err != nil {
			moePrintf(stderr, "%v\n", err)
		}
	}()
	store := &conversation.Store{Root: root}
	l, err := store.StopUnconfirmedLaunch(launchID, projectID+"/"+runID, *through, *confirm, time.Now().UTC(), func() error {
		return session.RequireUnreserved(root, projectID, runID)
	})
	if err != nil {
		if errors.Is(err, conversation.ErrStaleLaunch) {
			moePrintf(stderr, "%v; read `moe run diagnose %s/%s` again\n", err, projectID, runID)
		} else {
			moePrintf(stderr, "%v\n", err)
		}
		return 1
	}
	report := l.Report()
	moePrintf(stdout, "%s: %s\n", report.State, report.Detail)
	return 0
}
