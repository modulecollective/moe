//go:build linux

package clonereclaim

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runowner"
)

func terminalTestBasis(status string) DisposalBasis {
	return DisposalBasis{
		Purpose: "terminal",
		Terminal: disposalTerminal{TerminalEvidence: run.TerminalEvidence{
			Commit: strings.Repeat("a", 40), Status: status, At: time.Now().UTC().Truncate(time.Second),
		}},
	}
}

func disposalFixture(t *testing.T) (*runowner.Handle, *Registry, Disposal) {
	t.Helper()
	return disposalWithBasis(t, terminalTestBasis(run.StatusClosed))
}

func disposalWithBasis(t *testing.T, basis DisposalBasis) (*runowner.Handle, *Registry, Disposal) {
	t.Helper()
	h, path := registryFixture(t)
	r, err := Enroll(h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	writeFixture(t, filepath.Join(path, "nested", "evidence"), "keep until authorized")
	writeFixture(t, filepath.Join(h.Root, "sibling"), "survives")
	if err := os.Symlink(filepath.Join(h.Root, "sibling"), filepath.Join(path, "outside-link")); err != nil {
		t.Fatal(err)
	}
	d, err := r.BeginDisposal(h, basis, CleanupPlan{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.AuthorizeRemoval(h, d, CleanupPlan{}); err != nil {
		t.Fatal(err)
	}
	return h, r, d
}
func writeFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckNestedMounts(t *testing.T) {
	for _, tc := range []struct {
		name, root, point string
		hold              bool
	}{
		{"nested", "/tmp/clone", "/tmp/clone/deps", true},
		{"root", "/tmp/clone", "/tmp/clone", true},
		{"sibling", "/tmp/clone", "/tmp/clone-next/deps", false},
		{"ancestor", "/tmp/clone", "/tmp", false},
		{"escapes", "/tmp/clone name\\with\tnewline\n", `/tmp/clone\040name\134with\011newline\012/deps`, true},
		{"literal escape", `/tmp/clone\040`, `/tmp/clone\134040/deps`, true},
		{"escaped sibling", "/tmp/clone ", `/tmp/clone\134040/deps`, false},
		{"unicode whitespace", "/tmp/clone\u00a0name", "/tmp/clone\u00a0name/deps", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkNestedMounts(tc.root, "1 2 3:4 / / rw - tmpfs tmpfs rw\n3 1 3:4 /outside "+tc.point+" rw - tmpfs tmpfs rw\n")
			if tc.hold {
				if _, ok := errors.AsType[*UnsafeTreeError](err); !ok {
					t.Fatalf("expected mount hold, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
	if err := checkNestedMounts("/tmp/clone", "malformed\n"); err == nil {
		t.Fatal("malformed mount table accepted")
	}
}

func TestConfinedRemovalAndNewGeneration(t *testing.T) {
	h, r, d := disposalFixture(t)
	outside := filepath.Join(h.Root, "sibling")
	// A link added before authorization is removed as a link, never traversed.
	if err := r.FinishRemoval(h, d.ID, d.Basis); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.Identity.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("live tree survived: %v", err)
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "survives" {
		t.Fatalf("outside changed: %q %v", b, err)
	}
	if err := r.FinishRemoval(h, d.ID, d.Basis); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if err := CheckRunRecovery(h); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.Identity.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.InitAt(t, r.Identity.Path)
	gittest.Commit(t, r.Identity.Path, "new source")
	next, err := Enroll(h)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if next.Identity.Generation == r.Identity.Generation {
		t.Fatal("generation reused")
	}
	if err := r.FinishRemoval(h, d.ID, d.Basis); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(next.Identity.Path); err != nil {
		t.Fatal("old authorization touched replacement:", err)
	}
}

func TestConfinedRemovalRejectsNestedReposAndReceiptFault(t *testing.T) {
	h, path := registryFixture(t)
	r, err := Enroll(h)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := os.MkdirAll(filepath.Join(path, "nested", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CheckTree(h, false); err == nil {
		t.Fatal("nested repo admitted")
	}
	if err := os.Remove(filepath.Join(path, "nested", ".git")); err != nil {
		t.Fatal(err)
	}
	previous := syncRecordFile
	syncRecordFile = func(f *os.File) error {
		if strings.Contains(f.Name(), ".publish-") {
			return errors.New("injected sync failure")
		}
		return previous(f)
	}
	defer func() { syncRecordFile = previous }()
	if _, err := r.BeginDisposal(h, DisposalBasis{Purpose: "rebind", Preservation: "independently_preserved"}, CleanupPlan{}); err == nil {
		t.Fatal("unsynced intent accepted")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("tree lost before durable intent")
	}
}

func TestConfinedRemovalReconcilesMissingFinalReceipt(t *testing.T) {
	h, r, d := disposalFixture(t)
	attempt, err := r.disposalDir(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Close()
	// Simulate the final publication being absent after completed tree removal.
	if err := r.FinishRemoval(h, d.ID, d.Basis); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(attempt.Name(), "removed.json")); err != nil {
		t.Fatal(err)
	}
	if err := r.FinishRemoval(h, d.ID, d.Basis); err != nil {
		t.Fatal(err)
	}
}

func TestConfinedRemovalRejectsSubstitutionAtRename(t *testing.T) {
	h, r, d := disposalWithBasis(t, terminalTestBasis(run.StatusMerged))
	rename := renameCloneTree
	defer func() { renameCloneTree = rename }()
	renameCloneTree = func(parent *os.File, old string, attempt *os.File, name string) error {
		if err := os.Rename(r.Identity.Path, r.Identity.Path+"-admitted"); err != nil {
			return err
		}
		writeFixture(t, filepath.Join(r.Identity.Path, "replacement"), "survives")
		return renameNoReplace(parent, old, attempt, name)
	}
	if err := r.FinishRemoval(h, d.ID, d.Basis); err == nil {
		t.Fatal("substituted tree deleted")
	}
	for _, path := range []string{filepath.Join(r.Identity.Path, "replacement"), filepath.Join(r.Identity.Path+"-admitted", "nested", "evidence")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal("substitution lost contents:", err)
		}
	}
}

func TestConfinedRemovalResumesParentSyncFailure(t *testing.T) {
	h, r, d := disposalFixture(t)
	sync := syncRecordFile
	injected := false
	syncRecordFile = func(file *os.File) error {
		if file.Name() == filepath.Dir(r.Identity.Path) && !injected {
			injected = true
			return errors.New("quarantine parent sync fault")
		}
		return sync(file)
	}
	err := r.FinishRemoval(h, d.ID, d.Basis)
	syncRecordFile = sync
	if err == nil || !injected {
		t.Fatal("parent sync fault did not stop removal")
	}
	pending, yes, err := r.PendingRemoval()
	if err != nil || !yes || pending.ID != d.ID {
		t.Fatalf("pending authorization lost: %v %v", yes, err)
	}
	if err := CheckRunRecovery(h); err == nil {
		t.Fatal("pending removal admitted recreation")
	}
	if err := r.FinishRemoval(h, d.ID, d.Basis); err != nil {
		t.Fatal("private-tree retry:", err)
	}
	if err := CheckRunRecovery(h); err != nil {
		t.Fatal("completed retry did not permit recreation:", err)
	}
}

func TestConfinedRemovalRequiresExactAuthorization(t *testing.T) {
	h, r, d := disposalWithBasis(t, terminalTestBasis(run.StatusMerged))
	attempt, err := r.disposalDir(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Close()
	auth, err := readRecord[removalAuthorization](attempt, "removal-authorized.json")
	if err != nil {
		t.Fatal(err)
	}
	auth.Identity.Inode++
	b, err := json.Marshal(auth)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(attempt.Name(), "removal-authorized.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.FinishRemoval(h, d.ID, d.Basis); err == nil {
		t.Fatal("foreign authorization deleted tree")
	}
	if _, err := os.Stat(filepath.Join(r.Identity.Path, "nested", "evidence")); err != nil {
		t.Fatal("authorization failure lost contents")
	}
}

func TestConfinedRemovalResumesPartialInventoryWithoutTouchingReplacement(t *testing.T) {
	h, r, d := disposalWithBasis(t, DisposalBasis{Purpose: "rebind", Preservation: "independently_preserved"})
	attempt, err := r.disposalDir(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Close()
	parent, err := openAbsoluteDir(filepath.Dir(r.Identity.Path))
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	if err := renameNoReplace(parent, filepath.Base(r.Identity.Path), attempt, "tree"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(attempt.Name(), "tree", "nested", "evidence")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(r.Identity.Path, "replacement"), "survives")
	if err := r.FinishRemoval(h, d.ID, d.Basis); err != nil {
		t.Fatal("partial inventory could not resume:", err)
	}
	if b, err := os.ReadFile(filepath.Join(r.Identity.Path, "replacement")); err != nil || string(b) != "survives" {
		t.Fatal("retry touched original-path replacement")
	}
	if _, err := os.Stat(filepath.Join(attempt.Name(), "tree")); !os.IsNotExist(err) {
		t.Fatal("authorized partial tree survived")
	}
}

func TestLegacyRebindRemovalRefusesChangedInventory(t *testing.T) {
	for _, kind := range []string{"new", "changed"} {
		t.Run(kind, func(t *testing.T) {
			fresh := DisposalBasis{Purpose: "rebind", Preservation: "independently_preserved"}
			legacy := fresh
			expired := false
			deadline := time.Time{}
			legacy.LegacyExpired = &expired
			legacy.Terminal.LegacyDeadline = &deadline
			h, r, d := disposalWithBasis(t, legacy)
			if err := r.InspectRemoval(h, d.ID, fresh); err != nil {
				t.Fatalf("legacy rebind receipt: %v", err)
			}
			attempt, err := r.disposalDir(d.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer attempt.Close()
			tree := filepath.Join(attempt.Name(), "tree")
			if err := os.Rename(r.Identity.Path, tree); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(tree, "new-output")
			if kind == "changed" {
				path = filepath.Join(tree, "nested", "evidence")
			}
			writeFixture(t, path, "local work")
			writeFixture(t, filepath.Join(r.Identity.Path, "replacement"), "survives")
			for _, operation := range []func() error{
				func() error { return r.InspectRemoval(h, d.ID, fresh) },
				func() error { return r.FinishRemoval(h, d.ID, fresh) },
			} {
				if err := operation(); err == nil || !strings.Contains(err.Error(), "changed since") {
					t.Fatal("rebind retry admitted changed inventory:", err)
				}
			}
			for file, want := range map[string]string{
				path: "local work", filepath.Join(r.Identity.Path, "replacement"): "survives",
			} {
				if b, err := os.ReadFile(file); err != nil || string(b) != want {
					t.Fatalf("lost %s: %q %v", file, b, err)
				}
			}
			t.Logf("inspect and finish held with %s files in the legacy rebind inventory", kind)
		})
	}
}

func TestRemovalRequiresExactTerminalAuthority(t *testing.T) {
	for _, field := range []string{"commit", "status", "time", "purpose"} {
		t.Run(field, func(t *testing.T) {
			basis := terminalTestBasis(run.StatusClosed)
			h, r, d := disposalWithBasis(t, basis)
			fresh := d.Basis
			switch field {
			case "commit":
				fresh.Terminal.Commit = strings.Repeat("d", 40)
			case "status":
				fresh.Terminal.Status = run.StatusInProgress
			case "time":
				fresh.Terminal.At = time.Now()
			case "purpose":
				fresh.Purpose = "rebind"
			}
			if err := r.InspectRemoval(h, d.ID, fresh); err == nil {
				t.Fatal("changed authority inspected")
			}
			if err := r.FinishRemoval(h, d.ID, fresh); err == nil {
				t.Fatal("changed authority removed")
			}
			if _, err := os.Stat(r.Identity.Path); err != nil {
				t.Fatal("refusal lost tree", err)
			}
		})
	}
}

func TestDisposalRequiresPreservation(t *testing.T) {
	for _, purpose := range []string{"terminal", "rebind"} {
		for _, status := range []string{run.StatusMerged, run.StatusClosed, run.StatusPromoted} {
			for _, expired := range []bool{false, true} {
				basis := terminalTestBasis(status)
				basis.Purpose = purpose
				basis.LegacyExpired = &expired
				want := purpose == "rebind"
				if got := basis.RequiresPreservation(); got != want {
					t.Fatalf("%+v: got %v want %v", basis, got, want)
				}
			}
		}
	}
	h, path := registryFixture(t)
	r, err := Enroll(h)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, basis := range []DisposalBasis{
		{Purpose: "terminal"},
		terminalTestBasis(run.StatusPushed),
		{Purpose: "rebind"},
		{Purpose: "invalid"},
	} {
		if _, err := r.BeginDisposal(h, basis, CleanupPlan{}); err == nil {
			t.Fatalf("invalid basis admitted: %+v", basis)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}
