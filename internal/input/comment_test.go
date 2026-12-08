package input

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

const designBody = "# Design\n\nThe cache is per run.\nIt expires hourly.\n\n## Risks\n\nNone known.\n"

// seedCanvas commits a design canvas for the run.
func seedCanvas(t *testing.T, root, slug, body string) {
	t.Helper()
	gittest.WriteFile(t, filepath.Join(root, run.ContentPath("moe", slug, "design")), body)
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "design canvas")
}

func at(root, spec string) *At {
	a, err := ParseAt(spec)
	if err != nil {
		panic(err)
	}
	a.Locate = func(string) (string, error) { return root, nil }
	return &a
}

func comment(t *testing.T, root, slug, spec, text string) Entry {
	t.Helper()
	e, err := AddWithOrigin(root, "moe", slug, text, nil, at(root, spec))
	if err != nil {
		t.Fatalf("comment at %s: %v", spec, err)
	}
	return e
}

// lastCommit is HEAD's subject and its trailers, key → value.
func lastCommit(t *testing.T, root string) (string, map[string]string) {
	t.Helper()
	msg := gittest.Output(t, root, "log", "-1", "--format=%B")
	subject, _, _ := strings.Cut(msg, "\n")
	block := map[string]string{}
	for _, line := range strings.Split(msg, "\n") {
		if k, v, ok := strings.Cut(line, ": "); ok && strings.HasPrefix(k, "MoE-") {
			block[k] = v
		}
	}
	return subject, block
}

// touchedSinceTurn reports whether the journal counts an operator touch
// on the run's design stage since its latest work turn.
func touchedSinceTurn(t *testing.T, root, slug string) bool {
	t.Helper()
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	return idx.OperatorSinceTurn[run.WorkTurnKey{Project: "moe", Run: slug, Doc: "design"}]
}

// fakeTurn lands a work-turn commit on the run's design stage.
func fakeTurn(t *testing.T, root, slug string) {
	t.Helper()
	gittest.Run(t, root, "commit", "--allow-empty", "-m",
		"turn\n\nMoE-Project: moe\nMoE-Run: "+slug+"\nMoE-Document: design\nMoE-Kind: turn\nMoE-Consent: dynamic\n")
}

// A comment records its anchor with the lines as its quote and the
// committed version, lands held, and is kept out of everything pending
// input feeds: the prompt's Pending set and the park-release touch.
func TestCommentRecordsAnchorAndIsHeld(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "cache")
	seedCanvas(t, root, "cache", designBody)
	fakeTurn(t, root, "cache")
	// The version is the canvas file's blob at the checkout's HEAD when
	// the canvas there matches it.
	blob := gittest.Output(t, root, "rev-parse", "HEAD:"+run.ContentPath("moe", "cache", "design"))

	e := comment(t, root, "cache", "design:3-4", "  Why hourly?  ")
	if !e.IsComment() || !e.Held || e.Pending() || !e.Undelivered() {
		t.Fatalf("entry = %+v, want a held, undelivered, not pending comment", e)
	}
	a := *e.Anchor
	if a.Stage != "design" || a.File != "" || a.Start != 3 || a.End != 4 {
		t.Fatalf("anchor = %+v", a)
	}
	if a.Quote != "The cache is per run.\nIt expires hourly." {
		t.Fatalf("quote = %q", a.Quote)
	}
	if a.Blob != blob || a.Commit != "" || a.Uncommitted || a.Version() != "blob "+blob[:7] {
		t.Fatalf("version = %+v (%q), want blob %s", a, a.Version(), blob)
	}
	if e.Text != "Why hourly?" {
		t.Fatalf("text = %q", e.Text)
	}
	subject, block := lastCommit(t, root)
	if subject != "Comment moe/cache#1 on design:3-4" || block["MoE-Kind"] != trailers.KindHeld || block["MoE-Input-Added"] != "moe/cache#1" {
		t.Fatalf("commit = %q %+v", subject, block)
	}

	f, err := Load(root, "moe", "cache")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Pending()) != 0 || len(f.Held()) != 1 || len(f.Undelivered()) != 1 {
		t.Fatalf("pending=%d held=%d undelivered=%d", len(f.Pending()), len(f.Held()), len(f.Undelivered()))
	}
	// A held comment is not an operator touch: a parked gate stays parked.
	if touchedSinceTurn(t, root, "cache") {
		t.Fatal("a held comment counted as an operator touch")
	}
}

// A selection inside the lines is the quote; a canvas that differs from
// HEAD records the uncommitted mark instead of a commit.
func TestCommentSelectionAndUncommittedVersion(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "cache")
	seedCanvas(t, root, "cache", designBody)
	gittest.WriteFile(t, filepath.Join(root, run.ContentPath("moe", "cache", "design")), designBody+"\nAn edit in progress.\n")

	a := at(root, "design:4")
	a.Quote = "  hourly  "
	e, err := AddWithOrigin(root, "moe", "cache", "too often", nil, a)
	if err != nil {
		t.Fatal(err)
	}
	if e.Anchor.Quote != "hourly" || !e.Anchor.Uncommitted || e.Anchor.Blob != "" || e.Anchor.Commit != "" || e.Anchor.Version() != "(uncommitted)" {
		t.Fatalf("anchor = %+v", e.Anchor)
	}
}

// A comment made on a session branch keeps naming its canvas after the
// close rebases that branch onto main and fast-forwards main: the blob id
// is a version of main's canvas, where the session commit it was read at
// is no longer reachable.
func TestCommentVersionSurvivesSessionRebase(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "cache")
	rel := run.ContentPath("moe", "cache", "design")

	// The session's branch, checked out in its own worktree, carries the
	// canvas the operator reads.
	wt := filepath.Join(t.TempDir(), "session")
	gittest.Run(t, root, "worktree", "add", "-q", "-b", "session", wt)
	gittest.WriteFile(t, filepath.Join(wt, rel), designBody)
	gittest.Run(t, wt, "add", "-A")
	gittest.Run(t, wt, "commit", "-q", "-m", "design canvas")
	sessionHead := gittest.HeadSHA(t, wt)

	// The comment reads the canvas from the session worktree and lands on
	// main, advancing main past the session's fork point.
	a, err := ParseAt("design:3-4")
	if err != nil {
		t.Fatal(err)
	}
	a.Locate = func(string) (string, error) { return wt, nil }
	e, err := AddWithOrigin(root, "moe", "cache", "Why hourly?", nil, &a)
	if err != nil {
		t.Fatal(err)
	}
	if e.Anchor.Blob == "" || e.Anchor.Uncommitted || e.Anchor.Commit != "" {
		t.Fatalf("anchor = %+v, want a blob", e.Anchor)
	}

	// Session close: rebase the branch onto main, fast-forward main.
	gittest.Run(t, wt, "rebase", "-q", "main")
	gittest.Run(t, root, "merge", "-q", "--ff-only", "session")

	// A commit id would have gone stale here: the session commit the
	// canvas was read at is not on main.
	gittest.RunFails(t, root, "merge-base", "--is-ancestor", sessionHead, "main")
	if got := gittest.Output(t, root, "rev-parse", "main:"+rel); got != e.Anchor.Blob {
		t.Fatalf("main's canvas is blob %s, comment recorded %s", got, e.Anchor.Blob)
	}
	f, err := Load(root, "moe", "cache")
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Notes[0].Anchor; got == nil || got.Blob != e.Anchor.Blob {
		t.Fatalf("record on main = %+v", got)
	}
	if got := gittest.Output(t, root, "show", e.Anchor.Blob); got+"\n" != designBody {
		t.Fatalf("git show %s = %q, want the canvas", e.Anchor.Version(), got)
	}
}

// A record an earlier writer saved with a commit still loads and shows
// its short commit; an anchor with more than one version, or none, makes
// the record malformed.
func TestCommentAnchorVersionRecords(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "cache")
	const sha = "0123456789abcdef0123456789abcdef01234567"
	for _, tc := range []struct {
		name   string
		anchor Anchor
		want   string // Version(), or "" when the record must be refused
	}{
		{"legacy commit", Anchor{Commit: sha}, "0123456"},
		{"blob", Anchor{Blob: sha}, "blob 0123456"},
		{"uncommitted", Anchor{Uncommitted: true}, "(uncommitted)"},
		{"blob and commit", Anchor{Blob: sha, Commit: sha}, ""},
		{"blob and uncommitted", Anchor{Blob: sha, Uncommitted: true}, ""},
		{"commit and uncommitted", Anchor{Commit: sha, Uncommitted: true}, ""},
		{"no version", Anchor{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := tc.anchor
			a.Stage, a.Start, a.End, a.Quote = "design", 3, 3, "The cache is per run."
			rec := File{Notes: []Entry{{ID: 1, Text: "Why?", Anchor: &a, Held: true}}}
			if err := writeFile(filepath.Join(root, Path("moe", "cache")), rec); err != nil {
				t.Fatal(err)
			}
			f, err := Load(root, "moe", "cache")
			if tc.want == "" {
				if !errors.Is(err, errMalformed) || !strings.Contains(err.Error(), "exactly one of a blob, a commit or the uncommitted mark") {
					t.Fatalf("Load = %v, want errMalformed naming the version rule", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := f.Notes[0].Anchor.Version(); got != tc.want {
				t.Fatalf("Version() = %q, want %q", got, tc.want)
			}
		})
	}
}

// The writer refuses an address the run does not have and writes nothing.
func TestCommentRefusesBadAddresses(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "cache")
	seedCanvas(t, root, "cache", designBody)
	gittest.WriteFile(t, filepath.Join(root, run.ContentFilePath("moe", "cache", "build", "code.md")), "# Code\n")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "build canvas")
	before := gittest.Output(t, root, "rev-parse", "HEAD")

	for spec, want := range map[string]string{
		"design:0":         "outside",
		"design:8-20":      "outside",
		"design:5":         "blank",
		"review:1":         "has no canvas",
		"build:1":          "name a file (have: code.md)",
		"build/notes.md:1": `no canvas file "notes.md" (have: code.md)`,
		"design/code.md:1": "no canvas file",
		"design:4-3":       "outside",
	} {
		_, err := AddWithOrigin(root, "moe", "cache", "x", nil, at(root, spec))
		if !errors.Is(err, ErrBadAnchor) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want ErrBadAnchor mentioning %q", spec, err, want)
		}
	}
	for _, spec := range []string{"design", "design:x", "design:1-y", ":3"} {
		if _, err := ParseAt(spec); !errors.Is(err, ErrBadAnchor) {
			t.Errorf("ParseAt(%q) = %v, want ErrBadAnchor", spec, err)
		}
	}
	if after := gittest.Output(t, root, "rev-parse", "HEAD"); after != before {
		t.Fatal("a refused comment committed")
	}
	// A directory-form file is addressable by name.
	e := comment(t, root, "cache", "build/code.md:1", "heading?")
	if e.Anchor.File != "code.md" || e.Anchor.Address() != "build/code.md:1" || e.Anchor.Lines() != "L1" {
		t.Fatalf("anchor = %+v", e.Anchor)
	}
}

// Edit and Withdraw act on held comments only; Send releases every held
// comment in one operator commit and is a no-op with nothing held; a sent
// comment is fixed.
func TestCommentEditWithdrawSend(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "cache")
	seedCanvas(t, root, "cache", designBody)
	fakeTurn(t, root, "cache")
	c1 := comment(t, root, "cache", "design:3", "first")
	c2 := comment(t, root, "cache", "design:4", "second")
	c3 := comment(t, root, "cache", "design:8", "third")
	if touchedSinceTurn(t, root, "cache") {
		t.Fatal("held comments counted as an operator touch")
	}
	note := add(t, root, "cache", "a plain note")

	if e, err := Edit(root, "moe", "cache", c1.ID, "first, edited"); err != nil || e.Text != "first, edited" || !e.Held {
		t.Fatalf("Edit = %+v, %v", e, err)
	}
	if _, block := lastCommit(t, root); block["MoE-Kind"] != trailers.KindHeld || block["MoE-Input-Edited"] != "moe/cache#1" {
		t.Fatalf("edit trailers = %+v", block)
	}
	if _, err := Edit(root, "moe", "cache", c1.ID, "  "); !errors.Is(err, ErrEmpty) {
		t.Fatalf("blank edit = %v", err)
	}
	if e, err := Withdraw(root, "moe", "cache", c3.ID); err != nil || !e.Withdrawn || e.Held || e.Undelivered() {
		t.Fatalf("Withdraw = %+v, %v", e, err)
	}
	for _, id := range []int{note.ID, c3.ID, 99} {
		if _, err := Edit(root, "moe", "cache", id, "x"); !errors.Is(err, ErrNotHeld) {
			t.Errorf("Edit #%d = %v, want ErrNotHeld", id, err)
		}
	}

	sent, err := Send(root, "moe", "cache")
	if err != nil || len(sent) != 2 || sent[0] != c1.ID || sent[1] != c2.ID {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	subject, block := lastCommit(t, root)
	if subject != "Send moe/cache#1,2" || block["MoE-Kind"] != "" || block["MoE-Input-Sent"] != "moe/cache#1,2" {
		t.Fatalf("send commit = %q %+v", subject, block)
	}
	if !touchedSinceTurn(t, root, "cache") {
		t.Fatal("Send did not count as an operator touch")
	}
	f, _ := Load(root, "moe", "cache")
	if got := len(f.Pending()); got != 3 {
		t.Fatalf("pending after send = %d, want the two comments and the note", got)
	}
	head := gittest.Output(t, root, "rev-parse", "HEAD")
	if again, err := Send(root, "moe", "cache"); err != nil || len(again) != 0 {
		t.Fatalf("second Send = %v, %v", again, err)
	}
	if gittest.Output(t, root, "rev-parse", "HEAD") != head {
		t.Fatal("a Send with nothing held committed")
	}
	if _, err := Withdraw(root, "moe", "cache", c1.ID); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("withdraw after send = %v, want ErrNotHeld", err)
	}
}

// ReleaseHeld is the stage's release: bookkeeping, carrying consent.
func TestReleaseHeldIsBookkeeping(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "cache")
	seedCanvas(t, root, "cache", designBody)
	comment(t, root, "cache", "design:3", "held")
	ids, err := ReleaseHeld(root, "moe", "cache", "walk")
	if err != nil || len(ids) != 1 {
		t.Fatalf("ReleaseHeld = %v, %v", ids, err)
	}
	if _, block := lastCommit(t, root); block["MoE-Kind"] != trailers.KindBookkeeping || block["MoE-Consent"] != "walk" {
		t.Fatalf("release trailers = %+v", block)
	}
}

// Replies attach to comments only, replace an earlier reply, refuse the
// whole set on one bad address, and commit their companion files with
// the record.
func TestSetReplies(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "cache")
	seedCanvas(t, root, "cache", designBody)
	c := comment(t, root, "cache", "design:3", "why?")
	note := add(t, root, "cache", "plain")
	before := gittest.Output(t, root, "rev-parse", "HEAD")

	for _, bad := range []map[int]string{
		{c.ID: "ok", note.ID: "not a comment"},
		{c.ID: "ok", 42: "no such entry"},
		{c.ID: "   "},
	} {
		if err := SetReplies(root, "moe", "cache", bad, "walk", nil); !errors.Is(err, errBadReply) {
			t.Errorf("SetReplies(%v) = %v, want errBadReply", bad, err)
		}
	}
	if gittest.Output(t, root, "rev-parse", "HEAD") != before {
		t.Fatal("a refused reply set committed")
	}

	marked := run.RepliesPath("moe", "cache")
	if err := SetReplies(root, "moe", "cache", map[int]string{c.ID: "Because the upstream TTL is an hour."}, "walk",
		map[string][]byte{marked: []byte("- [x] `1` — Because the upstream TTL is an hour.\n")}); err != nil {
		t.Fatal(err)
	}
	subject, block := lastCommit(t, root)
	if subject != "Reply moe/cache#1" || block["MoE-Input-Replied"] != "moe/cache#1" || block["MoE-Kind"] != trailers.KindBookkeeping {
		t.Fatalf("reply commit = %q %+v", subject, block)
	}
	if files := gittest.Output(t, root, "show", "--name-only", "--format=", "HEAD"); !strings.Contains(files, "replies.md") || !strings.Contains(files, "inputs.json") {
		t.Fatalf("reply commit files = %q", files)
	}
	if err := SetReplies(root, "moe", "cache", map[int]string{c.ID: "Revised: the TTL is configurable."}, "walk", nil); err != nil {
		t.Fatal(err)
	}
	f, _ := Load(root, "moe", "cache")
	if got := f.Notes[c.ID-1].Reply; got != "Revised: the TTL is configurable." {
		t.Fatalf("reply = %q", got)
	}
}

// A shared comment request repeated with the same origin writes once and
// reads back the first entry; the same origin at a different address is
// a different request.
func TestCommentOriginRepeatWritesOnce(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "cache")
	seedCanvas(t, root, "cache", designBody)
	origin := conversationOrigin("comment-1")
	first, err := AddWithOrigin(root, "moe", "cache", "Why hourly?", origin, at(root, "design:4"))
	if err != nil {
		t.Fatal(err)
	}
	head := gittest.Output(t, root, "rev-parse", "HEAD")
	if got, found, err := FindNoteOrigin(root, "moe", "cache", "Why hourly?", origin, at(root, "design:4")); err != nil || !found || got.ID != first.ID {
		t.Fatalf("FindNoteOrigin = %+v %v %v", got, found, err)
	}
	again, err := AddWithOrigin(root, "moe", "cache", "Why hourly?", origin, at(root, "design:4"))
	if err != nil || again.ID != first.ID {
		t.Fatalf("repeat = %+v, %v", again, err)
	}
	if gittest.Output(t, root, "rev-parse", "HEAD") != head {
		t.Fatal("a repeated request committed again")
	}
	if _, found, _ := FindNoteOrigin(root, "moe", "cache", "Why hourly?", origin, at(root, "design:3")); found {
		t.Fatal("the same origin at another address matched")
	}
}
