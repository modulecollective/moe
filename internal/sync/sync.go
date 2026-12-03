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

// GitmoduleEntry is the parsed shape of one [submodule "..."] stanza
// in a .gitmodules file. Branch is a fallback for sync when
// project.json is unavailable.
type GitmoduleEntry struct {
	Name   string
	Path   string
	URL    string
	Branch string
}

// Bump records one submodule whose gitlink bureaucracy is about to
// advance. Path is repo-relative; FromSHA / ToSHA bound the move.
type Bump struct {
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
// otherwise. Thin wrapper around git.Upstream that swallows the error
// — any failure here means "no upstream" by convention.
func HasUpstream(dir string) bool {
	u, _ := git.Upstream(dir)
	return u != ""
}

// ParseGitmodules reads .gitmodules at path and returns one entry per
// [submodule "..."] stanza. A missing file returns (nil, nil).
func ParseGitmodules(path string) ([]GitmoduleEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("moe sync: open %s: %w", path, err)
	}
	defer f.Close()

	var entries []GitmoduleEntry
	var cur *GitmoduleEntry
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
				cur = &GitmoduleEntry{Name: name}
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

// ProjectIDForSubmodulePath extracts "<id>" from "projects/<id>/src".
// Returns "" if the path doesn't match the convention.
func ProjectIDForSubmodulePath(subPath string) string {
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
func resolveTrackingBranch(root string, e GitmoduleEntry) string {
	if id := ProjectIDForSubmodulePath(e.Path); id != "" {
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

// HeadSHA is git rev-parse HEAD scoped to dir.
func HeadSHA(dir string) (string, error) {
	return git.RevParse(dir, "HEAD")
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

// AdvanceSubmodule fetches origin, fast-forwards the tracking branch,
// and returns a Bump if the submodule's HEAD now differs from the
// gitlink bureaucracy has recorded. Returns (nil, nil) when already
// caught up. Refuses to touch a submodule with uncommitted changes,
// with local commits diverged from origin, or with a detached HEAD
// carrying commits that the tracking-branch checkout would orphan.
func AdvanceSubmodule(root string, e GitmoduleEntry, stdout io.Writer) (*Bump, error) {
	return advanceSubmodule(context.Background(), root, e, stdout, nil)
}

func advanceSubmodule(ctx context.Context, root string, e GitmoduleEntry, stdout io.Writer, cleanup *project.MaterializeCleanup) (*Bump, error) {
	subAbs := filepath.Join(root, e.Path)
	// Cold submodule: materialize it before fetching. Without this,
	// sync silently no-ops on projects that no one has opened a stage
	// against yet, and the operator only finds out at first stage open.
	// project.EnsureMaterialized is the universal "ensure before touch"
	// gate (see internal/project/materialize.go); it short-circuits when
	// src is already populated.
	if id := ProjectIDForSubmodulePath(e.Path); id != "" {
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
		headSHA, err := HeadSHA(subAbs)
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

	localSHA, err := HeadSHA(subAbs)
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

	newHead, err := HeadSHA(subAbs)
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
	return &Bump{Path: e.Path, FromSHA: linkedSHA, ToSHA: newHead}, nil
}

// BumpProjectPointers walks every [submodule] in .gitmodules, brings
// its tracking branch up to origin, and stages the gitlink update in
// bureaucracy when the submodule moved. If anything was staged,
// commits it with a message listing what advanced. Aborts on the
// first failure without committing or mutating further submodules.
func BumpProjectPointers(root string, stdout io.Writer) error {
	entries, err := ParseGitmodules(filepath.Join(root, ".gitmodules"))
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}

	var bumps []Bump
	for _, e := range entries {
		bump, err := AdvanceSubmodule(root, e, stdout)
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
// sweep-exit walk reads, and a sweep whose ride ships a run would
// otherwise leave it there unmarked and freeze both cursors.
func BumpOne(root, projectID, consent string, stdout io.Writer) error {
	return BumpOneContext(context.Background(), root, projectID, consent, stdout, nil)
}

// BumpOneContext is BumpOne with a shared context for its Git transfers.
// A cancellable caller holds repolock and removes quarantined init residue
// with cleanup.Remove after releasing it.
func BumpOneContext(ctx context.Context, root, projectID, consent string, stdout io.Writer, cleanup *project.MaterializeCleanup) error {
	target := project.SubmoduleDir(projectID)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("moe sync: update %s: %w", target, err)
	}

	entries, err := ParseGitmodules(filepath.Join(root, ".gitmodules"))
	if err != nil {
		return err
	}
	var entry *GitmoduleEntry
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
	commitArgs := []string{"commit", "-m", pointerBumpCommitMessage([]Bump{*bump}, consent), "--", bump.Path}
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
func pointerBumpCommitMessage(bumps []Bump, consent string) string {
	sort.Slice(bumps, func(i, j int) bool { return bumps[i].Path < bumps[j].Path })
	var sb strings.Builder
	sb.WriteString("Bump project pointers\n\n")
	for _, b := range bumps {
		id := ProjectIDForSubmodulePath(b.Path)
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

// RebaseInProgress reports whether a `git rebase` is paused in dir's
// worktree. True on either apply-style (`rebase-apply/`) or
// merge-style (`rebase-merge/`) rebases — `git pull --rebase` uses
// one or the other depending on backend. Goes through
// `git rev-parse --git-path` so it resolves correctly when .git is a
// file pointing into a shared gitdir (linked worktrees).
func RebaseInProgress(dir string) bool {
	for _, name := range []string{"rebase-merge", "rebase-apply"} {
		out, err := git.Output(dir, "rev-parse", "--git-path", name)
		if err != nil {
			continue
		}
		p := strings.TrimSpace(out)
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// RebaseRecoveryError builds the refuse-with-recovery message used
// when the bureaucracy worktree has a rebase paused — either because
// a just-run pull hit a conflict, or because a previous sync left
// one behind. Names any dirty/unmerged paths from `git status` so the
// operator knows exactly what to look at; resolution stays plain git.
func RebaseRecoveryError(root string) error {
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

// AutoPull is the session-open read-edge: pull bureaucracy's upstream
// onto local main before the operator's first edit lands on a stale
// canvas. Same pull command as `moe sync` (rebase + autostash, no
// submodule recursion — `BumpProjectPointers` is sync's job, not ours)
// but with a lighter failure policy. A rebase conflict refuses the
// open. Headless opens abort a rebase started by their own pull so
// the next open can retry. Other pull failures warn and allow offline
// work. The caller holds repolock across the checks, pull and abort.
//
// No upstream configured is a silent no-op — brand-new branches with
// no @{u} are common during local-only setup.
func AutoPull(root string, headless bool, stdout, stderr io.Writer) error {
	paused, err := autoPullRebaseState(root, headless)
	if err != nil {
		return err
	}
	if paused {
		return RebaseRecoveryError(root)
	}
	if !HasUpstream(root) {
		return nil
	}
	// -c advice.skippedCherryPicks=false: session-open auto-pull hits the
	// same patch-id dedup as `moe sync` when machine B opens a session
	// after machine A pushed a "Bump project pointers" commit — the
	// rebase drops the duplicate bump and git would otherwise print two
	// misleading --reapply-cherry-picks hints. Suppress the advice; keep
	// the bare warning. See doSync for the full rationale.
	if err := git.Stream(root, stdout, stderr, "-c", "advice.skippedCherryPicks=false", "pull", "--rebase", "--autostash", "--no-recurse-submodules"); err != nil {
		paused, probeErr := autoPullRebaseState(root, headless)
		if probeErr != nil {
			return fmt.Errorf("stage did not start after git pull failed: %w", errors.Join(err, probeErr))
		}
		if paused {
			if headless {
				return abortStagePullRebase(root, stderr, err)
			}
			return RebaseRecoveryError(root)
		}
		cliout.Printf(stderr, "[auto-sync skipped] git pull failed: %v — working offline\n", err)
		return nil
	}
	return nil
}

func autoPullRebaseState(root string, headless bool) (bool, error) {
	if !headless {
		return RebaseInProgress(root), nil
	}
	paused, err := git.RebaseInProgress(root)
	if err != nil {
		return false, fmt.Errorf("cannot inspect rebase state in %s: %w", root, err)
	}
	return paused, nil
}

func abortStagePullRebase(root string, stderr io.Writer, pullErr error) error {
	var output bytes.Buffer
	abortErr := git.Stream(root, &output, &output, "rebase", "--abort")
	if abortErr == nil {
		cliout.Printf(stderr, "%s", output.String())
		return fmt.Errorf("stage did not start. The conflicting pull was aborted in %s. The next stage open will retry. Run moe sync to resolve the conflict manually: %w", root, pullErr)
	}
	abortErr = fmt.Errorf("abort failed in %s. Run git status there: %w", root, abortErr)
	if output.Len() > 0 {
		abortErr = fmt.Errorf("%w\n%s", abortErr, strings.TrimSpace(output.String()))
	}
	paused, probeErr := autoPullRebaseState(root, true)
	if paused {
		probeErr = RebaseRecoveryError(root)
	}
	return errors.Join(fmt.Errorf("stage did not start because git pull stopped with a rebase conflict: %w", pullErr), abortErr, probeErr)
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
	if RebaseInProgress(root) {
		return 0, nil
	}
	upstream, _ := git.Upstream(root)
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
func PushMain(ctx context.Context, root string) error {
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
