package docket

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/trailers"
)

func TestParseReadsOneBulletPerLine(t *testing.T) {
	got, err := Parse([]byte("\n- alpha/fix-it\r\n- beta/idea  \n\n- gamma/x\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Project: "alpha", Slug: "fix-it", Line: 2},
		{Project: "beta", Slug: "idea", Line: 3},
		{Project: "gamma", Slug: "x", Line: 5},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v", got)
	}
	if string(format(got)) != "- alpha/fix-it\n- beta/idea\n- gamma/x\n" {
		t.Errorf("canonical form = %q", format(got))
	}
}

// Every refusal names its line, and is a refusal rather than a fault. The
// docket takes bullets only: headings, notes, bare references, nesting and
// prose are refused, so pasting a Backlog group cannot admit work.
func TestParseRefusalsNameTheLine(t *testing.T) {
	for _, tc := range []struct{ body, line, why string }{
		{"- alpha/a\n- alpha/b soon\n", "docket line 2 (- alpha/b soon)", `unexpected "soon" after the reference`},
		// The retired modifiers are refused like any other word.
		{"- alpha/a to:design\n", "docket line 1", `unexpected "to:design"`},
		{"- alpha\n", "docket line 1 (- alpha)", "is not <project>/<slug>"},
		{"- Alpha/x\n", "docket line 1", "is not <project>/<slug>"},
		{"- alpha/a\n\n- alpha/a\n", "docket line 3 (alpha/a)", "duplicate of line 1"},
		{"alpha/a\n", "docket line 1 (alpha/a)", "is a bare reference; write it as a bullet: - alpha/a"},
		{"- alpha/a\n  - alpha/b\n", "docket line 2", "is indented"},
		{"# Release prep\n- alpha/a\n", "docket line 1 (# Release prep)", "headings and notes belong in the Backlog"},
		{"- alpha/a\n> why\n", "docket line 2", "headings and notes belong in the Backlog"},
		{"Some prose here\n", "docket line 1", "is not a - <project>/<slug> bullet"},
		{"-\n", "docket line 1", "is not a - <project>/<slug> bullet"},
	} {
		_, err := Parse([]byte(tc.body))
		if err == nil || !strings.Contains(err.Error(), tc.line) || !strings.Contains(err.Error(), tc.why) || !refusal.Is(err) {
			t.Errorf("Parse(%q) = %v, want a refusal naming %q and %q", tc.body, err, tc.line, tc.why)
		}
	}
}

// Editor comments are "//" lines; a "#" line stays a heading and is
// refused, never silently dropped.
func TestStripEditorComments(t *testing.T) {
	body := StripEditorComments("// stub\n- alpha/a\n  // - alpha/b\n# Group\n")
	if body != "\n- alpha/a\n\n# Group\n" {
		t.Fatalf("stripped %q", body)
	}
	if _, err := Parse([]byte(body)); err == nil || !strings.Contains(err.Error(), "docket line 4") {
		t.Fatalf("a pasted heading parsed: %v", err)
	}
}

// The old docket.txt stops every reader and writer until migrated, and
// migration is one commit that keeps keys and order, records no
// membership change and is a no-op the second time.
func TestLegacyDocketRefusesUntilMigrated(t *testing.T) {
	root := gittest.InitSeeded(t)
	gittest.WriteAndCommit(t, root, LegacyFileName, "alpha/b\n\nalpha/a\n", "old docket")
	if _, err := Read(root); !errors.Is(err, ErrLegacy) || !refusal.Is(err) {
		t.Fatalf("Read with docket.txt: %v", err)
	}
	head := gittest.HeadSHA(t, root)
	if _, err := Update(root, Change{Edit: func(cur []Entry) ([]Entry, error) { return cur, nil }}); !errors.Is(err, ErrLegacy) {
		t.Fatalf("Update with docket.txt: %v", err)
	}
	err := repolock.With(root, repolock.Options{Purpose: "test"}, func() error {
		if _, _, err := Settle(root, &trailers.Block{}, "alpha/a"); !errors.Is(err, ErrLegacy) {
			t.Errorf("Settle with docket.txt: %v", err)
		}
		if _, _, err := Rewrite(root, &trailers.Block{}, func(e []Entry) []Entry { return e }); !errors.Is(err, ErrLegacy) {
			t.Errorf("Rewrite with docket.txt: %v", err)
		}
		_, err := Migrate(root)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if gittest.Output(t, root, "rev-list", "--count", head+"..HEAD") != "1" {
		t.Fatal("migration is not one commit")
	}
	if files := gittest.Output(t, root, "show", "--name-status", "--format=", "HEAD"); files != "D\t"+LegacyFileName+"\nA\t"+FileName && files != "A\t"+FileName+"\nD\t"+LegacyFileName {
		t.Fatalf("migration commit changed %q", files)
	}
	if msg := gittest.Output(t, root, "log", "-1", "--format=%B"); strings.Contains(msg, "MoE-Docket") {
		t.Fatalf("migration recorded membership: %q", msg)
	}
	doc, err := Read(root)
	if err != nil || string(doc.Body) != "- alpha/b\n- alpha/a\n" {
		t.Fatalf("migrated docket %q %v", doc.Body, err)
	}
	if st := gittest.Output(t, root, "status", "--porcelain"); st != "" {
		t.Fatalf("migration left %q", st)
	}
	again := gittest.HeadSHA(t, root)
	if err := repolock.With(root, repolock.Options{Purpose: "test"}, func() error { _, err := Migrate(root); return err }); err != nil || gittest.HeadSHA(t, root) != again {
		t.Fatalf("second migration: %v", err)
	}
}

func TestMigrateRefusesConflictsAndMalformedInput(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"both":      {LegacyFileName: "alpha/a\n", FileName: ""},
		"malformed": {LegacyFileName: "alpha/a soon\n"},
		"duplicate": {LegacyFileName: "alpha/a\nalpha/a\n"},
	} {
		t.Run(name, func(t *testing.T) {
			root := gittest.InitSeeded(t)
			for path, body := range files {
				gittest.WriteAndCommit(t, root, path, body, "seed "+path)
			}
			head := gittest.HeadSHA(t, root)
			err := repolock.With(root, repolock.Options{Purpose: "test"}, func() error { _, err := Migrate(root); return err })
			if err == nil || !refusal.Is(err) || gittest.HeadSHA(t, root) != head {
				t.Fatalf("Migrate = %v", err)
			}
		})
	}
	// A dirty docket.txt is unsettled: refused without overwriting either.
	root := gittest.InitSeeded(t)
	gittest.WriteAndCommit(t, root, LegacyFileName, "alpha/a\n", "old")
	gittest.WriteFile(t, filepath.Join(root, LegacyFileName), "alpha/a\nalpha/b\n")
	err := repolock.With(root, repolock.Options{Purpose: "test"}, func() error { _, err := Migrate(root); return err })
	if err == nil {
		t.Fatal("migrated a locally edited docket.txt")
	}
	if b, _ := os.ReadFile(filepath.Join(root, LegacyFileName)); string(b) != "alpha/a\nalpha/b\n" {
		t.Fatalf("docket.txt overwritten: %q", b)
	}
	if _, err := os.Stat(filepath.Join(root, FileName)); !os.IsNotExist(err) {
		t.Fatalf("docket.md written: %v", err)
	}
	// Neither file: a no-op.
	empty := gittest.InitSeeded(t)
	if err := repolock.With(empty, repolock.Options{Purpose: "test"}, func() error { _, err := Migrate(empty); return err }); err != nil {
		t.Fatal(err)
	}
}

func TestReadOfAMissingDocketIsEmpty(t *testing.T) {
	root := gittest.InitSeeded(t)
	doc, err := Read(root)
	if err != nil || len(doc.Entries) != 0 || doc.Hash != hash(nil) {
		t.Fatalf("missing docket: %+v %v", doc, err)
	}
}

// A writer passes back the hash it read: a stale one writes nothing, a
// refused edit writes nothing, a no-op commits nothing, and a real change
// is one commit carrying the canonical file.
func TestUpdateIsHashCheckedAndAtomic(t *testing.T) {
	root := gittest.InitSeeded(t)
	gittest.WriteAndCommit(t, root, FileName, "- alpha/a\n", "docket")
	doc, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, root)
	add := func(cur []Entry) ([]Entry, error) {
		return append(cur, Entry{Project: "beta", Slug: "b"}), nil
	}

	if _, err := Update(root, Change{Expect: "0000", Edit: add}); !errors.Is(err, ErrStale) || !refusal.Is(err) {
		t.Fatalf("stale hash: %v", err)
	}
	refused := errors.New("no such run")
	if _, err := Update(root, Change{Expect: doc.Hash, Edit: add, Check: func(e Entry) error {
		if e.Key() == "beta/b" {
			return refused
		}
		return nil
	}}); !errors.Is(err, refused) {
		t.Fatalf("checked refusal: %v", err)
	}
	dup := func(cur []Entry) ([]Entry, error) { return append(cur, cur[0]), nil }
	if _, err := Update(root, Change{Expect: doc.Hash, Edit: dup}); err == nil || !strings.Contains(err.Error(), "duplicate entry") {
		t.Fatalf("duplicate in a write: %v", err)
	}
	same := func(cur []Entry) ([]Entry, error) { return cur, nil }
	if res, err := Update(root, Change{Expect: doc.Hash, Edit: same}); err != nil || res.Changed {
		t.Fatalf("no-op: %+v %v", res, err)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("a refused or no-op write committed")
	}

	// The unchanged entry is not re-checked: a run that left between reads
	// does not refuse an unrelated write.
	res, err := Update(root, Change{Expect: doc.Hash, Edit: add, Subject: "Docket: add beta/b", Check: func(e Entry) error {
		if e.Key() == "alpha/a" {
			return refused
		}
		return nil
	}})
	if err != nil || !res.Changed {
		t.Fatalf("write: %+v %v", res, err)
	}
	body, _ := os.ReadFile(filepath.Join(root, FileName))
	if string(body) != "- alpha/a\n- beta/b\n" || res.Doc.Hash != hash(body) {
		t.Fatalf("file = %q, result hash %s", body, res.Doc.Hash)
	}
	if subj := gittest.Output(t, root, "log", "-1", "--format=%s"); subj != "Docket: add beta/b" {
		t.Fatalf("commit subject %q", subj)
	}
	if got := gittest.Output(t, root, "show", "--name-only", "--format=", "HEAD"); got != FileName {
		t.Fatalf("commit carried %q", got)
	}
	if _, err := Update(root, Change{Expect: doc.Hash, Edit: same}); !errors.Is(err, ErrStale) {
		t.Fatalf("the old hash after a write: %v", err)
	}
}

func TestRewriteRefusesUnreadableResult(t *testing.T) {
	root := gittest.InitSeeded(t)
	body := "- alpha/idea\n- alpha/destination\n"
	gittest.WriteAndCommit(t, root, FileName, body, "docket")
	head := gittest.HeadSHA(t, root)
	err := repolock.With(root, repolock.Options{Purpose: "rewrite-test"}, func() error {
		out, changed, err := Rewrite(root, &trailers.Block{}, func(entries []Entry) []Entry {
			entries[0].Slug = "destination"
			return entries
		})
		if out != nil || changed {
			t.Fatalf("invalid rewrite returned bytes %q, changed=%v", out, changed)
		}
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "duplicate of line 1") {
		t.Fatalf("rewrite returned %v", err)
	}
	if doc, err := Read(root); err != nil || string(doc.Body) != body || gittest.HeadSHA(t, root) != head {
		t.Fatalf("refused rewrite changed the docket: %+v %v", doc, err)
	}
}

// Settle drops an entry, stamps the membership change, and leaves work
// off the docket alone.
func TestSettle(t *testing.T) {
	root := gittest.InitSeeded(t)
	gittest.WriteAndCommit(t, root, FileName, "- alpha/a\n- alpha/fix\n- alpha/b\n", "docket")
	{
		var tr trailers.Block
		body, ok, err := Settle(root, &tr, "alpha/fix")
		if err != nil || !ok || string(body) != "- alpha/a\n- alpha/b\n" {
			t.Fatalf("Settle = %q %v %v", body, ok, err)
		}
		if len(tr.DocketAdded) != 0 || !slices.Equal(tr.DocketRemoved, []string{"alpha/fix"}) {
			t.Fatalf("trailers added=%v removed=%v", tr.DocketAdded, tr.DocketRemoved)
		}
	}
	var tr trailers.Block
	if body, ok, err := Settle(root, &tr, "alpha/off"); err != nil || ok || body != nil || tr.String() != "" {
		t.Fatalf("Settle off the docket = %q %v %v %q", body, ok, err, tr.String())
	}
	if body, ok, err := Settle(gittest.InitSeeded(t), &tr, "alpha/a"); err != nil || ok || body != nil {
		t.Fatalf("Settle with no docket = %q %v %v", body, ok, err)
	}
}

// A migration commit the journal refuses leaves docket.txt in place and
// no docket.md, at HEAD and on disk; the retry converts it.
func TestMigrateRejectedCommitRetries(t *testing.T) {
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.WriteAndCommit(t, root, LegacyFileName, "alpha/b\nalpha/a\n", "old docket")
	head := gittest.HeadSHA(t, root)
	hooks := t.TempDir()
	gittest.WriteFile(t, filepath.Join(hooks, "commit-msg"), "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(filepath.Join(hooks, "commit-msg"), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	if _, err := Migrate(root); err == nil {
		t.Fatal("migrated through a refused commit")
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("HEAD moved")
	}
	if st := gittest.Output(t, root, "status", "--porcelain"); st != "" {
		t.Fatalf("refused migration left the tree dirty:\n%s", st)
	}
	if _, err := os.Stat(filepath.Join(root, FileName)); !os.IsNotExist(err) {
		t.Fatalf("docket.md left behind: %v", err)
	}
	gittest.Run(t, root, "config", "--unset", "core.hooksPath")
	if _, err := Migrate(root); err != nil {
		t.Fatal(err)
	}
	if d, err := Read(root); err != nil || string(d.Body) != "- alpha/b\n- alpha/a\n" {
		t.Fatalf("after retry: %q %v", d.Body, err)
	}
}
