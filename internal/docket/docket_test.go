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

func TestParseReadsOneReferencePerLine(t *testing.T) {
	got, err := Parse([]byte("\nalpha/fix-it\n  beta/idea \n\ngamma/x\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Project: "alpha", Slug: "fix-it", Line: 2},
		{Project: "beta", Slug: "idea", Line: 3},
		{Project: "gamma", Slug: "x", Line: 5},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if string(Format(got)) != "alpha/fix-it\nbeta/idea\ngamma/x\n" {
		t.Errorf("canonical form = %q", Format(got))
	}
}

// Every refusal names its line, and is a refusal rather than a fault.
func TestParseRefusalsNameTheLine(t *testing.T) {
	for _, tc := range []struct{ body, line, why string }{
		{"alpha/a\nalpha/b soon\n", "docket line 2 (alpha/b soon)", `unexpected "soon" after the reference`},
		// The retired modifiers are refused like any other word.
		{"alpha/a to:design\n", "docket line 1", `unexpected "to:design"`},
		{"alpha/a blocks\n", "docket line 1", `unexpected "blocks"`},
		{"alpha\n", "docket line 1 (alpha)", "is not <project>/<slug>"},
		{"Alpha/x\n", "docket line 1", "is not <project>/<slug>"},
		{"alpha/a\n\nalpha/a\n", "docket line 3", "duplicate of line 1"},
	} {
		_, err := Parse([]byte(tc.body))
		if err == nil || !strings.Contains(err.Error(), tc.line) || !strings.Contains(err.Error(), tc.why) || !refusal.Is(err) {
			t.Errorf("Parse(%q) = %v, want a refusal naming %q and %q", tc.body, err, tc.line, tc.why)
		}
	}
}

func TestReadOfAMissingDocketIsEmpty(t *testing.T) {
	root := gittest.InitSeeded(t)
	doc, err := Read(root)
	if err != nil || len(doc.Entries) != 0 || doc.Hash != Hash(nil) {
		t.Fatalf("missing docket: %+v %v", doc, err)
	}
}

// A writer passes back the hash it read: a stale one writes nothing, a
// refused edit writes nothing, a no-op commits nothing, and a real change
// is one commit carrying the canonical file.
func TestUpdateIsHashCheckedAndAtomic(t *testing.T) {
	root := gittest.InitSeeded(t)
	gittest.WriteAndCommit(t, root, FileName, "alpha/a\n", "docket")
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
	if string(body) != "alpha/a\nbeta/b\n" || res.Doc.Hash != Hash(body) {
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
	body := "alpha/idea\nalpha/destination\n"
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

// Settle drops an entry or hands it on in place, stamps the membership
// change, and leaves work off the docket alone.
func TestSettle(t *testing.T) {
	root := gittest.InitSeeded(t)
	gittest.WriteAndCommit(t, root, FileName, "alpha/a\nalpha/idea\nalpha/b\n", "docket")
	for _, tt := range []struct {
		name, from, to, want string
		added, removed       []string
	}{
		{"drop", "alpha/idea", "", "alpha/a\nalpha/b\n", nil, []string{"alpha/idea"}},
		{"hand on", "alpha/idea", "alpha/run", "alpha/a\nalpha/run\nalpha/b\n", []string{"alpha/run"}, []string{"alpha/idea"}},
		{"heir already listed", "alpha/idea", "alpha/b", "alpha/a\nalpha/b\n", nil, []string{"alpha/idea"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var tr trailers.Block
			body, ok, err := Settle(root, &tr, tt.from, tt.to)
			if err != nil || !ok || string(body) != tt.want {
				t.Fatalf("Settle = %q %v %v, want %q", body, ok, err, tt.want)
			}
			if !slices.Equal(tr.DocketAdded, tt.added) || !slices.Equal(tr.DocketRemoved, tt.removed) {
				t.Fatalf("trailers added=%v removed=%v, want %v %v", tr.DocketAdded, tr.DocketRemoved, tt.added, tt.removed)
			}
		})
	}
	var tr trailers.Block
	if body, ok, err := Settle(root, &tr, "alpha/off", ""); err != nil || ok || body != nil || tr.String() != "" {
		t.Fatalf("Settle off the docket = %q %v %v %q", body, ok, err, tr.String())
	}
	if body, ok, err := Settle(gittest.InitSeeded(t), &tr, "alpha/a", ""); err != nil || ok || body != nil {
		t.Fatalf("Settle with no docket = %q %v %v", body, ok, err)
	}
}
