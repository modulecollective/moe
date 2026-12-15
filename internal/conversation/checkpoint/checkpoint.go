// Package checkpoint restores the interrupted Git writes of conversation history
// and launch records under the shared journal lock. Only serve imports a spool.
package checkpoint

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/trailers"
)

// Directory is the conversation's tracked state, beside docket.txt at the
// bureaucracy root.
const Directory = "conversation"
const Version = 1

var idPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
var errMalformed = errors.New("conversation: malformed checkpoint")

// This is a short-lived rollback receipt, never conversation authority. It is
// removed after commit/rollback. A process can die between writing tracked bytes
// and updating HEAD; the spool alone cannot safely undo its leftover index.
type Receipt struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
	Before  string `json:"before"`
	Files   []File `json:"files"`
}

type File struct {
	Path    string `json:"path"`
	Before  []byte `json:"before"`
	Existed bool   `json:"existed"`
	Index   string `json:"index"`
	After   []byte `json:"after"`
}

func Path(root string) string {
	return filepath.Join(root, ".moe", "conversation", "checkpoint.json")
}

func Begin(root string, receipt Receipt) error {
	body, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	path := Path(root)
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
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(syncErr, closeErr); err != nil {
		return err
	}
	return syncCheckpointDir(root)
}

func syncCheckpointDir(root string) error {
	return SyncDirs(root, filepath.Dir(Path(root)))
}

// Sync newly created runtime names through their existing repository parent.
// Syncing file contents alone cannot make a new spool/checkpoint name durable.
func SyncDirs(root, leaf string) error {
	root = filepath.Clean(root)
	if rel, err := filepath.Rel(root, leaf); err != nil || !filepath.IsLocal(rel) {
		return errors.New("conversation: runtime directory is outside repository")
	}
	for path := filepath.Clean(leaf); ; path = filepath.Dir(path) {
		dir, err := os.Open(path)
		if err != nil {
			return err
		}
		if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
			return err
		}
		if path == root {
			return nil
		}
	}
}

func Remove(root string) error {
	if err := os.Remove(Path(root)); err != nil {
		return err
	}
	return syncCheckpointDir(root)
}

func validCheckpointPath(path string) bool {
	if path == Directory+"/state.json" {
		return true
	}
	rest, ok := strings.CutPrefix(path, Directory+"/")
	if !ok {
		return false
	}
	if name, ok := strings.CutPrefix(rest, "launches/"); ok {
		id, ok := strings.CutSuffix(name, ".json")
		return ok && idPattern.MatchString(id)
	}
	day, name, ok := strings.Cut(rest, "/")
	if !ok {
		return false
	}
	if _, err := time.Parse("2006-01-02", day); err != nil {
		return false
	}
	id, ok := strings.CutSuffix(name, ".jsonl")
	return ok && idPattern.MatchString(id)
}

// Guard refuses unscoped staging outside the recovery lock while a journal
// write is unfinished. Only its writer may stage the candidate files.
func Guard(root string) error {
	_, err := os.Stat(Path(root))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("conversation: unfinished checkpoint requires recovery before staging")
}

// Recover runs before a writer's first read under the shared repository lock.
// It restores file and index bytes, without executing or acknowledging a turn.
func Recover(root string) error {
	body, err := os.ReadFile(Path(root))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var pending Receipt
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if err := d.Decode(&pending); err != nil {
		return fmt.Errorf("%w: checkpoint receipt: %v", errMalformed, err)
	}
	if !utf8.Valid(body) || !errors.Is(d.Decode(new(any)), io.EOF) || pending.Version != Version || !idPattern.MatchString(pending.ID) || len(pending.Files) < 1 || len(pending.Files) > 2 {
		return fmt.Errorf("%w: checkpoint receipt", errMalformed)
	}
	oid, parseErr := hex.DecodeString(pending.Before)
	if parseErr != nil || (len(oid) != 20 && len(oid) != 32) {
		return fmt.Errorf("%w: checkpoint base", errMalformed)
	}
	before, err := git.RevParse(root, pending.Before+"^{commit}")
	if err != nil || before != pending.Before {
		return fmt.Errorf("%w: checkpoint base", errMalformed)
	}
	receipt, err := git.Output(root, "log", "-1", "--format=%H", "--grep", trailers.GrepPattern("MoE-Conversation-Checkpoint", pending.ID), "--")
	if err != nil {
		return err
	}
	if err := git.ValidateWorktreeIndex(context.Background(), root); err != nil {
		return fmt.Errorf("recover conversation checkpoint %s: %w", Path(root), err)
	}
	committed := strings.TrimSpace(receipt) != ""
	seen := map[string]bool{}
	var restore []File
	for _, f := range pending.Files {
		if !validCheckpointPath(f.Path) || seen[f.Path] {
			return fmt.Errorf("%w: checkpoint paths", errMalformed)
		}
		seen[f.Path] = true
		fields := strings.Fields(f.Index)
		if len(fields) != 0 && (len(fields) != 4 || fields[2] != "0" || fields[3] != f.Path) {
			return fmt.Errorf("%w: checkpoint index", errMalformed)
		}
		current, readErr := os.ReadFile(filepath.Join(root, f.Path))
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return readErr
		}
		exists := readErr == nil
		// Refuse later operator edits instead of treating private recovery state as
		// permission to overwrite anything now occupying these paths.
		if !(exists && bytes.Equal(current, f.After)) && !(exists == f.Existed && bytes.Equal(current, f.Before)) {
			return fmt.Errorf("conversation: checkpoint path changed since interruption: %s", f.Path)
		}
		index, err := git.Output(root, "ls-files", "-s", "--", f.Path)
		if err != nil {
			return err
		}
		if index != f.Index && strings.TrimSpace(index) != "" {
			indexFields := strings.Fields(index)
			if len(indexFields) != 4 || indexFields[0] != "100644" || indexFields[2] != "0" {
				return fmt.Errorf("conversation: checkpoint index changed: %s", f.Path)
			}
			staged, err := git.Output(root, "show", ":"+f.Path)
			if err != nil {
				return err
			}
			if !bytes.Equal([]byte(staged), f.After) {
				return fmt.Errorf("conversation: checkpoint index changed: %s", f.Path)
			}
		} else if strings.TrimSpace(index) == "" && strings.TrimSpace(f.Index) != "" {
			return fmt.Errorf("conversation: checkpoint index removed: %s", f.Path)
		}
		if committed {
			// A completed commit may have died before publishing its updated index.
			// Use its committed blobs, never rerun the operation or append old events.
			entry, err := git.Output(root, "ls-tree", "HEAD", "--", f.Path)
			if err != nil {
				return err
			}
			entryFields := strings.Fields(entry)
			if len(entryFields) != 4 || entryFields[0] != "100644" {
				return fmt.Errorf("conversation: committed checkpoint missing %s", f.Path)
			}
			canonical, err := git.Output(root, "show", "HEAD:"+f.Path)
			if err != nil {
				return err
			}
			if !bytes.Equal([]byte(canonical), f.After) {
				return fmt.Errorf("conversation: committed checkpoint subsequently changed: %s", f.Path)
			}
			restore = append(restore, File{Path: f.Path, Before: []byte(canonical), Existed: true, Index: entryFields[0] + " " + entryFields[2] + " 0\t" + f.Path + "\n"})
		} else {
			changed, err := git.Output(root, "diff", pending.Before, "HEAD", "--name-only", "--", f.Path)
			if err != nil {
				return err
			}
			if strings.TrimSpace(changed) != "" {
				return fmt.Errorf("conversation: uncommitted checkpoint base changed: %s", f.Path)
			}
			restore = append(restore, f)
		}
	}
	// Only after validating every file may recovery modify any of them.
	for _, f := range restore {
		if err := f.Restore(root); err != nil {
			return err
		}
	}
	return Remove(root)
}

func (s File) Restore(root string) error {
	fields := strings.Fields(s.Index)
	var indexErr error
	if len(fields) == 0 {
		indexErr = git.Run(root, "update-index", "--force-remove", "--", s.Path)
	} else {
		indexErr = git.Run(root, "update-index", "--add", "--cacheinfo", fields[0]+","+fields[1]+","+s.Path)
	}
	var fileErr error
	if s.Existed {
		fileErr = atomicfile.Write(filepath.Join(root, s.Path), s.Before, 0o600)
	} else if err := os.Remove(filepath.Join(root, s.Path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		fileErr = err
	}
	return errors.Join(indexErr, fileErr)
}
