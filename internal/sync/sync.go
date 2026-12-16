// Package sync implements the bureaucracy-side primitives behind
// `moe sync`: walking .gitmodules, fast-forwarding each project
// submodule's tracking branch from its origin, computing the gitlink
// bumps that need to be staged, and querying GitHub for the state of
// open PRs so pushed runs can be reconciled to merged/closed.
//
// The cli/sync.go entry-point handler keeps the bureaucracy-side
// orchestration (repolock around the pull → bump → reconcile → push
// pipeline; enterTerminal-driven status flips on PR transitions).
// Functions here are the operations layer those steps delegate to:
// pure side-effecting work scoped to a clone path or a remote URL,
// so a non-CLI caller can compose them without going through
// `cli.Run`.
package sync

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/modulecollective/moe/internal/cliout"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/trailers"
)

// gitmoduleEntry is the parsed shape of one [submodule "..."] stanza
// in a .gitmodules file. Branch is a fallback for sync when
// project.json is unavailable.
type gitmoduleEntry struct {
	Name   string
	Path   string
	URL    string
	Branch string
}

// pointerBump records one submodule whose gitlink bureaucracy is about to
// advance. Path is repo-relative; FromSHA / ToSHA bound the move.
type pointerBump struct {
	Path    string
	FromSHA string
	ToSHA   string
}

// PRState carries the landing commit and the PR's comparison endpoints.
type PRState struct {
	State       string `json:"state"`
	BaseRefOID  string `json:"baseRefOid"`
	HeadRefOID  string `json:"headRefOid"`
	MergeCommit struct {
		OID string `json:"oid"`
	} `json:"mergeCommit"`
}

// HasUpstream reports whether the branch checked out in dir has an
// upstream configured. False on a brand-new branch with no @{u}, true
// otherwise. Thin wrapper around git.Upstream, which reads any failure
// as "no upstream" by convention.
func HasUpstream(dir string) bool {
	return git.Upstream(dir) != ""
}

// parseGitmodules reads .gitmodules at path and returns one entry per
// [submodule "..."] stanza. A missing file returns (nil, nil).
func parseGitmodules(path string) ([]gitmoduleEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("moe sync: open %s: %w", path, err)
	}
	defer f.Close()

	var entries []gitmoduleEntry
	var cur *gitmoduleEntry
	flush := func() {
		if cur != nil && cur.Path != "" && cur.URL != "" {
			entries = append(entries, *cur)
		}
		cur = nil
	}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			flush()
			header := strings.TrimSpace(line[1 : len(line)-1])
			if after, ok := strings.CutPrefix(header, "submodule "); ok {
				name := strings.Trim(after, "\"")
				cur = &gitmoduleEntry{Name: name}
			}
			continue
		}
		if cur == nil {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "path":
			cur.Path = strings.TrimSpace(val)
		case "url":
			cur.URL = strings.TrimSpace(val)
		case "branch":
			cur.Branch = strings.TrimSpace(val)
		}
	}
	flush()
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("moe sync: scan %s: %w", path, err)
	}
	return entries, nil
}

// projectIDForSubmodulePath extracts "<id>" from "projects/<id>/src".
// Returns "" if the path doesn't match the convention.
func projectIDForSubmodulePath(subPath string) string {
	parts := strings.Split(filepath.ToSlash(subPath), "/")
	if len(parts) == 3 && parts[0] == "projects" && parts[2] == "src" {
		return parts[1]
	}
	return ""
}

// resolveTrackingBranch picks the branch to advance the submodule to.
// Precedence: project.json default_branch → .gitmodules branch key →
// "main". project.json wins because it was resolved from the remote's
// symbolic HEAD at registration time and is the most authoritative
// answer.
func resolveTrackingBranch(root string, e gitmoduleEntry) string {
	if id := projectIDForSubmodulePath(e.Path); id != "" {
		if b := readProjectDefaultBranch(filepath.Join(root, "projects", id, "project.json")); b != "" {
			return b
		}
	}
	if e.Branch != "" {
		return e.Branch
	}
	return "main"
}

// readProjectDefaultBranch returns project.json's default_branch field
// or "" if unreadable / absent. Forgiving so sync never fails on a
// project.json hiccup — the .gitmodules fallback picks up the slack.
func readProjectDefaultBranch(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var md struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(b, &md); err != nil {
		return ""
	}
	return md.DefaultBranch
}

// GitlinkSHA reads the gitlink that bureaucracy's HEAD commit
// records for the submodule at subPath.
func GitlinkSHA(root, subPath string) (string, error) {
	out, err := git.Output(root, "ls-tree", "HEAD", subPath)
	if err != nil {
		return "", fmt.Errorf("git ls-tree HEAD %s: %w", subPath, err)
	}
	line := strings.TrimSpace(out)
	if line == "" {
		return "", fmt.Errorf("no gitlink for %s", subPath)
	}
	fields := strings.Fields(line)
	if len(fields) < 3 || fields[0] != "160000" {
		return "", fmt.Errorf("unexpected ls-tree output %q", line)
	}
	return fields[2], nil
}

// advanceSubmodule fetches origin, fast-forwards the tracking branch,
// and returns a pointerBump if the submodule's HEAD now differs from the
// gitlink bureaucracy has recorded. Returns (nil, nil) when already
// caught up. Refuses to touch a submodule with uncommitted changes,
// with local commits diverged from origin, or with a detached HEAD
// carrying commits that the tracking-branch checkout would orphan.
func advanceSubmodule(ctx context.Context, root string, e gitmoduleEntry, stdout io.Writer, cleanup *project.MaterializeCleanup) (*pointerBump, error) {
	subAbs := filepath.Join(root, e.Path)
	// Cold submodule: materialize it before fetching. Without this,
	// sync silently no-ops on projects that no one has opened a stage
	// against yet, and the operator only finds out at first stage open.
	// project.EnsureMaterialized is the universal "ensure before touch"
	// gate (see internal/project/materialize.go); it short-circuits when
	// src is already populated.
	if id := projectIDForSubmodulePath(e.Path); id != "" {
		if err := project.EnsureMaterializedContext(ctx, root, id, cleanup); err != nil {
			return nil, fmt.Errorf("moe sync: %w", err)
		}
	}
	if _, err := os.Stat(filepath.Join(subAbs, ".git")); err != nil {
		// Not a projects/<id>/src layout (or materialize didn't take):
		// nothing to fast-forward.
		return nil, nil
	}

	entries, err := git.Status(subAbs)
	if err != nil {
		return nil, fmt.Errorf("moe sync: inspect %s: %w", e.Path, err)
	}
	if len(entries) > 0 {
		var lines []string
		for _, en := range entries {
			lines = append(lines, fmt.Sprintf("%s %s", en.XY, en.Path))
		}
		return nil, fmt.Errorf(
			"moe sync: %s has uncommitted changes — refusing to sync.\n\n%s\n\nRecovery:\n  cd %s\n  git status              # see what's there\n  git stash               # or commit, or restore\n  cd -\n  moe sync                # retry",
			e.Path, strings.Join(lines, "\n"), e.Path,
		)
	}

	branch := resolveTrackingBranch(root, e)

	cliout.Printf(stdout, "moe sync: fetching %s\n", e.Path)
	if out, err := project.FetchPointerOrigin(ctx, subAbs); err != nil {
		return nil, fmt.Errorf("moe sync: fetch %s: %w (%s)", e.Path, err, out)
	}

	if out, err := git.Combined(subAbs, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch); err != nil {
		return nil, fmt.Errorf("moe sync: %s has no origin/%s (%s)", e.Path, branch, strings.TrimSpace(out))
	}

	// A detached HEAD carrying local commits not reachable from the
	// branch strands them: git's checkout exits 0 with only a "leaving N
	// commits behind" warning, which success discards, so sync would
	// report a clean bump while orphaning the commit. Refuse before the
	// checkout — the guard runs after fetch, so the origin ref is fresh.
	// Attached HEAD needs no guard: the checkout is a no-op or a plain
	// branch switch with nothing to leave behind.
	if !git.Probe(subAbs, "symbolic-ref", "--quiet", "HEAD") {
		headSHA, err := git.HEAD(subAbs)
		if err != nil {
			return nil, fmt.Errorf("moe sync: head of %s: %w", e.Path, err)
		}
		// Allow the re-attach when HEAD is already reachable from the
		// ref we're about to move onto: origin/<branch> covers the
		// normal gitlink detach point (and a stale local branch); local
		// <branch> covers the mirror case where origin regressed, which
		// the diverged guard below then handles. If local <branch>
		// doesn't exist the second probe just fails — harmless.
		onOrigin := git.Probe(subAbs, "merge-base", "--is-ancestor", headSHA, "refs/remotes/origin/"+branch)
		onLocal := git.Probe(subAbs, "merge-base", "--is-ancestor", headSHA, branch)
		if !onOrigin && !onLocal {
			return nil, fmt.Errorf(
				"moe sync: %s HEAD is detached at %s with commits not on %s — refusing to sync.\n\nRecovery:\n  git -C %s log %s..HEAD      # see the stranded commits\n  git -C %s branch <name> HEAD      # keep them on a branch\n  # merge/cherry-pick onto %s or push, then retry moe sync",
				e.Path, git.ShortSHA(headSHA), branch, e.Path, branch, e.Path, branch,
			)
		}
	}

	// Leave detached HEAD — common after `git submodule update` —
	// behind by checking out the branch. A no-op if already on it.
	if out, err := git.Combined(subAbs, "checkout", branch); err != nil {
		return nil, fmt.Errorf("moe sync: checkout %s in %s: %w (%s)", branch, e.Path, err, out)
	}

	localSHA, err := git.HEAD(subAbs)
	if err != nil {
		return nil, fmt.Errorf("moe sync: head of %s: %w", e.Path, err)
	}
	remoteSHA, err := git.RevParse(subAbs, "refs/remotes/origin/"+branch)
	if err != nil {
		return nil, fmt.Errorf("moe sync: head of origin/%s in %s: %w", branch, e.Path, err)
	}
	if localSHA != remoteSHA {
		if out, err := git.Combined(subAbs, "merge-base", "--is-ancestor", localSHA, remoteSHA); err != nil {
			_ = out
			return nil, fmt.Errorf(
				"moe sync: %s %s has diverged from origin — refusing to sync.\n\nRecovery:\n  git -C %s log origin/%s..HEAD   # see local-only commits\n  # decide whether to push, reset, or stash, then retry moe sync",
				e.Path, branch, e.Path, branch,
			)
		}
		if out, err := git.Combined(subAbs, "merge", "--ff-only", "refs/remotes/origin/"+branch); err != nil {
			return nil, fmt.Errorf("moe sync: ff %s in %s: %w (%s)", branch, e.Path, err, out)
		}
	}

	newHead, err := git.HEAD(subAbs)
	if err != nil {
		return nil, fmt.Errorf("moe sync: head of %s: %w", e.Path, err)
	}
	linkedSHA, err := GitlinkSHA(root, e.Path)
	if err != nil {
		return nil, fmt.Errorf("moe sync: gitlink of %s: %w", e.Path, err)
	}
	if newHead == linkedSHA {
		return nil, nil
	}
	return &pointerBump{Path: e.Path, FromSHA: linkedSHA, ToSHA: newHead}, nil
}

// BumpProjectPointers walks every [submodule] in .gitmodules, brings
// its tracking branch up to origin, and stages the gitlink update in
// bureaucracy when the submodule moved. If anything was staged,
// commits it with a message listing what advanced. Aborts on the
// first failure without committing or mutating further submodules.
func BumpProjectPointers(root string, stdout io.Writer) error {
	entries, err := parseGitmodules(filepath.Join(root, ".gitmodules"))
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}

	var bumps []pointerBump
	for _, e := range entries {
		bump, err := advanceSubmodule(context.Background(), root, e, stdout, nil)
		if err != nil {
			return err
		}
		if bump != nil {
			bumps = append(bumps, *bump)
		}
	}
	if len(bumps) == 0 {
		return nil
	}

	// Stage every bumped submodule, then commit once. Stage here
	// rather than inside the per-submodule loop so a late abort can't
	// leave bureaucracy with a half-applied index.
	paths := make([]string, 0, len(bumps))
	for _, b := range bumps {
		if out, err := git.Combined(root, "add", b.Path); err != nil {
			return fmt.Errorf("moe sync: git add %s: %w (%s)", b.Path, err, out)
		}
		paths = append(paths, b.Path)
	}
	// Scope the commit to just the gitlink paths so any unrelated
	// changes the operator already had staged don't get swept into a
	// "Bump project pointers" commit by accident.
	commitArgs := append([]string{"commit", "-m", pointerBumpCommitMessage(bumps, "" /*`moe sync` is an operator verb*/), "--"}, paths...)
	if out, err := git.Combined(root, commitArgs...); err != nil {
		return fmt.Errorf("moe sync: git commit: %w (%s)", err, out)
	}
	cliout.Printf(stdout, "moe sync: bumped %d project pointer(s)\n", len(bumps))
	return nil
}

// BumpOne is the single-project variant of BumpProjectPointers: it
// brings projects/<projectID>/src up to its tracking branch on origin
// and, when the gitlink moved, commits a "Bump project pointers"
// record for just that project. Returns nil — without committing —
// when projectID is absent from .gitmodules or the bump is a no-op.
//
// Called from the push merge path so the gitlink advances in lockstep
// with the ff-push that just landed, without sweeping in unrelated
// submodules whose dirty or diverged state could shadow the bump for
// the project the operator actually shipped.
//
// consent is the caller's MoE-Consent value — walkConsent() at both
// push call sites, so empty for an operator's own `moe push`. This is
// the one bump that lands *inside* a machine walk: it is scoped to
// projects/<id>/src, which puts it in the range the heartbeat's
// ride-exit walk reads, and a ride that ships a run would
// otherwise leave it there unmarked and freeze both cursors.
//
// ctx is shared by its Git transfers. A cancellable caller holds
// repolock and removes quarantined init residue with cleanup.Remove
// after releasing it.
func BumpOne(ctx context.Context, root, projectID, consent string, stdout io.Writer, cleanup *project.MaterializeCleanup) error {
	target := project.SubmoduleDir(projectID)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("moe sync: update %s: %w", target, err)
	}

	entries, err := parseGitmodules(filepath.Join(root, ".gitmodules"))
	if err != nil {
		return err
	}
	var entry *gitmoduleEntry
	for i := range entries {
		if entries[i].Path == target {
			entry = &entries[i]
			break
		}
	}
	if entry == nil {
		return nil
	}

	bump, err := advanceSubmodule(ctx, root, *entry, stdout, cleanup)
	if err != nil {
		return err
	}
	if bump == nil {
		return nil
	}

	if out, err := git.Combined(root, "add", bump.Path); err != nil {
		return fmt.Errorf("moe sync: git add %s: %w (%s)", bump.Path, err, out)
	}
	commitArgs := []string{"commit", "-m", pointerBumpCommitMessage([]pointerBump{*bump}, consent), "--", bump.Path}
	if out, err := git.Combined(root, commitArgs...); err != nil {
		return fmt.Errorf("moe sync: git commit: %w (%s)", err, out)
	}
	cliout.Printf(stdout, "moe sync: bumped %d project pointer(s)\n", 1)
	return nil
}

// pointerBumpCommitMessage formats a bump set as a sync commit body.
// Format:
//
//	Bump project pointers
//
//	moe: 4562047..d077102
//	…
//
//	MoE-Consent: dynamic
//
// consent is empty for `moe sync` and for an operator's own push, and
// the message is then byte-identical to what it was before the trailer
// existed. It carries no MoE-Document, so the journal index's push-record
// arm — which needs Document: push as well as the subject — never reads
// this as a ship.
func pointerBumpCommitMessage(bumps []pointerBump, consent string) string {
	sort.Slice(bumps, func(i, j int) bool { return bumps[i].Path < bumps[j].Path })
	var sb strings.Builder
	sb.WriteString("Bump project pointers\n\n")
	for _, b := range bumps {
		id := projectIDForSubmodulePath(b.Path)
		if id == "" {
			id = b.Path
		}
		fmt.Fprintf(&sb, "%s: %s..%s\n", id, git.ShortSHA(b.FromSHA), git.ShortSHA(b.ToSHA))
	}
	if consent != "" {
		sb.WriteString("\n")
		sb.WriteString(trailers.Block{Consent: consent}.String())
	}
	return sb.String()
}

// GHTimeout bounds every `gh` call made through GH. Exported so tests in
// packages that drive GH through a fake gh on PATH can shorten it.
var GHTimeout = 15 * time.Second

// GH shells out to the `gh` CLI and returns its stdout. Every call is
// bounded by GHTimeout: serve's heartbeat runs these reads on its one
// goroutine, and a stalled GitHub would otherwise hold the tick — reap,
// gc, every project's verdict — with nothing logged. A timeout comes
// back as an error wrapping context.DeadlineExceeded, which the
// reconcile walk keys on to leave a run `pushed` for the next tick.
//
// Stderr is kept separate from stdout so gh chatter can't corrupt a
// JSON parse; its trimmed text is folded into the error. WaitDelay
// only, no process-group kill: `gh` is one Go process with no helper
// child to inherit the pipe.
func GH(args ...string) ([]byte, error) {
	return GHContext(context.Background(), args...)
}

// GHContext also honors cancellation by the caller.
func GHContext(parent context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, GHTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.WaitDelay = time.Second
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, fmt.Errorf("gh CLI not found on PATH; install https://cli.github.com/")
		}
		// The terminal can interrupt gh directly before the ship's
		// signal watcher cancels the parent context.
		if errors.Is(ctx.Err(), context.Canceled) || (parent.Done() != nil && ghInterrupted(err)) {
			return nil, fmt.Errorf("gh %s: %w", strings.Join(args, " "), context.Canceled)
		}
		if ctx.Err() != nil {
			// cmd.Run reports a bare "signal: killed" here; say why.
			return nil, fmt.Errorf("gh %s: timed out after %s: %w", strings.Join(args, " "), GHTimeout, ctx.Err())
		}
		return nil, fmt.Errorf("gh %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

func ghInterrupted(err error) bool {
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return false
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return false
	}
	switch status.Signal() {
	case syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP:
		return true
	}
	return false
}

// PRStateOf reads the PR state and comparison endpoints through GH.
func PRStateOf(prURL string) (*PRState, error) {
	raw, err := GH("pr", "view", prURL, "--json", "state,mergeCommit,baseRefOid,headRefOid")
	if err != nil {
		return nil, err
	}
	var s PRState
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("parse gh pr view output: %w", err)
	}
	return &s, nil
}

// PRFilesOf reads the changed paths and reported total. A nil slice means
// the array was absent. On a malformed entry, the returned prefix and total
// can still be used to check a Git comparison.
func PRFilesOf(prURL string) ([]string, *int, error) {
	raw, err := GH("pr", "view", prURL, "--json", "files,changedFiles")
	if err != nil {
		return nil, nil, err
	}
	var reply struct {
		Files        json.RawMessage `json:"files"`
		ChangedFiles json.RawMessage `json:"changedFiles"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, nil, fmt.Errorf("parse gh PR file list: %w", err)
	}
	var count *int
	var countErr error
	if reply.ChangedFiles != nil {
		if err := json.Unmarshal(reply.ChangedFiles, &count); err != nil {
			count = nil
			countErr = fmt.Errorf("parse gh PR changedFiles: %w", err)
		}
	}
	if reply.Files == nil {
		return nil, count, countErr
	}

	var files []json.RawMessage
	if err := json.Unmarshal(reply.Files, &files); err != nil {
		return nil, count, fmt.Errorf("parse gh PR files: %w", err)
	}
	if files == nil {
		return nil, count, countErr
	}
	paths := make([]string, 0, len(files))
	seen := make(map[string]bool, len(files))
	for i, rawFile := range files {
		var file struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(rawFile, &file); err != nil {
			return paths, count, fmt.Errorf("parse gh PR file entry %d: %w", i+1, err)
		}
		if file.Path == "" || seen[file.Path] {
			return paths, count, fmt.Errorf("gh PR file entry %d has an empty or repeated path", i+1)
		}
		seen[file.Path] = true
		paths = append(paths, file.Path)
	}
	return paths, count, countErr
}

// rebaseRecoveryError builds the refuse-with-recovery message used
// when the bureaucracy worktree has a rebase paused — either because
// a just-run pull hit a conflict, or because a previous sync left
// one behind. Names any dirty/unmerged paths from `git status` so the
// operator knows exactly what to look at; resolution stays plain git.
func rebaseRecoveryError(root string) error {
	var sb strings.Builder
	fmt.Fprintf(&sb, "moe sync: a git rebase is in progress in %s — refusing to sync.", root)
	if entries, err := git.Status(root); err == nil && len(entries) > 0 {
		sb.WriteString("\n")
		for _, e := range entries {
			fmt.Fprintf(&sb, "\n  %s %s", e.XY, e.Path)
		}
	}
	fmt.Fprintf(&sb, "\n\nRecovery:\n  cd %s\n  git status                # inspect conflicts\n  # resolve, then:\n  git rebase --continue     # or: git rebase --abort\n  moe sync                  # retry once the rebase is gone", root)
	return errors.New(sb.String())
}

// AutoPull refreshes the journal before stage admission. A pull failure
// allows offline work only after the local recovery checks pass. The
// caller holds repolock across the checks, pull and any abort.
func AutoPull(root string, headless bool, stdout, stderr io.Writer) error {
	pullErr, err := pullJournal(root, headless, stdout, stderr)
	if err != nil {
		return err
	}
	if pullErr != nil {
		cliout.Printf(stderr, "[auto-sync skipped] git pull failed: %v — working offline\n", pullErr)
	}
	return nil
}

// PullRebase refreshes the journal for explicit sync under the caller's
// repolock. It leaves a paused rebase for manual recovery.
func PullRebase(root string, stdout, stderr io.Writer) error {
	pullErr, err := pullJournal(root, false, stdout, stderr)
	if err != nil {
		return err
	}
	if pullErr != nil {
		return fmt.Errorf("git pull: %w", pullErr)
	}
	return nil
}

// pullJournal returns a pull error separately only when the index is usable
// and there is no paused rebase. Callers can then decide whether to work offline.
func pullJournal(root string, headless bool, stdout, stderr io.Writer) (pullErr, refusal error) {
	paused, err := inspectPullRebase(root)
	if err != nil {
		return nil, err
	}
	if paused {
		return nil, rebaseRecoveryError(root)
	}
	if err := checkPullIndex(root, false); err != nil {
		return nil, err
	}
	if !HasUpstream(root) {
		return nil, nil
	}

	pullErr = pullRebaseWithRetry(root, stdout, stderr)
	paused, err = inspectPullRebase(root)
	if err != nil {
		if pullErr != nil {
			err = errors.Join(fmt.Errorf("git pull failed: %w", pullErr), err)
		}
		return nil, err
	}
	if paused {
		if headless && pullErr != nil {
			return nil, abortStagePullRebase(root, stderr, pullErr)
		}
		return nil, rebaseRecoveryError(root)
	}
	// Check after Git's retry policy has settled. Even a successful pull
	// can leave conflicts restoring the draft once the rebase is done.
	if err := checkPullIndex(root, pullErr == nil); err != nil {
		if pullErr != nil {
			err = errors.Join(err, fmt.Errorf("git pull failed: %w", pullErr))
		}
		return nil, err
	}
	return pullErr, nil
}

func checkPullIndex(root string, pullSucceeded bool) error {
	unmerged, err := journalIndexUnmerged(context.Background(), root)
	if err != nil {
		return fmt.Errorf("cannot inspect the bureaucracy index in %s: %w", root, err)
	}
	if !unmerged {
		return nil
	}
	recovery := "Run git status and git stash list there, then resolve and mark the affected paths and retry the original command."
	if pullSucceeded {
		return fmt.Errorf("unmerged index in %s after git pull. Restoring a local draft can conflict even when the branch updated. %s", root, recovery)
	}
	return fmt.Errorf("unmerged index in %s. %s", root, recovery)
}

// pullRebaseWithRetry streams the bureaucracy pull and handles a tracking-ref
// collision with serve's pusher.
//
// The command line:
//
//   - --rebase --autostash so two machines committing between syncs
//     reconcile to a linear sequence; rebase preserves MoE-* trailers
//     on replayed commits, which every trailer-aware reader relies on.
//     A conflict replaying commits pauses the rebase. Restoring the
//     draft can leave an unmerged index after the rebase finishes.
//   - --no-recurse-submodules, explicit so a user-side
//     pull.recurseSubmodules / submodule.recurse can't re-enable it:
//     rebase preflights submodule touches in upstream..HEAD and aborts
//     when a local commit moves a gitlink, which sync's own bump
//     commits routinely do. The recursion work (fetch each submodule,
//     match its worktree to the gitlink) is BumpProjectPointers'.
//   - -c advice.skippedCherryPicks=false: rebasing a local "Bump project
//     pointers" commit over an identical bump another machine already
//     pushed makes git drop the duplicate patch and print two hints to
//     re-run with --reapply-cherry-picks. The dedup is correct and the
//     hints are actively misleading (reapplying would force a duplicate
//     bump back in), so the advice goes and the bare warning stays.
//
// The pull runs once more when it failed because serve's pusher, which
// pushes outside the repo lock, published our own history mid-fetch
// (pullOverLocalPush has the rule). The notice goes to stderr first,
// since git's "cannot lock ref" text from the first attempt has already
// streamed there and would otherwise read as the outcome.
func pullRebaseWithRetry(root string, stdout, stderr io.Writer) error {
	return pullOverLocalPush(root, func() error {
		return pullOnce(root, stdout, stderr)
	}, func(tracking, tip string) {
		cliout.Printf(stderr, "moe: %s moved to %s during the pull (a local push, usually moe serve) — retrying\n", tracking, git.ShortSHA(tip))
	})
}

var pullRebaseArgs = []string{"-c", "advice.skippedCherryPicks=false", "pull", "--rebase", "--autostash", "--no-recurse-submodules"}

// pullOnce runs the pull itself. A variable so call-site tests can put a
// collision in front of the real pull.
var pullOnce = func(root string, stdout, stderr io.Writer) error {
	return git.Stream(root, stdout, stderr, pullRebaseArgs...)
}

// pullOverLocalPush runs pull and runs it exactly once more when it
// failed because a local push moved the tracking ref during the fetch.
//
// A successful `git push` also writes the tracking ref
// (refs/remotes/origin/main). When it lands between a concurrent
// fetch's read of that ref and its update, the fetch refuses ("cannot
// lock ref … is at X but expected Y") and the pull dies before autostash
// or rebase start. A re-run fetches cleanly.
//
// The rule reads refs, never git's wording, mirroring
// PushOverLocalRival. A retry needs all of:
//
//   - an upstream whose tracking ref resolved before the pull (its
//     value is `before`);
//   - the pull failed, and no rebase is paused afterwards — a conflict
//     is the caller's to recover;
//   - the tracking ref now differs from `before`, and its new value is
//     HEAD or an ancestor of HEAD: a local push published our own
//     history. A fetch that succeeded before a later step failed leaves
//     the ref at a commit HEAD lacks, and a network or auth failure
//     leaves it where it was; both fail once.
//
// One retry is enough while the caller holds the repo lock: the
// colliding push left main not ahead of origin, journal commits need
// the lock, so the pusher has nothing to push during the second
// attempt. Its result is the result. retrying is told the tracking
// ref's short name and new value just before the retry.
func pullOverLocalPush(root string, pull func() error, retrying func(tracking, tip string)) error {
	up, tracked := readUpstream(root)
	err := pull()
	if err == nil || !tracked || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || git.IsIndexSettlementError(err) {
		return err
	}
	if paused, probeErr := git.RebaseInProgress(root); paused || probeErr != nil {
		return err
	}
	tip, resolveErr := git.ResolveCommit(root, up.tracking)
	if resolveErr != nil || tip == up.before {
		return err
	}
	if !git.Probe(root, "merge-base", "--is-ancestor", tip, "HEAD") {
		return err
	}
	if retrying != nil {
		retrying(strings.TrimPrefix(up.tracking, "refs/remotes/"), tip)
	}
	return pull()
}

func inspectPullRebase(root string) (bool, error) {
	paused, err := git.RebaseInProgress(root)
	if err != nil {
		return false, fmt.Errorf("cannot inspect rebase state in %s: %w", root, err)
	}
	return paused, nil
}

func abortStagePullRebase(root string, stderr io.Writer, pullErr error) error {
	output, err := abortPullRebase(context.Background(), root, git.StreamContext)
	if err == nil {
		cliout.Printf(stderr, "%s", output)
		return fmt.Errorf("stage did not start. The conflicting pull was aborted in %s. The next stage open will retry. Run moe sync to resolve the conflict manually: %w", root, pullErr)
	}
	return errors.Join(fmt.Errorf("stage did not start because git pull stopped with a rebase conflict: %w", pullErr), err)
}

// abortPullRebase is only for callers that proved their pull started the rebase.
func abortPullRebase(ctx context.Context, root string, stream func(context.Context, string, io.Writer, io.Writer, ...string) error) (string, error) {
	var output bytes.Buffer
	err := stream(ctx, root, &output, &output, "rebase", "--abort")
	if err == nil {
		return output.String(), nil
	}
	err = fmt.Errorf("abort failed in %s. Run git status there: %w", root, err)
	if output.Len() > 0 {
		err = fmt.Errorf("%w\n%s", err, strings.TrimSpace(output.String()))
	}
	if git.IsIndexSettlementError(err) {
		return "", err
	}
	paused, probeErr := inspectPullRebase(root)
	if paused {
		probeErr = rebaseRecoveryError(root)
	}
	return "", errors.Join(err, probeErr)
}

// Unpushed counts the commits local main holds that its upstream
// doesn't — the work PushMain is about to drain, and what both dashes
// report as "N unpushed".
//
// (0, nil) for the two states where nothing is owed and publishing
// would be wrong: no upstream configured (the normal local-only setup,
// and also what a rebase's detached HEAD reads as) and a paused rebase,
// where the worktree is mid-reconcile and HEAD is not a tip anyone
// should publish. An unreadable ahead-count is the one genuine failure
// — it means git could not answer about refs it should always be able
// to resolve.
//
// The rebase check is belt-and-braces for most of a rebase's life: git
// detaches HEAD while replaying, so `@{u}` doesn't resolve and the
// upstream check would answer 0 anyway. It earns its line at the edges,
// where the branch ref has already moved but the rebase state dir is
// still there — a window where HEAD is attached, main is cleanly ahead,
// and the tip is nonetheless not one to publish.
//
// One predicate, three callers: serve's pusher acts on it, and both
// dashes report it. What counts as unpushed can't drift between the
// loop that does the pushing and the surfaces that say whether it has.
func Unpushed(root string) (int, error) {
	if paused, _ := git.RebaseInProgress(root); paused {
		return 0, nil
	}
	upstream := git.Upstream(root)
	if upstream == "" {
		return 0, nil
	}
	return git.AheadOf(root, upstream, "HEAD")
}

// PushMain drains local main to its upstream. It is the whole of the
// bureaucracy's write-edge to origin: journal verbs commit and return,
// and serve's pusher goroutine (internal/serve/pusher.go) calls this
// within a couple of seconds to land whatever accumulated.
//
// Plain `git push` — no submodule recursion (this never moves a
// gitlink, that's `moe sync`'s job) and no PR reconcile. Unlike the
// auto-push it replaced, failure comes back rather than being warned
// away: the pusher needs the error to back off, and git's stderr is
// folded in so the serve log says what origin actually refused.
//
// ctx bounds the push. Nobody is watching this one — a transport that
// black-holes would otherwise wedge the pusher's whole loop silently,
// since a hang never returns the error the back-off is keyed on.
//
// A push that loses the race to `moe sync` publishing the same history
// is retried once (PushOverLocalRival), so it lands as a quiet success
// rather than a failure that starts the back-off.
func PushMain(ctx context.Context, root string) error {
	return PushOverLocalRival(ctx, root, func() error {
		out, err := git.CombinedContext(ctx, root, "push")
		if err == nil {
			return nil
		}
		// A killed push prints nothing, and a bare "()" reads like git had
		// something to say and we lost it.
		if out == "" {
			return fmt.Errorf("git push: %w", err)
		}
		return fmt.Errorf("git push: %w (%s)", err, out)
	}, nil)
}

// rivalProbeTimeout bounds PushOverLocalRival's ls-remote. Baked, not
// configurable: a probe that cannot answer in this long means the
// transport is the problem, and the original push error says so.
const rivalProbeTimeout = 20 * time.Second

// PushOverLocalRival runs push, a push of the bureaucracy root's
// checked-out branch to its upstream, and runs it exactly once more
// when it failed because origin moved during the push to a commit local
// main already contains.
//
// That is the shape two local pushes of the same history leave:
// `moe sync` commits a pointer bump, serve's pusher sees main ahead and
// pushes it, and sync's own push reaches origin second. Both asked
// origin to move main from the same old tip; the winner's lands and the
// loser's is refused by the server's compare-and-swap ("cannot lock
// ref … is at X but expected Y"), with nothing left to publish.
//
// The rule reads refs, never git's wording, which differs between
// GitHub and plain git. A retry needs all of:
//
//   - an upstream with a resolvable tracking ref before the push (its
//     value is `before`); a first `-u` push has no rival to lose to;
//   - origin's tip for the upstream branch, asked with a bounded
//     ls-remote, answered;
//   - that tip differs from `before`, so origin moved under this push —
//     an auth failure, a dropped network, a declining hook or branch
//     protection leave origin where it was and fail once, as before;
//   - that tip is HEAD or an ancestor of HEAD, judged locally, so the
//     retry is a no-op or a plain fast-forward. Another machine's
//     divergent push names a commit local main lacks (often one this
//     repo has never seen) and fails once, for `moe sync` to pull.
//
// The retry re-runs push rather than declaring success from the tip:
// sync's push recurses into submodules and the pusher's does not, so
// only git can say the whole push is done. Its result is the result.
// retrying, when non-nil, is told the tip just before the retry.
func PushOverLocalRival(ctx context.Context, root string, push func() error, retrying func(tip string)) error {
	up, tracked := readUpstream(root)
	err := push()
	if err == nil || !tracked {
		return err
	}
	tip, answered := remoteTip(ctx, root, up)
	if !answered || tip == "" || tip == up.before {
		return err
	}
	if !git.Probe(root, "merge-base", "--is-ancestor", tip, "HEAD") {
		return err
	}
	if retrying != nil {
		retrying(tip)
	}
	return push()
}

// upstreamTarget names where a plain push of the checked-out branch
// goes: the remote and its branch ref, the local tracking ref, and that
// ref's commit before the push or pull.
type upstreamTarget struct {
	remote, ref, tracking, before string
}

// readUpstream resolves the checked-out branch's upstream. False for
// a detached HEAD, no upstream, or a tracking ref that doesn't resolve —
// every case where there is no `before` to compare origin against.
func readUpstream(root string) (upstreamTarget, bool) {
	branch, err := git.Output(root, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		return upstreamTarget{}, false
	}
	out, err := git.Output(root, "for-each-ref",
		"--format=%(upstream)%00%(upstream:remotename)%00%(upstream:remoteref)",
		strings.TrimSpace(branch))
	if err != nil {
		return upstreamTarget{}, false
	}
	fields := strings.Split(strings.TrimSpace(out), "\x00")
	if len(fields) != 3 || fields[0] == "" || fields[1] == "" || fields[2] == "" {
		return upstreamTarget{}, false
	}
	before, err := git.ResolveCommit(root, fields[0])
	if err != nil {
		return upstreamTarget{}, false
	}
	return upstreamTarget{remote: fields[1], ref: fields[2], tracking: fields[0], before: before}, true
}

// remoteTip asks the upstream remote where its branch is now, under
// rivalProbeTimeout. ("", true) is an answer: the branch is gone.
// Any failure to answer is (_, false).
func remoteTip(ctx context.Context, root string, up upstreamTarget) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, rivalProbeTimeout)
	defer cancel()
	out, err := git.OutputContext(ctx, root, "ls-remote", "--", up.remote, up.ref)
	if err != nil {
		return "", false
	}
	// ls-remote patterns match on trailing path components, so take
	// only the line naming the ref exactly.
	for line := range strings.SplitSeq(out, "\n") {
		sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && ref == up.ref {
			return sha, true
		}
	}
	return "", true
}

// DeleteRemoteBranch asks GitHub to drop refs/heads/<branch> from
// repo via `gh api DELETE`. A 422 with "Reference does not exist" is
// treated as success (someone — auto-delete on merge, an earlier
// reconcile — already removed it).
func DeleteRemoteBranch(repo, branch string) error {
	_, err := GH("api", "--method", "DELETE",
		"/repos/"+repo+"/git/refs/heads/"+branch,
		"--silent",
	)
	if err == nil {
		return nil
	}
	// GH folds gh's stderr into the error text, which is where the 422
	// body lands.
	if strings.Contains(err.Error(), "Reference does not exist") {
		return nil
	}
	return fmt.Errorf("delete remote %s: %w", branch, err)
}
