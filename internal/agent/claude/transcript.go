// transcript.go is the thin seam over the `claude` CLI's on-disk
// session artifacts. Claude Code writes per-turn JSONL to
// <CLAUDE_CONFIG_DIR>/projects/<encoded-cwd>/<session-id>.jsonl; each
// stage turn copies that file into the document's per-agent thread
// file so the conversation lives in the bureaucracy repo alongside
// the document it produced. See designs/conversation-saving.md.
package claude

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// configDir returns the effective Claude Code config root — $CLAUDE_CONFIG_DIR
// when set, else ~/.claude. Empty string when neither is available (no home
// dir; unusual but possible in hermetic environments).
func configDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}

var cwdEncoder = strings.NewReplacer(string(os.PathSeparator), "-", ".", "-", "_", "-")

// encodeCwd returns the directory name Claude Code uses to bucket
// per-session JSONLs under <configDir>/projects. Claude encodes absCwd
// by mapping separators, dots and underscores to hyphens. For example,
// `/.moe/` becomes `--moe-`.
func encodeCwd(absCwd string) string { return cwdEncoder.Replace(absCwd) }

// canonicalTranscriptPath is the path Claude Code reads when you pass
// `--resume sessionID` from cwd: <configDir>/projects/<encodeCwd(cwd)>/<sessionID>.jsonl.
// Returned regardless of whether the file exists; callers stat it
// themselves to drive the migrate-or-re-mint decision. Returns "" when
// configDir is unavailable (no $HOME and no $CLAUDE_CONFIG_DIR), which
// callers should treat the same as "transcript not found here."
func canonicalTranscriptPath(cwd, sessionID string) string {
	root := configDir()
	if root == "" {
		return ""
	}
	return filepath.Join(root, "projects", encodeCwd(cwd), sessionID+".jsonl")
}

// transcriptPath returns the filesystem path of Claude Code's session log
// for sessionID, or "" if no log has been written yet. The lookup globs
// <config>/projects/*/<sessionID>.jsonl rather than reconstructing the
// encoded-cwd path. Recovery retains same-ID copies in old buckets, so
// this fallback can be ambiguous; prefer the active cwd when mirroring.
// The glob also tolerates drift in Claude's cwd-encoding scheme.
func transcriptPath(sessionID string) (string, error) {
	root := configDir()
	if root == "" {
		return "", nil
	}
	matches, err := filepath.Glob(filepath.Join(root, "projects", "*", sessionID+".jsonl"))
	if err != nil {
		return "", fmt.Errorf("claude: glob transcripts: %w", err)
	}
	if len(matches) == 0 {
		return "", nil
	}
	return matches[0], nil
}

// copyTranscript copies Claude Code's session transcript for sessionID to
// dest, preferring the canonical file for the active execution cwd. An empty
// cwd or absent canonical file falls back to the cross-bucket lookup. Creates
// dest's parent dir if needed. Returns (found, err): found is
// false when no transcript exists yet — a legitimate state (operator aborted
// before claude wrote anything, or ran on a different machine) that callers
// should treat as a no-op rather than an error.
func copyTranscript(sessionID, cwd, dest string) (bool, error) {
	var src string
	if cwd != "" {
		if canonical := canonicalTranscriptPath(cwd, sessionID); canonical != "" {
			switch _, err := os.Stat(canonical); {
			case err == nil:
				src = canonical
			case errors.Is(err, fs.ErrNotExist):
				// Encoding drift or a moved session can leave only an old bucket.
			default:
				return false, fmt.Errorf("claude: stat canonical transcript: %w", err)
			}
		}
	}
	if src == "" {
		var err error
		src, err = transcriptPath(sessionID)
		if err != nil {
			return false, err
		}
	}
	if src == "" {
		return false, nil
	}
	in, err := os.Open(src)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("claude: open transcript: %w", err)
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return false, fmt.Errorf("claude: mkdir thread dir: %w", err)
	}
	out, err := os.Create(dest)
	if err != nil {
		return false, fmt.Errorf("claude: create thread file: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return false, fmt.Errorf("claude: copy transcript: %w", err)
	}
	if err := out.Close(); err != nil {
		return false, fmt.Errorf("claude: close thread file: %w", err)
	}
	return true, nil
}

// restoreFromCache stages a transcript copy from src into the canonical
// path `--resume sessionID` will read from cwd, rewriting each line's
// top-level "cwd" field to absCwd so claude's resume doesn't trip on the
// mismatch. Source file is left in place (the design's "copy, don't move"
// decision: deleting mid-recovery would lose history if the caller crashes
// between copy and resume). Returns the source directory's basename so the
// caller can surface
// "recovered from <bucket>" on stderr.
//
// Only top-level cwd is rewritten — tool-call paths nested inside message
// content are not touched. Doc-only stages (the only callers that hit this
// path; stages on a sandbox clone already have a stable cwd) rarely embed absolute paths
// in past tool output, and stale absolute references in past assistant text
// don't block resume.
func restoreFromCache(src, absCwd, sessionID string) (string, error) {
	dest := canonicalTranscriptPath(absCwd, sessionID)
	if dest == "" {
		return "", fmt.Errorf("claude: no config dir for canonical path")
	}
	if src == dest {
		return filepath.Base(filepath.Dir(src)), nil
	}
	if err := copyTranscriptWithCwdRewrite(src, dest, absCwd); err != nil {
		return "", err
	}
	return filepath.Base(filepath.Dir(src)), nil
}

// restoreFromMirror is the cross-machine / cache-wipe fallback: copy the
// bureaucracy-side mirror at mirrorPath into the canonical cache slot for
// (absCwd, sessionID), rewriting top-level cwd lines on the way. Returns
// (true, nil) on success, (false, nil) when mirrorPath doesn't exist —
// the legitimate "nothing to fall back to" state.
func restoreFromMirror(mirrorPath, absCwd, sessionID string) (bool, error) {
	if mirrorPath == "" {
		return false, nil
	}
	if _, err := os.Stat(mirrorPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("claude: stat mirror: %w", err)
	}
	dest := canonicalTranscriptPath(absCwd, sessionID)
	if dest == "" {
		return false, fmt.Errorf("claude: no config dir for canonical path")
	}
	if err := copyTranscriptWithCwdRewrite(mirrorPath, dest, absCwd); err != nil {
		return false, err
	}
	return true, nil
}

// copyTranscriptWithCwdRewrite copies src to dest record by record,
// rewriting each JSON record's top-level "cwd" field to absCwd. Non-JSON
// lines (rare; claude's writer always emits well-formed lines but
// defensive matters here) and lines without a top-level cwd pass through
// verbatim. Records are read whole whatever their size. The copy is
// written to a temporary file beside dest and renamed onto it only once
// complete, so a failed copy leaves dest as it was: a cut file at the
// canonical path would pass TranscriptExists and be resumed as the session.
func copyTranscriptWithCwdRewrite(src, dest, absCwd string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("claude: open transcript src: %w", err)
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("claude: mkdir canonical dir: %w", err)
	}
	// The temporary name must not end in .jsonl, or a leftover from a
	// killed process would look like a session transcript.
	out, err := os.CreateTemp(filepath.Dir(dest), filepath.Base(dest)+".restore-*")
	if err != nil {
		return fmt.Errorf("claude: create canonical file: %w", err)
	}
	renamed := false
	defer func() {
		if !renamed {
			out.Close()
			os.Remove(out.Name())
		}
	}()
	w := bufio.NewWriter(out)
	r := bufio.NewReader(in)
	var readErr error
	for readErr == nil {
		var line []byte
		line, readErr = r.ReadBytes('\n')
		if len(line) == 0 {
			continue
		}
		if line[len(line)-1] == '\n' {
			line = line[:len(line)-1]
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if _, err := w.Write(rewriteTopLevelCwd(line, absCwd)); err != nil {
			return fmt.Errorf("claude: write canonical: %w", err)
		}
		if err := w.WriteByte('\n'); err != nil {
			return fmt.Errorf("claude: write canonical: %w", err)
		}
	}
	if readErr != io.EOF {
		return fmt.Errorf("claude: read transcript: %w", readErr)
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("claude: flush canonical: %w", err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("claude: close canonical: %w", err)
	}
	if err := os.Rename(out.Name(), dest); err != nil {
		return fmt.Errorf("claude: rename canonical: %w", err)
	}
	renamed = true
	return nil
}

// rewriteTopLevelCwd parses line as JSON, replaces a top-level "cwd"
// string value with absCwd, and returns the re-serialized bytes. Lines
// that don't parse as a JSON object, or that lack a top-level "cwd",
// pass through unchanged so the rewrite is structure-preserving.
//
// Uses encoding/json's map[string]any decode rather than a string-replace
// because cwd values may share prefixes with other paths in the same line
// (tool-call output references); a substring sweep would over-rewrite.
func rewriteTopLevelCwd(line []byte, absCwd string) []byte {
	trimmed := bytesTrimLeftWhitespace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return line
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(line, &obj); err != nil {
		return line
	}
	raw, ok := obj["cwd"]
	if !ok {
		return line
	}
	// Only rewrite when cwd was a string; preserve odd shapes verbatim.
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return line
	}
	if s == absCwd {
		return line
	}
	enc, err := json.Marshal(absCwd)
	if err != nil {
		return line
	}
	obj["cwd"] = enc
	out, err := json.Marshal(obj)
	if err != nil {
		return line
	}
	return out
}

// bytesTrimLeftWhitespace trims leading ASCII whitespace from b without
// allocating. Kept local so the rewrite path doesn't pull in bytes for
// one helper.
func bytesTrimLeftWhitespace(b []byte) []byte {
	for i, c := range b {
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		default:
			return b[i:]
		}
	}
	return nil
}
