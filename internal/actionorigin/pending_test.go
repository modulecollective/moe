package actionorigin

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/trailers"
)

func pendingFixture(t *testing.T, owned bool) (string, pendingEffect) {
	t.Helper()
	root := gittest.InitSeeded(t)
	bound, err := (&Origin{Conversation: "conversation", Turn: "turn", Action: "action", Message: "message"}).Bind("actual arguments")
	if err != nil {
		t.Fatal(err)
	}
	bound.Project, bound.Run = "alpha", "target"
	p := pendingEffect{Version: 1, Head: gittest.HeadSHA(t, root), Bound: bound}
	scope := "projects/alpha/runs/target"
	if owned {
		p.Owned = scope
	}
	for _, name := range []string{"inputs.json", "run.json"} {
		rel := scope + "/" + name
		f := effectFile{Path: rel, After: []byte("candidate " + name + "\n")}
		if !owned {
			gittest.WriteAndCommit(t, root, rel, "HEAD "+name+"\n", "Seed "+name)
			if err := os.WriteFile(filepath.Join(root, rel), []byte("index "+name+"\n"), 0644); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "add", "--", rel)
			f.Before = []byte("working " + name + "\n")
			f.Mode, f.Existed = 0600, true
			if err := os.WriteFile(filepath.Join(root, rel), f.Before, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(root, rel), 0600); err != nil {
				t.Fatal(err)
			}
			f.Index = gittest.Output(t, root, "ls-files", "-s", "--", rel) + "\n"
		}
		p.Files = append(p.Files, f)
	}
	p.Head = gittest.HeadSHA(t, root)
	savePending(t, root, p)
	return root, p
}
func savePending(t *testing.T, root string, p pendingEffect) {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(pendingPath(root)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pendingPath(root), b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryPreflightsEveryFileBeforeRestoration(t *testing.T) {
	root, p := pendingFixture(t, false)
	for _, f := range p.Files {
		if err := publish(root, f.Path, f.After, 0644); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, root, "add", "--", f.Path)
	}
	second := filepath.Join(root, p.Files[1].Path)
	if err := os.WriteFile(second, []byte("operator edit\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Recover(root); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("later edit overwritten: %v", err)
	}
	first, err := os.ReadFile(filepath.Join(root, p.Files[0].Path))
	if err != nil || string(first) != string(p.Files[0].After) {
		t.Fatalf("partly restored before refusal: %q %v", first, err)
	}
	if err := os.WriteFile(second, p.Files[1].After, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Recover(root); err != nil {
		t.Fatal(err)
	}
	for _, f := range p.Files {
		b, err := os.ReadFile(filepath.Join(root, f.Path))
		if err != nil || string(b) != string(f.Before) {
			t.Fatalf("working bytes lost: %q %v", b, err)
		}
		if got := gittest.Output(t, root, "ls-files", "-s", "--", f.Path); got != strings.TrimSpace(f.Index) {
			t.Fatalf("index lost: %s", got)
		}
		info, err := os.Stat(filepath.Join(root, f.Path))
		if err != nil || info.Mode().Perm() != f.Mode {
			t.Fatalf("mode lost: %v %v", info, err)
		}
	}
}

func TestRecoveryClearsPartialPublicationAndProtectsOwnedNamespace(t *testing.T) {
	root, p := pendingFixture(t, true)
	f := p.Files[0]
	tmp := filepath.Join(root, effectTemp(f.Path))
	if err := os.MkdirAll(filepath.Dir(tmp), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, f.After[:4], 0644); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(root, p.Owned, "operator.txt")
	if err := os.WriteFile(extra, []byte("keep me"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Recover(root); err == nil {
		t.Fatal("unknown owned file removed")
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatal("partial publication removed before preflight", err)
	}
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	removed, err := Recover(root)
	if err != nil || removed != p.Owned {
		t.Fatalf("recover: %s %v", removed, err)
	}
	if _, err := os.Stat(filepath.Join(root, p.Owned)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned directory retained: %v", err)
	}
	if err := Guard(root); err != nil {
		t.Fatal(err)
	}
	// Recovery is idempotent, including a receipt left after partial rollback.
	savePending(t, root, p)
	if _, err := Recover(root); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryRecognizesCommittedReceiptAfterLostCleanup(t *testing.T) {
	root, p := pendingFixture(t, true)
	if err := os.Remove(pendingPath(root)); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, f := range p.Files {
		files[f.Path] = f.After
	}
	bound := p.Bound
	bound.Kind = trailers.KindOpen
	if err := Write(root, bound, files, p.Owned, "Open target\n\n"+bound.String()); err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, root)
	savePending(t, root, p)
	if removed, err := Recover(root); err != nil || removed != "" {
		t.Fatalf("committed effect rolled back: %s %v", removed, err)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("recovery repeated commit")
	}
	for _, f := range p.Files {
		b, err := os.ReadFile(filepath.Join(root, f.Path))
		if err != nil || string(b) != string(f.After) {
			t.Fatalf("committed bytes erased: %s %v", b, err)
		}
	}
}

func TestGuardPreventsUnrecoveredWriterAndPreservesLaterJournal(t *testing.T) {
	root, _ := pendingFixture(t, true)
	if err := Guard(root); err == nil {
		t.Fatal("unguarded publication")
	}
	// An unrelated raw commit is outside selected writers' recovery protocol.
	// Without the exact receipt, advancing HEAD does not grant rollback authority.
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "Later journal")
	if _, err := Recover(root); err == nil || !strings.Contains(err.Error(), "advanced") {
		t.Fatalf("uncertain commit silently rolled back: %v", err)
	}
	if _, err := os.Stat(pendingPath(root)); err != nil {
		t.Fatal("uncertainty receipt removed", err)
	}
}

func TestRecoveryBeforeFirstPublication(t *testing.T) {
	root, p := pendingFixture(t, true)
	if _, err := os.Stat(filepath.Join(root, "projects")); !os.IsNotExist(err) {
		t.Fatal("fixture published a directory")
	}
	if removed, err := Recover(root); err != nil || removed != p.Owned {
		t.Fatalf("recover before publication: %s %v", removed, err)
	}
}

func TestCommitEffectPreservesUnrelatedStagedAndWorkingBytes(t *testing.T) {
	root, p := pendingFixture(t, true)
	if err := os.Remove(pendingPath(root)); err != nil {
		t.Fatal(err)
	}
	const unrelated = "unrelated.md"
	gittest.WriteAndCommit(t, root, unrelated, "committed\n", "Seed unrelated work")
	abs := filepath.Join(root, unrelated)
	if err := os.WriteFile(abs, []byte("staged\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "--", unrelated)
	if err := os.WriteFile(abs, []byte("working\n"), 0644); err != nil {
		t.Fatal(err)
	}
	files := make(map[string][]byte, len(p.Files))
	for _, f := range p.Files {
		files[f.Path] = f.After
	}
	if err := Write(root, p.Bound, files, p.Owned, "Open target\n\n"+p.Bound.String()); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Output(t, root, "show", "HEAD:"+unrelated); got != "committed" {
		t.Fatalf("effect absorbed unrelated work: %q", got)
	}
	if got := gittest.Output(t, root, "show", ":"+unrelated); got != "staged" {
		t.Fatalf("effect replaced the unrelated index entry: %q", got)
	}
	if got, err := os.ReadFile(abs); err != nil || string(got) != "working\n" {
		t.Fatalf("effect changed unrelated working bytes: %q %v", got, err)
	}
	for _, f := range p.Files {
		if got := gittest.Output(t, root, "show", ":"+f.Path); got != strings.TrimSpace(string(f.After)) {
			t.Fatalf("effect missing from normal index: %s %q", f.Path, got)
		}
	}
	if _, err := os.Stat(alternateIndexPath(root)); !os.IsNotExist(err) {
		t.Fatalf("temporary index still exists: %v", err)
	}
}
