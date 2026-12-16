package rundiff

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/git"
)

// ReviewFile is a literal base path nominated in a stage gate.
type ReviewFile struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ValidPath accepts literal Git file paths without changing their bytes.
func ValidPath(path string) bool {
	if strings.ContainsRune(path, 0) {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

var ErrBasePath = errors.New("no such file at the base")

// BaseFile describes one exact entry at a server-resolved base commit.
type BaseFile struct {
	Path, Blob, Mode string
}

func ResolveBase(ctx context.Context, dir, base, path string) (BaseFile, error) {
	if !ValidPath(path) {
		return BaseFile{}, fmt.Errorf("%w: enter a repository-relative filename", ErrBasePath)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := git.Inspect(ctx, dir, 64<<10, "--literal-pathspecs", "ls-tree", "-z", "--full-tree", base, "--", path)
	if err != nil {
		return BaseFile{}, err
	}
	if !strings.HasSuffix(out, "\x00") {
		return BaseFile{}, ErrBasePath
	}
	meta, name, ok := strings.Cut(strings.TrimSuffix(out, "\x00"), "\t")
	fields := strings.Fields(meta)
	if !ok || name != path || len(fields) != 3 {
		return BaseFile{}, ErrBasePath
	}
	mode, kind, id := fields[0], fields[1], fields[2]
	switch {
	case mode == "160000" && kind == "commit":
	case (mode == "100644" || mode == "100755" || mode == "120000") && kind == "blob":
	default:
		return BaseFile{}, ErrBasePath
	}
	return BaseFile{Path: path, Blob: id, Mode: mode}, nil
}

// BaseLine carries a byte-bounded prefix and the state of the full line.
type BaseLine struct {
	Number             int
	Text, FirstContent string
	Clipped, Nonblank  bool
}

const (
	BaseLineBytes   = 8 << 10
	BaseWindowBytes = 256 << 10
)

// ScanBase visits numbered lines until visit returns false, keeping a
// prefix of at most lineBytes per line. The first
// 8 KiB determine whether a regular blob is text. A gitlink has no blob
// in this repository and a symlink's blob holds its target text.
func ScanBase(ctx context.Context, dir string, f BaseFile, lineBytes int, visit func(BaseLine) bool) (note string, err error) {
	if f.Mode == "160000" {
		return "Submodule pointer. There are no lines to show.", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = git.ReadLocalBlob(ctx, dir, f.Blob, func(r io.Reader) (bool, error) {
		reader := bufio.NewReaderSize(r, BaseLineBytes)
		probe, probeErr := reader.Peek(BaseLineBytes)
		if probeErr != nil && !errors.Is(probeErr, io.EOF) {
			return false, probeErr
		}
		switch {
		case len(probe) == 0:
			note = "Empty file."
			return true, nil
		case f.Mode != "120000" && bytes.IndexByte(probe, 0) >= 0:
			note = "Binary file. There are no lines to show."
			return errors.Is(probeErr, io.EOF), nil
		}

		var text []byte
		line := BaseLine{Number: 1}
		for {
			part, readErr := reader.ReadSlice('\n')
			eof := errors.Is(readErr, io.EOF)
			if eof && len(part) == 0 && !line.Clipped && len(text) == 0 {
				return true, nil
			}
			if readErr != nil && !eof && !errors.Is(readErr, bufio.ErrBufferFull) {
				return false, readErr
			}
			part = bytes.TrimSuffix(part, []byte{'\n'})
			if !line.Nonblank {
				content := bytes.TrimLeftFunc(part, unicode.IsSpace)
				if len(content) != 0 {
					line.Nonblank = true
					if len(text)+len(part)-len(content) >= lineBytes {
						line.FirstContent = string(content)
					}
				}
			}
			take := min(len(part), lineBytes-len(text))
			text = append(text, part[:take]...)
			line.Clipped = line.Clipped || take < len(part)
			if errors.Is(readErr, bufio.ErrBufferFull) {
				continue
			}
			if line.Clipped {
				for len(text) > 0 && !utf8.Valid(text[max(0, len(text)-utf8.UTFMax):]) {
					_, size := utf8.DecodeLastRune(text)
					if size != 1 || text[len(text)-1] < utf8.RuneSelf {
						break
					}
					text = text[:len(text)-1]
				}
			}
			line.Text = string(text)
			if !visit(line) || eof {
				return eof, nil
			}
			text = text[:0]
			line = BaseLine{Number: line.Number + 1}
		}
	})
	return note, err
}

type BaseWindow struct {
	Rows []BaseLine
	Next int
	Note string
}

// ReadBaseWindow bounds a rendered page by lines and bytes.
func ReadBaseWindow(ctx context.Context, dir string, f BaseFile, start int) (BaseWindow, error) {
	var w BaseWindow
	bytesLeft := BaseWindowBytes
	note, err := ScanBase(ctx, dir, f, BaseLineBytes, func(line BaseLine) bool {
		if line.Number < start {
			return true
		}
		if len(w.Rows) == MaxRows || len(line.Text) > bytesLeft {
			w.Next = line.Number
			return false
		}
		line.FirstContent = ""
		w.Rows = append(w.Rows, line)
		bytesLeft -= len(line.Text)
		return true
	})
	w.Note = note
	if err == nil && note == "" && len(w.Rows) == 0 {
		w.Note = "There are no lines at this position."
	}
	return w, err
}

// LocateBaseRange follows a collapsed quote to its nearest containing
// range of the original length. The search retains only the tail that
// could still be part of the next match.
func LocateBaseRange(ctx context.Context, dir string, f BaseFile, quote string, start, end int) (int, int, bool, error) {
	q := strings.Join(strings.Fields(quote), " ")
	span := end - start
	var tail string
	var numbers []int
	last, best, distance := 0, 0, 0
	_, err := ScanBase(ctx, dir, f, BaseLineBytes, func(line BaseLine) bool {
		last = line.Number
		text := strings.Join(strings.Fields(line.Text), " ")
		if text == "" || q == "" {
			return true
		}
		if tail != "" {
			tail += " "
			numbers = append(numbers, line.Number)
		}
		at := len(tail)
		joined := tail + text
		for from := 0; from < len(joined); {
			match := strings.Index(joined[from:], q)
			if match < 0 {
				break
			}
			pos := from + match
			from = pos + 1
			if pos+len(q) <= at {
				continue
			}
			first := line.Number
			if pos < at {
				first = numbers[pos]
			}
			low := max(1, line.Number-span)
			if low > first {
				continue
			}
			candidate := min(max(start, low), first)
			dist := max(candidate-start, start-candidate)
			if best == 0 || dist < distance || dist == distance && candidate < best {
				best, distance = candidate, dist
			}
		}
		keep := min(len(q)-1, len(joined))
		keptFrom := len(joined) - keep
		numbers = numbers[min(keptFrom, at):]
		for len(numbers) < keep {
			numbers = append(numbers, line.Number)
		}
		tail = joined[keptFrom:]
		return true
	})
	if err != nil || last == 0 {
		return 0, 0, true, err
	}
	if best > 0 && span < last {
		best = min(best, last-span)
		return best, best + span, false, nil
	}
	start = min(start, last)
	return start, start + min(span, last-start), true, nil
}
