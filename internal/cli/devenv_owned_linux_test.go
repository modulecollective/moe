//go:build linux

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/clonereclaim"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/sandbox"
)

func ownedEnvFixture(t *testing.T) (*runowner.Handle, *run.Metadata, string) {
	t.Helper()
	root := newDevEnvTestRoot(t)
	md := &run.Metadata{Project: "tele", ID: "verify", Workflow: "sdlc", Status: run.StatusInProgress}
	path := sandbox.Path(root, md.Project, md.ID)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.InitAt(t, path)
	gittest.Commit(t, path, "source seed")
	h, err := runowner.Acquire(root, md.Project, md.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Release() })
	r, err := clonereclaim.Enroll(h)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	parent := t.TempDir()
	gittest.WriteFile(t, filepath.Join(parent, "sibling"), "outer resource must survive\n")
	t.Setenv("TEST_OWNED_PARENT", parent)
	t.Setenv("OWNED_ROOT", filepath.Join(parent, "sibling"))
	t.Setenv("MOE_HOME", filepath.Join(parent, "sibling"))
	t.Setenv("MOE_DEV_TMPDIR", filepath.Join(parent, "sibling"))
	writeHookScript(t, root, md.Project, "dev-env", "10-own.sh", ownedSetupScript)
	writeHookScript(t, root, md.Project, "dev-env-teardown", "10-down.sh", ownedCleanupScript)
	return h, md, parent
}

const ownedSetupScript = `#!/bin/sh
set -eu
owned=$(mktemp -d "$TEST_OWNED_PARENT/owned.XXXXXX")
printf 'create\n' >> "$TEST_OWNED_PARENT/setup"
printf 'OWNED_ROOT=%s\nMOE_DEV_TMPDIR=%s\nOWNED_TRACE=%s\n' "$owned" "$owned" "$TEST_OWNED_PARENT/cleanup"
`

const ownedCleanupScript = `#!/bin/sh
set -eu
test -d "$MOE_SANDBOX"
test -f "$MOE_SANDBOX/.moe/dev-env.env"
test -z "$MOE_HOME"
printf '%s\n' "$OWNED_ROOT" >> "$OWNED_TRACE"
if [ -d "$OWNED_ROOT" ]; then rm -r -- "$OWNED_ROOT"; fi
if [ -f "$TEST_OWNED_PARENT/fail" ]; then exit 13; fi
`

func TestOwnedDevEnvSetupRefreshAndTeardownUseOriginalAddresses(t *testing.T) {
	h, md, parent := ownedEnvFixture(t)
	env, fresh, err := devEnvSetupOwned(h, md, io.Discard, io.Discard)
	if err != nil || !fresh {
		t.Fatalf("setup: %v %v", fresh, err)
	}
	first := env["OWNED_ROOT"]
	if !strings.HasPrefix(first, parent+"/owned.") {
		t.Fatal("setup did not allocate fixture resource")
	}
	if _, fresh, err := devEnvSetupOwned(h, md, io.Discard, io.Discard); err != nil || fresh {
		t.Fatalf("cache hit: %v %v", fresh, err)
	}
	// A vanished managed directory triggers the actual CLI cache-refresh path.
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	env, fresh, err = devEnvSetupOwned(h, md, io.Discard, io.Discard)
	if err != nil || !fresh || env["OWNED_ROOT"] == first {
		t.Fatalf("refresh: %v %v", fresh, err)
	}
	second := env["OWNED_ROOT"]
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := devEnvTeardownOwned(ctx, h, md, "terminal", false, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(second); !os.IsNotExist(err) {
		t.Fatal("owned resource survived successful cleanup")
	}
	if b, err := os.ReadFile(filepath.Join(parent, "sibling")); err != nil || string(b) != "outer resource must survive\n" {
		t.Fatalf("ambient sentinel changed: %q %v", b, err)
	}
	trace, err := os.ReadFile(filepath.Join(parent, "cleanup"))
	if err != nil {
		t.Fatal(err)
	}
	if string(trace) != first+"\n"+second+"\n" {
		t.Fatalf("wrong cleanup addresses: %q", trace)
	}
	if err := devEnvTeardownOwned(ctx, h, md, "terminal", true, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	traceAgain, err := os.ReadFile(filepath.Join(parent, "cleanup"))
	if err != nil || !bytes.Equal(trace, traceAgain) {
		t.Fatal("completed cleanup replayed")
	}
	if _, err := os.Stat(sandbox.Path(h.Root, md.Project, md.ID)); err != nil {
		t.Fatal("environment cleanup removed clone")
	}
}

func TestOwnedDevEnvRefreshUsesRecordedTeardown(t *testing.T) {
	for _, kind := range []string{"resource-free", "allocated"} {
		t.Run(kind, func(t *testing.T) {
			h, md, parent := ownedEnvFixture(t)
			setup := filepath.Join(h.Root, "projects", md.Project, "hooks", devEnvDirRel, "10-own.sh")
			free := kind == "resource-free"
			if free {
				if err := os.Remove(setup); err != nil {
					t.Fatal(err)
				}
			}
			gittest.Run(t, h.Root, "add", "projects")
			gittest.Run(t, h.Root, "commit", "-m", "original hooks\n\nMoE-Project: tele\nMoE-Run: verify")
			firstRevision := gittest.HeadSHA(t, h.Root)
			if free {
				firstRevision = devEnvNoHookRevision
			}
			oldEnv, fresh, err := devEnvSetupOwned(h, md, io.Discard, io.Discard)
			if err != nil || !fresh {
				t.Fatalf("old setup: fresh=%v err=%v", fresh, err)
			}
			r, err := clonereclaim.LoadRegistry(h)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			cachePath := filepath.Join(r.Identity.Path, devEnvCacheRel)
			cache, ok, err := readDevEnvCacheRevision(cachePath)
			if err != nil || !ok || cache.revision != firstRevision {
				t.Fatalf("old cache: ok=%v err=%v revision=%s", ok, err, cache.revision)
			}
			oldScripts, err := ownedDevEnvScripts(h.Root, md.Project, devEnvTeardownDirRel)
			if err != nil {
				t.Fatal(err)
			}
			old, err := r.PlanCleanup(h, "refresh", oldScripts, false)
			if err != nil || old.Resources.ResourceFree != free || len(oldScripts) != 1 {
				t.Fatalf("old ownership: free=%v scripts=%v err=%v", free, oldScripts, err)
			}
			if free && string(old.Resources.Cache) != "# moe-dev-env-v1 tele/verify none\n" {
				t.Fatal("initial environment did not save a header-only cache")
			}

			writeHookScript(t, h.Root, md.Project, "dev-env", "20-revision.sh", "#!/bin/sh\nprintf 'SETUP_REVISION=new\\n'\n")
			if free {
				writeHookScript(t, h.Root, md.Project, "dev-env", "10-own.sh", ownedSetupScript)
			}
			writeHookScript(t, h.Root, md.Project, "dev-env-teardown", "05-new.sh", `#!/bin/sh
set -eu
printf 'new %s\n' "$OWNED_ROOT" >> "$OWNED_TRACE"
`)
			gittest.Run(t, h.Root, "add", "projects")
			gittest.Run(t, h.Root, "commit", "-m", "successor setup\n\nMoE-Project: tele\nMoE-Run: verify")
			var stderr bytes.Buffer
			env, fresh, err := devEnvSetupOwned(h, md, io.Discard, &stderr)
			if err != nil || !fresh || env["SETUP_REVISION"] != "new" || env["OWNED_ROOT"] == oldEnv["OWNED_ROOT"] {
				t.Fatalf("refresh: fresh=%v err=%v log=%s", fresh, err, &stderr)
			}
			if !strings.Contains(stderr.String(), "predates this run's hook revision") {
				t.Fatalf("refresh did not use revision invalidation: %s", &stderr)
			}
			cache, ok, err = readDevEnvCacheRevision(cachePath)
			if err != nil || !ok || cache.revision != gittest.HeadSHA(t, h.Root) {
				t.Fatalf("successor cache: ok=%v err=%v revision=%s", ok, err, cache.revision)
			}
			assertOwnedCleanupReceipt(t, old, oldScripts)
			tracePath := filepath.Join(parent, "cleanup")
			var wantTrace string
			if free {
				if _, err := os.Stat(tracePath); !os.IsNotExist(err) {
					t.Fatalf("free cleanup ran hooks: %v", err)
				}
			} else {
				first := oldEnv["OWNED_ROOT"]
				wantTrace = first + "\n"
				if _, err := os.Stat(first); !os.IsNotExist(err) {
					t.Fatalf("old allocation survived refresh: %v", err)
				}
			}
			if _, fresh, err := devEnvSetupOwned(h, md, io.Discard, io.Discard); err != nil || fresh {
				t.Fatalf("successor cache hit: fresh=%v err=%v", fresh, err)
			}
			wantSetups := "create\n"
			if !free {
				wantSetups += "create\n"
			}
			if setups, err := os.ReadFile(filepath.Join(parent, "setup")); err != nil || string(setups) != wantSetups {
				t.Fatalf("setup effects=%q err=%v want=%q", setups, err, wantSetups)
			}
			current, err := ownedDevEnvScripts(h.Root, md.Project, devEnvTeardownDirRel)
			if err != nil {
				t.Fatal(err)
			}
			next, err := r.PlanCleanup(h, "terminal", current, false)
			if err != nil || len(current) != 2 || !slices.Equal(next.Resources.Teardown, current) || next.Resources.Previous != old.Resources.ID {
				t.Fatalf("successor receipt: scripts=%v err=%v", current, err)
			}
			if err := devEnvTeardownOwned(t.Context(), h, md, "terminal", false, io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			assertOwnedCleanupReceipt(t, next, current)
			wantTrace += "new " + env["OWNED_ROOT"] + "\n" + env["OWNED_ROOT"] + "\n"
			if trace, err := os.ReadFile(tracePath); err != nil || string(trace) != wantTrace {
				t.Fatalf("cleanup effects=%q err=%v want=%q", trace, err, wantTrace)
			}
			if _, err := os.Stat(env["OWNED_ROOT"]); !os.IsNotExist(err) {
				t.Fatalf("successor allocation survived cleanup: %v", err)
			}
			t.Logf("%s cache refreshed at its owning revision, then reused; both cleanup receipts match the effects", kind)
		})
	}
}

func assertOwnedCleanupReceipt(t *testing.T, plan clonereclaim.CleanupPlan, scripts []clonereclaim.Script) {
	t.Helper()
	var clear struct{ Attempt string }
	read := func(path string, dest any) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, dest); err != nil {
			t.Fatal(err)
		}
	}
	read(filepath.Join(plan.Receipt, "cache-cleared.json"), &clear)
	attempt := filepath.Join(plan.Receipt, "attempts", clear.Attempt)
	var intent clonereclaim.CleanupIntent
	var result clonereclaim.CleanupCompletion
	read(filepath.Join(attempt, "intent.json"), &intent)
	read(filepath.Join(attempt, "teardown-complete.json"), &result)
	if intent.ID != clear.Attempt || result.Attempt != clear.Attempt || intent.Resource != plan.Resources.ID ||
		result.Resource != plan.Resources.ID || intent.CacheDigest != plan.Resources.Digest ||
		intent.Purpose != plan.Purpose || result.ExitCode != 0 || !slices.Equal(intent.Scripts, scripts) {
		t.Fatalf("cleanup receipt disagrees with ownership or selected hooks: %+v, %+v", intent, result)
	}
}

func TestOwnedDevEnvUnavailableRecordedHookHoldsDespiteAddition(t *testing.T) {
	for _, kind := range []string{"removed", "renamed", "non-executable"} {
		t.Run(kind, func(t *testing.T) {
			h, md, parent := ownedEnvFixture(t)
			env, _, err := devEnvSetupOwned(h, md, io.Discard, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			cachePath := filepath.Join(sandbox.Path(h.Root, md.Project, md.ID), devEnvCacheRel)
			before, err := os.ReadFile(cachePath)
			if err != nil {
				t.Fatal(err)
			}
			added := writeHookScript(t, h.Root, md.Project, "dev-env-teardown", "05-new.sh", `#!/bin/sh
printf 'unexpected\n' >> "$OWNED_TRACE"
`)
			original := filepath.Join(filepath.Dir(added), "10-down.sh")
			switch kind {
			case "removed":
				err = os.Remove(original)
			case "renamed":
				err = os.Rename(original, filepath.Join(filepath.Dir(added), "11-down.sh"))
			case "non-executable":
				err = os.Chmod(original, 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := devEnvTeardownOwned(t.Context(), h, md, "terminal", false, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "teardown scripts missing or changed") {
				t.Fatalf("expected cleanup hold, got %v", err)
			}
			after, err := os.ReadFile(cachePath)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("refusal changed owned cache: %v", err)
			}
			if _, err := os.Stat(env["OWNED_ROOT"]); err != nil {
				t.Fatalf("refusal lost original resource: %v", err)
			}
			if _, err := os.Stat(filepath.Join(parent, "cleanup")); !os.IsNotExist(err) {
				t.Fatalf("cleanup ran despite unavailable recorded hook: %v", err)
			}
			t.Logf("%s recorded path held cleanup with the cache and resource intact", kind)
		})
	}
}

func TestOwnedDevEnvFailedTeardownBlocksSetupAndRetriesSavedSnapshot(t *testing.T) {
	h, md, parent := ownedEnvFixture(t)
	env, _, err := devEnvSetupOwned(h, md, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(sandbox.Path(h.Root, md.Project, md.ID), devEnvCacheRel)
	original, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteFile(t, filepath.Join(parent, "fail"), "fail after partial cleanup")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := devEnvTeardownOwned(ctx, h, md, "refresh", false, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "exited 13") {
		t.Fatalf("failure not reported: %v", err)
	}
	if _, _, err := devEnvSetupOwned(h, md, io.Discard, io.Discard); err == nil {
		t.Fatal("stage overwrote pending cleanup")
	}
	if b, err := os.ReadFile(cachePath); err != nil || !bytes.Equal(b, original) {
		t.Fatal("failed teardown lost cache")
	}
	if err := os.Remove(filepath.Join(parent, "fail")); err != nil {
		t.Fatal(err)
	}
	if err := devEnvTeardownOwned(ctx, h, md, "refresh", true, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	trace, err := os.ReadFile(filepath.Join(parent, "cleanup"))
	if err != nil {
		t.Fatal(err)
	}
	if string(trace) != strings.Repeat(env["OWNED_ROOT"]+"\n", 2) {
		t.Fatalf("retry substituted addresses: %q", trace)
	}
	if _, err := os.Stat(filepath.Join(parent, "sibling")); err != nil {
		t.Fatal("ambient resource was touched")
	}
	if _, fresh, err := devEnvSetupOwned(h, md, io.Discard, io.Discard); err != nil || !fresh {
		t.Fatalf("completed cleanup did not permit fresh setup: %v %v", fresh, err)
	}
}

func TestOwnedDevEnvChangedHookRefusesAndRemovedTeardownSetsUp(t *testing.T) {
	h, md, parent := ownedEnvFixture(t)
	if _, _, err := devEnvSetupOwned(h, md, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(h.Root, "projects", md.Project, "hooks", devEnvTeardownDirRel, "10-down.sh")
	writeHookScript(t, h.Root, md.Project, "dev-env-teardown", "10-down.sh", "#!/bin/sh\nexit 0\n")
	if err := devEnvTeardownOwned(context.Background(), h, md, "terminal", false, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "missing or changed") {
		t.Fatalf("changed hook accepted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(parent, "cleanup")); !os.IsNotExist(err) {
		t.Fatal("changed hook cleanup ran")
	}
	if err := os.WriteFile(script, []byte(ownedCleanupScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := devEnvTeardownOwned(context.Background(), h, md, "terminal", false, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(script); err != nil {
		t.Fatal(err)
	}
	// With the teardown hook gone, a fresh setup records an empty teardown
	// inventory rather than refusing.
	if _, fresh, err := devEnvSetupOwned(h, md, io.Discard, io.Discard); err != nil || !fresh {
		t.Fatalf("setup after teardown hook removal: fresh=%v err=%v", fresh, err)
	}
}

func TestOwnedDevEnvWithoutTeardownHooks(t *testing.T) {
	h, md, parent := ownedEnvFixture(t)
	teardownDir := filepath.Join(h.Root, "projects", md.Project, "hooks", devEnvTeardownDirRel)
	if err := os.RemoveAll(teardownDir); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(sandbox.Path(h.Root, md.Project, md.ID), devEnvCacheRel)
	tracePath := filepath.Join(parent, "cleanup")
	env, fresh, err := devEnvSetupOwned(h, md, io.Discard, io.Discard)
	if err != nil || !fresh || !strings.HasPrefix(env["OWNED_ROOT"], parent+"/owned.") {
		t.Fatalf("setup: fresh=%v err=%v env=%v", fresh, err, env)
	}
	first := env["OWNED_ROOT"]
	if _, fresh, err := devEnvSetupOwned(h, md, io.Discard, io.Discard); err != nil || fresh {
		t.Fatalf("cache hit: fresh=%v err=%v", fresh, err)
	}

	// Refresh: a vanished managed directory re-runs setup through the
	// teardown-less refresh cleanup.
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	env, fresh, err = devEnvSetupOwned(h, md, io.Discard, io.Discard)
	if err != nil || !fresh || env["OWNED_ROOT"] == first {
		t.Fatalf("refresh: fresh=%v err=%v", fresh, err)
	}

	// Terminal cleanup completes with nothing to run.
	r, err := ownedRunRegistry(h, md)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	plan, err := r.PlanCleanup(h, "terminal", nil, false)
	if err != nil || plan.Resources == nil || len(plan.Resources.Teardown) != 0 {
		t.Fatalf("terminal plan: %+v %v", plan.Resources, err)
	}
	if err := devEnvTeardownOwned(t.Context(), h, md, "terminal", false, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	assertOwnedCleanupReceipt(t, plan, nil)
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("cache survived cleanup: %v", err)
	}
	if err := r.ValidateEnvironment(h); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tracePath); !os.IsNotExist(err) {
		t.Fatalf("cleanup ran a hook: %v", err)
	}
	if _, fresh, err := devEnvSetupOwned(h, md, io.Discard, io.Discard); err != nil || !fresh {
		t.Fatalf("setup after cleanup: fresh=%v err=%v", fresh, err)
	}

	// A teardown hook added after setup does not join that snapshot's cleanup.
	marker := filepath.Join(parent, "late")
	writeHookScript(t, h.Root, md.Project, "dev-env-teardown", "10-late.sh", "#!/bin/sh\ntouch "+marker+"\n")
	if err := devEnvTeardownOwned(t.Context(), h, md, "terminal", false, io.Discard, io.Discard); err != nil {
		t.Fatalf("cleanup after a late hook addition: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("late hook ran for a snapshot that predates it: %v", err)
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("cache survived cleanup: %v", err)
	}
}
