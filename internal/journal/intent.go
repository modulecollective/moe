package journal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/git"
)

// intentVersion 1 was the publish-first rollback receipt of earlier
// binaries; it is refused, never read.
const intentVersion = 2

// intent is step 5: enough to decide after a crash whether the commit landed
// and to finish publishing it. No file bytes: the after-image is in the object
// store.
type intent struct {
	Version int
	Head    string
	Tree    string
	Message string // sha256 of the message as Git stores it
	Paths   []intentPath
}

type intentPath struct {
	Path   string
	Before entry
	After  entry
	Perm   fs.FileMode `json:",omitempty"`
}

func (in intent) pathNames() []string {
	out := make([]string, len(in.Paths))
	for i, p := range in.Paths {
		out[i] = p.Path
	}
	return out
}

func intentPathFor(root string) string {
	return filepath.Join(root, ".moe", "conversation", "effect.json")
}

func alternateIndexPath(root string) string {
	return filepath.Join(root, ".moe", "conversation", "effect-index")
}

func removeAlternateIndex(root string) error {
	p := alternateIndexPath(root)
	return errors.Join(removeIfExists(p), removeIfExists(p+".lock"))
}

func removeIfExists(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Guard refuses a mutation while an intent is unrecovered or a Git operation
// is paused in root (the *git.PausedError, unmarked). Probing the pause here
// lets run.Save and run.Stage refuse before writing or staging, so nothing is
// left for the operator's continue to fold in. Recovery belongs before the
// writer's first read, under the lock (repolock.With).
func Guard(root string) error {
	if err := guardIntent(root); err != nil {
		return err
	}
	if p, err := git.PausedOperation(root); err != nil {
		return err
	} else if p != nil {
		return p
	}
	return nil
}

// guardIntent is Guard without the pause probe, for Commit: a no-op change
// still succeeds during a pause, and a real one gets the marked refusal from
// refusePaused once Commit knows something would move.
func guardIntent(root string) error {
	_, err := os.Lstat(intentPathFor(root))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("journal: unfinished journal write %s requires recovery before mutation", intentPathFor(root))
}

func writeIntent(root string, in intent) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	path := intentPathFor(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := atomicfile.Write(path, body, 0o600); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func removeIntent(root string) error {
	if err := errors.Join(removeIfExists(intentPathFor(root)), removeAlternateIndex(root)); err != nil {
		return err
	}
	return syncDir(filepath.Dir(intentPathFor(root)))
}

func readIntent(root string) (intent, bool, error) {
	path := intentPathFor(root)
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return intent{}, false, nil
	}
	if err != nil {
		return intent{}, false, err
	}
	var probe struct{ Version int }
	if err := json.Unmarshal(body, &probe); err != nil || probe.Version != intentVersion {
		return intent{}, false, fmt.Errorf("journal: %s was not written by this version of moe (version %d); an earlier binary crashed mid-write. Check the run it names with git log and git status, then remove the file", path, probe.Version)
	}
	var in intent
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil {
		return intent{}, false, fmt.Errorf("journal: read %s: %w", path, err)
	}
	if d.Decode(new(any)) != io.EOF {
		return intent{}, false, fmt.Errorf("journal: trailing data in %s", path)
	}
	if in.Head == "" || in.Tree == "" || in.Message == "" || len(in.Paths) == 0 {
		return intent{}, false, fmt.Errorf("journal: incomplete intent %s", path)
	}
	for _, p := range in.Paths {
		if !validPath(p.Path) {
			return intent{}, false, fmt.Errorf("journal: intent %s names invalid path %q", path, p.Path)
		}
	}
	return in, true, nil
}

// Recover finishes or discards an interrupted Commit. It runs under the
// repository lock before any writer reads (repolock.With) and only ever rolls
// forward: an intent whose commit did not land is deleted; a landed commit is
// published; anything else is refused with files preserved.
func Recover(root string) error {
	in, found, err := readIntent(root)
	if err != nil || !found {
		return err
	}
	_, landed, err := confirm(root, in)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrOutcomeUnknown, intentPathFor(root), err)
	}
	if !landed {
		return removeIntent(root)
	}
	if err := git.ValidateWorktreeIndex(context.Background(), root); err != nil {
		return fmt.Errorf("recover journal intent %s: %w", intentPathFor(root), err)
	}
	if err := publish(root, in, nil); err != nil {
		return err
	}
	return removeIntent(root)
}
