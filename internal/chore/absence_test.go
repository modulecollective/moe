package chore

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOnceIfMissingValidation(t *testing.T) {
	valid := Spec{OnceIfMissing: "notes/sub dir/[literal]*"}
	if err := valid.Check("project", "seed"); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []Spec{
		{OnceIfMissing: "/absolute"},
		{OnceIfMissing: "../traversal"},
		{OnceIfMissing: "interior/../traversal"},
		{OnceIfMissing: "."},
		{OnceIfMissing: "notes", When: "a change matters"},
		{OnceIfMissing: "notes", Trigger: "*"},
		{OnceIfMissing: "notes", Cadence: "0s"},
		{OnceIfMissing: "notes", Cooldown: "1d"},
	} {
		if err := spec.Check("project", "seed"); err == nil {
			t.Fatalf("accepted %+v", spec)
		}
	}
}

func TestObserveAbsenceRejectsObstructedAncestors(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "projects/project")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	d := Definition{Project: "project", OnceIfMissing: "context/reference"}
	if missing, _, err := ObserveAbsence(root, d); err != nil || !missing {
		t.Fatalf("missing ancestor: %v, %v", missing, err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(base, "context")); err != nil {
		t.Fatal(err)
	}
	if missing, detail, err := ObserveAbsence(root, d); err != nil || missing || detail != "path is obstructed by a non-directory or symlink" {
		t.Fatalf("symlink ancestor: %v, %q, %v", missing, detail, err)
	}
}
