//go:build linux

package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// StreamWithIsolatedIndex runs one unattended discovery write. The caller
// holds repolock across this operation and any subsequent recovery. Git can
// leave a lockfile on forced exit, so its writes go to a private copy while
// MoE holds the normal worktree index.lock. HEAD and checkout writes still
// belong to Git and may survive a failed command.
func StreamWithIsolatedIndex(ctx context.Context, dir string, stdout, stderr io.Writer, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ctx.Done() == nil {
		return errors.New("isolated Git index requires a cancellable context")
	}
	indexDir, err := discoveryIndexDir(ctx, dir)
	if err != nil {
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		return &indexSettlementError{fmt.Errorf("locate worktree index in %s: %w. Run git status to inspect the checkout", dir, err)}
	}
	index, err := lockDiscoveryIndex(indexDir)
	if err != nil {
		return index.failure(err)
	}
	defer index.root.Close()
	defer index.lock.Close()

	if err := index.prepare(); err != nil {
		return index.failure(errors.Join(err, index.release()))
	}
	if err := index.verifyOwnership(); err != nil {
		return index.failure(err)
	}
	commandErr := streamContext(ctx, dir, stdout, stderr, args, index.privatePath())
	if _, uncertain := errors.AsType[*headlessUnsettledError](commandErr); uncertain {
		return errors.Join(commandErr, index.failure(errors.New("Git process group exit is unconfirmed")))
	}
	if err := index.publish(); err != nil {
		return errors.Join(commandErr, index.failure(err))
	}
	if err := index.release(); err != nil {
		return errors.Join(commandErr, index.failure(err))
	}
	return commandErr
}

// ValidateWorktreeIndex checks the worktree index location and file type
// without opening the index or taking its lock. Git validates file contents.
func ValidateWorktreeIndex(ctx context.Context, worktree string) error {
	err := checkWorktreeIndex(ctx, worktree)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	return &indexSettlementError{fmt.Errorf("inspect worktree index in %s: %w. Fix the index path or override before running git status", worktree, err)}
}

func checkWorktreeIndex(ctx context.Context, worktree string) error {
	dir, err := discoveryIndexDir(ctx, worktree)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	_, err = regularIndex(root, "index")
	return err
}

func discoveryIndexDir(ctx context.Context, worktree string) (string, error) {
	if _, set := os.LookupEnv("GIT_INDEX_FILE"); set {
		return "", errors.New("unset GIT_INDEX_FILE before refreshing the journal")
	}
	out, err := OutputContext(ctx, worktree, "rev-parse", "--absolute-git-dir", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return "", err
	}
	gitDir, index, found := strings.Cut(strings.TrimSuffix(out, "\n"), "\n")
	if !found || !filepath.IsAbs(gitDir) || index != filepath.Join(gitDir, "index") {
		return "", fmt.Errorf("unexpected worktree index location %q (expected %s)", index, filepath.Join(gitDir, "index"))
	}
	resolved, err := filepath.EvalSymlinks(gitDir)
	if err != nil {
		return "", err
	}
	if resolved != gitDir {
		return "", fmt.Errorf("worktree Git directory %q resolves to %q", gitDir, resolved)
	}
	return gitDir, nil
}

type discoveryIndex struct {
	dir      string
	root     *os.Root
	dirInfo  os.FileInfo
	lock     *os.File
	live     os.FileInfo
	scratch  string
	tempInfo os.FileInfo
	copyInfo os.FileInfo
}

func lockDiscoveryIndex(dir string) (*discoveryIndex, error) {
	index := &discoveryIndex{dir: dir}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return index, err
	}
	index.root = root
	index.dirInfo, err = root.Stat(".")
	if err == nil {
		index.lock, err = root.OpenFile("index.lock", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	}
	if err != nil {
		root.Close()
	}
	return index, err
}

func (i *discoveryIndex) privatePath() string {
	return filepath.Join(i.dir, i.scratch, "index")
}

func (i *discoveryIndex) failure(err error) error {
	path := filepath.Join(i.dir, "index.lock")
	if i.scratch != "" {
		path += " and " + filepath.Join(i.dir, i.scratch)
	}
	return &indexSettlementError{fmt.Errorf("cannot settle the journal index: %w. Check Git processes and inspect %s before retrying. Run git status to inspect the checkout", err, path)}
}

func (i *discoveryIndex) prepare() error {
	var err error
	i.live, err = regularIndex(i.root, "index")
	if err != nil {
		return err
	}
	scratchPath, err := os.MkdirTemp(i.dir, "moe-discovery-index-")
	if err != nil {
		return err
	}
	i.scratch = filepath.Base(scratchPath)
	i.tempInfo, err = i.root.Lstat(i.scratch)
	if err != nil || i.live == nil {
		return err
	}
	private := filepath.Join(i.scratch, "index")
	if err := i.copyIndex(private); err != nil {
		return err
	}
	i.copyInfo, err = regularIndex(i.root, private)
	if err == nil && i.copyInfo == nil {
		return fmt.Errorf("private index copy disappeared at %s", i.privatePath())
	}
	return err
}

func (i *discoveryIndex) copyIndex(private string) error {
	src, err := i.root.Open("index")
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	if !sameIndex(i.live, info) {
		return fmt.Errorf("live index changed while opening %s", filepath.Join(i.dir, "index"))
	}
	dst, err := i.root.OpenFile(private, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, src)
	modeErr := dst.Chmod(info.Mode().Perm())
	if err := errors.Join(copyErr, modeErr, dst.Close()); err != nil {
		return err
	}
	return i.root.Chtimes(private, info.ModTime(), info.ModTime())
}

func regularIndex(root *os.Root, path string) (os.FileInfo, error) {
	info, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular index file", filepath.Join(root.Name(), path))
	}
	return info, nil
}

func sameIndex(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == b
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.Mode() == b.Mode() && a.ModTime().Equal(b.ModTime())
}

func requireSamePath(path string, info, held os.FileInfo, err error) error {
	if err != nil {
		return err
	}
	if held == nil || !os.SameFile(info, held) || info.Mode().Type() != held.Mode().Type() {
		return fmt.Errorf("%s changed identity", path)
	}
	return nil
}

func (i *discoveryIndex) verifyOwnership() error {
	dirInfo, err := os.Lstat(i.dir)
	if err := requireSamePath(i.dir, dirInfo, i.dirInfo, err); err != nil {
		return err
	}
	held, err := i.lock.Stat()
	if err != nil {
		return err
	}
	lockInfo, err := i.root.Lstat("index.lock")
	if err := requireSamePath(filepath.Join(i.dir, "index.lock"), lockInfo, held, err); err != nil {
		return err
	}
	if i.scratch != "" {
		privateInfo, err := i.root.Lstat(i.scratch)
		return requireSamePath(filepath.Join(i.dir, i.scratch), privateInfo, i.tempInfo, err)
	}
	return nil
}

func (i *discoveryIndex) publish() error {
	if err := i.verifyOwnership(); err != nil {
		return err
	}
	live, err := regularIndex(i.root, "index")
	if err != nil {
		return err
	}
	if !sameIndex(i.live, live) {
		return fmt.Errorf("live index changed at %s", filepath.Join(i.dir, "index"))
	}
	private := filepath.Join(i.scratch, "index")
	result, err := regularIndex(i.root, private)
	if err != nil {
		return err
	}
	if sameIndex(i.copyInfo, result) {
		return nil
	}
	if result == nil {
		return fmt.Errorf("private index disappeared at %s", i.privatePath())
	}
	// Git publishes complete indexes by rename. Its private index.lock,
	// which can survive cancellation, is never a publication candidate.
	if err := i.root.Rename(private, "index"); err != nil {
		return fmt.Errorf("publish private index %s: %w", i.privatePath(), err)
	}
	return nil
}

func (i *discoveryIndex) release() error {
	if err := i.verifyOwnership(); err != nil {
		return err
	}
	if i.scratch != "" {
		if err := i.root.RemoveAll(i.scratch); err != nil {
			return err
		}
	}
	return i.root.Remove("index.lock")
}
