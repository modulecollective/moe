package session

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/modulecollective/moe/internal/git"
)

// RecoveryState binds a recovery request to the branch, checkout, and claim
// it was inspected against. Ownership must also be checked immediately before
// mutation while the caller holds the invocation guard and repository lock.
type RecoveryState struct {
	Branch    string            `json:"branch"`
	Worktree  string            `json:"worktree,omitempty"`
	Tip       string            `json:"tip,omitempty"`
	Claim     *Claim            `json:"claim,omitempty"`
	Ownership string            `json:"ownership"`
	Unlanded  []string          `json:"unlanded,omitempty"`
	Changes   []git.StatusEntry `json:"changes,omitempty"`
	Revision  string            `json:"revision"`
	Evidence  string            `json:"uncertainty,omitempty"`
}

func InspectRecovery(s *Session, now time.Time) (RecoveryState, error) {
	pending, err := readClose(s)
	if err != nil {
		return RecoveryState{}, err
	}
	if pending != nil && s.WorktreePath == "" {
		withWorktree := *s
		withWorktree.WorktreePath = pending.Worktree
		s = &withWorktree
	}
	state := RecoveryState{Branch: s.Branch, Worktree: s.WorktreePath, Ownership: "unknown"}
	tip, err := sessionTip(s)
	if err != nil {
		return state, err
	}
	if pending != nil && tip == "" {
		tip = pending.Tip
	}
	state.Tip = tip
	claimPath := ClaimPath(s.Root, s.Project, s.Run, s.Doc)
	info, err := os.Lstat(claimPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		state.Ownership = "unclaimed"
		state.Evidence = "no recorded claim proves that the session owner stopped"
	case err != nil:
		return state, err
	case !info.Mode().IsRegular():
		return state, fmt.Errorf("session: claim %s is not a regular file", claimPath)
	default:
		claim, err := readClaim(claimPath)
		if err != nil {
			return state, err
		}
		if claim.Branch != s.Branch {
			state.Evidence = "claim identifies another session"
		} else {
			state.Claim = &claim
			switch {
			case claimDead(claim, now):
				state.Ownership = "stopped"
			case releasedClaim(claim):
				state.Ownership = "released"
				state.Evidence = "the claim was released but its owner's exit could not be established"
			default:
				state.Evidence = "recorded owner is live or its exit could not be established"
			}
		}
	}
	if tip != "" {
		commits, err := git.Output(s.Root, "log", "--format=%H", "main.."+tip, "--")
		if err != nil {
			return state, err
		}
		state.Unlanded = strings.Fields(commits)
	}
	var checkout, index string
	if s.WorktreePath != "" {
		if err := managedWorktree(s.Root, s.WorktreePath); err != nil {
			return state, err
		}
		info, err := os.Lstat(s.WorktreePath)
		if err == nil {
			readable, err := readableWorktree(s, true)
			if err != nil {
				return state, err
			}
			if readable {
				state.Changes, err = git.Status(s.WorktreePath)
				if err != nil {
					return state, err
				}
				index, err = git.Output(s.WorktreePath, "ls-files", "-v", "--stage", "-z")
				if err != nil {
					return state, err
				}
			}
			checkout, err = recoveryCheckoutRevision(s.WorktreePath, info, index, readable, &state.Changes)
			if err != nil {
				return state, err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return state, err
		}
	}
	body, err := json.Marshal(struct {
		State   RecoveryState
		Pending *pendingClose
	}{state, pending})
	if err != nil {
		return state, err
	}
	digest := sha256.New()
	fmt.Fprintf(digest, "%s\x00%s\x00%s", body, checkout, index)
	state.Revision = fmt.Sprintf("%x", digest.Sum(nil))
	return state, nil
}

// Status alone omits ignored files and cannot distinguish two edits with the
// same status. Hash the actual checkout and bind its physical identity as
// well as the Git link inside it. No symlink targets are followed.
func recoveryCheckoutRevision(path string, original os.FileInfo, index string, readable bool, changes *[]git.StatusEntry) (string, error) {
	type indexEntry struct {
		mode, oid    string
		skipWorktree bool
	}
	tracked := make(map[string]indexEntry)
	for entry := range strings.SplitSeq(strings.TrimSuffix(index, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		meta, name, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 || len(fields[0]) != 1 || !objectID.MatchString(fields[2]) {
			return "", fmt.Errorf("invalid session index entry: %q", entry)
		}
		if fields[3] == "0" {
			tracked[name] = indexEntry{fields[1], fields[2], fields[0] == "S" || fields[0] == "s"}
		}
	}
	listed := make(map[string]bool)
	for _, change := range *changes {
		listed[change.Path] = true
	}
	report := func(path, status string) {
		if readable && path != ".git" && !listed[path] {
			*changes = append(*changes, git.StatusEntry{Path: path, XY: status})
			listed[path] = true
		}
	}
	blobHash := func(oid string, size int64) hash.Hash {
		var blob hash.Hash = sha1.New()
		if len(oid) == 64 {
			blob = sha256.New()
		}
		fmt.Fprintf(blob, "blob %d\x00", size)
		return blob
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return "", err
	}
	defer root.Close()
	digest := sha256.New()
	err = fs.WalkDir(root.FS(), ".", func(rel string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if rel == "." && !os.SameFile(info, original) {
			return fmt.Errorf("session checkout was replaced: %s", path)
		}
		stat := info.Sys().(*syscall.Stat_t)
		fmt.Fprintf(digest, "%q %d %d %d\n", rel, info.Mode(), stat.Dev, stat.Ino)
		indexed, trackedPath := tracked[rel]
		delete(tracked, rel)
		oid := indexed.oid
		if trackedPath {
			var mode string
			switch {
			case info.IsDir():
				mode = "160000"
			case info.Mode()&os.ModeSymlink != 0:
				mode = "120000"
			case info.Mode().IsRegular():
				mode = "100644"
				if info.Mode()&0100 != 0 {
					mode = "100755"
				}
			}
			if mode != indexed.mode {
				report(rel, " M")
			}
		} else if !info.IsDir() {
			report(rel, "??")
		}
		switch {
		case info.IsDir():
			return nil
		case info.Mode()&os.ModeSymlink != 0:
			target, err := root.Readlink(rel)
			if err != nil {
				return err
			}
			fmt.Fprintf(digest, "%q\n", target)
			if trackedPath {
				blob := blobHash(oid, int64(len(target)))
				io.WriteString(blob, target)
				if fmt.Sprintf("%x", blob.Sum(nil)) != oid {
					report(rel, " M")
				}
			}
		case info.Mode().IsRegular():
			f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				return err
			}
			defer f.Close()
			opened, err := f.Stat()
			if err != nil {
				return err
			}
			if !os.SameFile(info, opened) {
				return fmt.Errorf("session checkout file was replaced: %s", rel)
			}
			content := sha256.New()
			var writer io.Writer = content
			var blob hash.Hash
			if trackedPath {
				blob = blobHash(oid, info.Size())
				writer = io.MultiWriter(content, blob)
			}
			if _, err := io.Copy(writer, f); err != nil {
				return err
			}
			current, err := root.Lstat(rel)
			if err != nil {
				return err
			}
			if !os.SameFile(info, current) || info.Size() != current.Size() || info.Mode() != current.Mode() || !info.ModTime().Equal(current.ModTime()) {
				return fmt.Errorf("session checkout file changed during inspection: %s", rel)
			}
			raw := content.Sum(nil)
			digest.Write(raw)
			if blob != nil && !listed[rel] && fmt.Sprintf("%x", blob.Sum(nil)) != oid {
				// Git stores the clean blob. A stopped checkout can legitimately
				// contain different bytes, such as CRLF generated during checkout.
				// Compare the expected checkout while binding the raw bytes above.
				expected, err := git.Output(path, "cat-file", "--filters", "--path="+rel, oid)
				if err != nil {
					return err
				}
				filtered := sha256.Sum256([]byte(expected))
				if !bytes.Equal(raw, filtered[:]) {
					report(rel, " M")
				}
			}
		default:
			return fmt.Errorf("session checkout contains an unsupported file type: %s", rel)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	var missing, skipped []string
	for name, indexed := range tracked {
		if indexed.skipWorktree {
			skipped = append(skipped, name)
		} else {
			missing = append(missing, name)
		}
	}
	if len(skipped) != 0 {
		// A skip flag set on an included path can conceal a real deletion.
		included, err := git.SparseIncluded(path, skipped)
		if err != nil {
			return "", err
		}
		missing = append(missing, included...)
	}
	slices.Sort(missing)
	for _, name := range missing {
		report(name, " D")
	}
	current, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !os.SameFile(original, current) || !original.ModTime().Equal(current.ModTime()) {
		return "", fmt.Errorf("session checkout changed during inspection: %s", path)
	}
	return fmt.Sprintf("%x", digest.Sum(nil)), nil
}
