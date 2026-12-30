package journal

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/modulecollective/moe/internal/git"
)

// ReadFilesAt reads regular files at one immutable revision in bounded
// batches. Missing paths have no entry. A non-regular path has a file error.
func ReadFilesAt(root, revision string, paths []string) (map[string]SnapshotFile, error) {
	files := make(map[string]SnapshotFile, len(paths))
	for start := 0; start < len(paths); start += 128 {
		end := min(start+128, len(paths))
		if err := readFilesAt(root, revision, paths[start:end], files); err != nil {
			return files, err
		}
	}
	return files, nil
}

type SnapshotFile struct {
	Body string
	Err  error
}

func readFilesAt(root, revision string, paths []string, files map[string]SnapshotFile) error {
	for _, path := range paths {
		if !validPath(path) {
			return refuse(path, "not a journal path")
		}
	}
	entries, err := treeEntries(root, revision, paths)
	if err != nil {
		return err
	}
	var batch strings.Builder
	var regular []string
	for _, path := range paths {
		e, exists := entries[path]
		if !exists {
			continue
		}
		if e.Mode != "100644" && e.Mode != "100755" {
			files[path] = SnapshotFile{Err: refuse(path, "not a regular file at %s", revision)}
			continue
		}
		regular = append(regular, path)
		batch.WriteString(e.OID + "\n")
	}
	if len(regular) == 0 {
		return nil
	}
	out, err := git.OutputInputLocal(root, []byte(batch.String()), "cat-file", "--batch")
	if err != nil {
		return err
	}
	for _, path := range regular {
		header, rest, _ := strings.Cut(out, "\n")
		fields := strings.Fields(header)
		if len(fields) == 2 && fields[0] == entries[path].OID && fields[1] == "missing" {
			files[path] = SnapshotFile{Err: fmt.Errorf("journal: blob for %s missing at %s", path, revision)}
			out = rest
			continue
		}
		if len(fields) != 3 || fields[0] != entries[path].OID || fields[1] != "blob" {
			return fmt.Errorf("journal: unexpected blob header %q for %s", header, path)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 || size >= len(rest) || rest[size] != '\n' {
			return fmt.Errorf("journal: invalid blob size for %s", path)
		}
		files[path] = SnapshotFile{Body: rest[:size]}
		out = rest[size+1:]
	}
	return nil
}
