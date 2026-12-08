//go:build linux

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

func TestCloneGCRejectsSameDeviceBindMount(t *testing.T) {
	out := runCloneMountFixture(t, "TestCloneGCBindMountHelper", "MOE_TEST_CLONE_BIND=1")
	for _, want := range []string{"same-device bind held before teardown", "late same-device bind stopped deletion; exact-run retry removed quarantine"} {
		if !strings.Contains(out, want) {
			t.Fatalf("helper did not exercise %q: %s", want, out)
		}
	}
}

func runCloneMountFixture(t *testing.T, helper string, env ...string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("unshare", "--user", "--map-root-user", "--mount", "--fork", exe, "-test.run=^"+helper+"$", "-test.v")
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil && strings.HasPrefix(string(out), "unshare: ") && strings.Contains(string(out), "Operation not permitted") {
		t.Skipf("isolated bind fixture unavailable: %s", out)
	}
	if err != nil {
		t.Fatalf("bind fixture: %v\n%s", err, out)
	}
	t.Log(strings.TrimSpace(string(out)))
	return string(out)
}

func TestCloneRecoveryInUnapprovedMountView(t *testing.T) {
	root, resources := changedTeardownFixture(t, run.StatusClosed)
	seedIgnoredDependencies(t, resources.clone)
	result := assertChangedTeardownHold(t)
	outside := filepath.Join(filepath.Dir(resources.receipt), "outside")
	gittest.WriteFile(t, filepath.Join(outside, "sentinel"), "survives")
	out := runCloneMountFixture(t, "TestCloneRecoveryMountHelper",
		"MOE_TEST_RECOVERY_ROOT="+root, "MOE_TEST_RECOVERY_CLONE="+resources.clone,
		"MOE_TEST_RECOVERY_OUTSIDE="+outside, "MOE_TEST_RECOVERY_RECEIPT="+result.Receipt)
	for _, want := range []string{"bind refused before host-view approval", "late bind refused before hook approval", "new host view recovered"} {
		if !strings.Contains(out, want) {
			t.Fatalf("helper did not exercise %q: %s", want, out)
		}
	}
	resources.assertRetained(t)
	report, code := gcReport(t, "--apply", "tele/finish")
	if result := report.Candidates[0]; code != 0 || result.Outcome != "removed" || result.Reason != "closed_disposable" {
		t.Fatalf("GC after approval in new namespace: exit %d %+v", code, result)
	}
	resources.assertReleased(t)
	if body, err := os.ReadFile(filepath.Join(outside, "sentinel")); err != nil || string(body) != "survives" {
		t.Fatalf("bind source changed: %q, %v", body, err)
	}
	t.Log("moe clone gc --json --apply tele/finish: removed after recovery in the new mount namespace; bind source survived")
}

func TestCloneRecoveryMountHelper(t *testing.T) {
	root := os.Getenv("MOE_TEST_RECOVERY_ROOT")
	if root == "" {
		return
	}
	if err := syscall.Mount("", "/", "", syscall.MS_PRIVATE|syscall.MS_REC, ""); err != nil {
		t.Fatal(err)
	}
	outside := os.Getenv("MOE_TEST_RECOVERY_OUTSIDE")
	receipt := os.Getenv("MOE_TEST_RECOVERY_RECEIPT")
	target := filepath.Join(os.Getenv("MOE_TEST_RECOVERY_CLONE"), "mounted dir")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	mounted := false
	bind := func() {
		if err := syscall.Mount(outside, target, "", syscall.MS_BIND, ""); err != nil {
			t.Fatal(err)
		}
		mounted = true
		src, err := os.Stat(outside)
		if err != nil {
			t.Fatal(err)
		}
		dest, err := os.Stat(target)
		if err != nil || !os.SameFile(src, dest) {
			t.Fatalf("fixture is not a same-device bind: %v", err)
		}
	}
	unmount := func() {
		if mounted {
			if err := syscall.Unmount(target, 0); err != nil {
				t.Fatal(err)
			}
			mounted = false
		}
	}
	defer unmount()
	countReceipts := func(wantViews, wantHooks int) {
		t.Helper()
		for pattern, want := range map[string]int{
			"views/*.json": wantViews, "resources/*/approvals/*.json": wantHooks,
		} {
			files, err := filepath.Glob(filepath.Join(receipt, pattern))
			if err != nil || len(files) != want {
				t.Fatalf("receipts matching %s: %v, %v, want %d", pattern, files, err, want)
			}
		}
	}

	bind()
	out := driveCloneRecoveryTTY(t, root, "", nil, 1, "nested mount in clone")
	if !strings.Contains(out, "host mount view requires explicit revalidation") || strings.Contains(out, "approve teardown") {
		t.Fatalf("expected a new host view to stop before digest approval:\n%s", out)
	}
	countReceipts(0, 0)
	t.Log("bind refused before host-view approval")
	unmount()

	driveCloneRecoveryTTY(t, root, "tele/finish approve teardown", bind, 1, "nested mount in clone")
	countReceipts(1, 0)
	t.Log("late bind refused before hook approval")
	unmount()

	driveCloneRecoveryTTY(t, root, "tele/finish approve teardown", nil, 0, "recovered tele/finish; clone retained")
	countReceipts(1, 1)
	t.Log("new host view recovered")
}

func TestCloneGCBindMountHelper(t *testing.T) {
	if os.Getenv("MOE_TEST_CLONE_BIND") != "1" {
		return
	}
	if err := syscall.Mount("", "/", "", syscall.MS_PRIVATE|syscall.MS_REC, ""); err != nil {
		t.Fatal(err)
	}
	root, path := gcFixture(t, run.StatusInProgress, time.Now().UTC())
	parent := installCloseResourceHooks(t, root, "tele")
	script := filepath.Join(root, "projects", "tele", "hooks", devEnvTeardownDirRel, "10-resources.sh")
	body, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteFile(t, script, string(body)+`mount --bind "$TEST_CLOSE_PARENT/outside" "$MOE_SANDBOX/mounted dir"
`)
	gittest.Run(t, root, "add", script)
	gittest.Commit(t, root, "exercise bind introduced by teardown")
	resources := allocateCloseResources(t, root, "tele", "finish")
	commitGCState(t, root, run.StatusClosed, time.Now().UTC())
	outside := filepath.Join(parent, "outside")
	gittest.WriteFile(t, filepath.Join(outside, "sentinel"), "survives")
	target := filepath.Join(path, "mounted dir")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mount(outside, target, "", syscall.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	mountedAt := target
	defer func() {
		if mountedAt != "" {
			if err := syscall.Unmount(mountedAt, 0); err != nil {
				t.Error(err)
			}
		}
	}()
	var a, b syscall.Stat_t
	if err := syscall.Stat(outside, &a); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Stat(target, &b); err != nil {
		t.Fatal(err)
	}
	if a.Dev != b.Dev {
		t.Fatal("fixture is not a same-device bind")
	}
	for _, args := range [][]string{{"tele/finish"}, {"--apply", "tele/finish"}} {
		report, code := gcReport(t, args...)
		if code != 0 || report.Candidates[0].Reason != "unsafe_tree" || report.Candidates[0].Outcome != "held" {
			t.Fatalf("mount was not held: %d %+v", code, report)
		}
	}
	resources.assertRetained(t)
	t.Log("same-device bind held before teardown")
	if err := syscall.Unmount(mountedAt, 0); err != nil {
		t.Fatal(err)
	}
	mountedAt = ""

	report, code := gcReport(t, "--apply", "tele/finish")
	result := report.Candidates[0]
	if code != 1 || result.Reason != "removal_failed" || !strings.Contains(result.Detail, "mount changed during removal") {
		t.Fatalf("late mount did not stop removal: %d %+v", code, result)
	}
	trees, err := filepath.Glob(filepath.Join(result.Receipt, "disposals", "*", "tree"))
	if err != nil || len(trees) != 1 {
		t.Fatalf("expected one quarantined tree: %v, %v", trees, err)
	}
	mountedAt = filepath.Join(trees[0], filepath.Base(target))
	if body, err := os.ReadFile(filepath.Join(mountedAt, "sentinel")); err != nil || string(body) != "survives" {
		t.Fatalf("mount contents changed: %q, %v", body, err)
	}
	gittest.WriteFile(t, filepath.Join(path, "replacement"), "keep replacement")
	report, code = gcReport(t, "tele/finish")
	result = report.Candidates[0]
	if code != 0 || result.Outcome != "held" || result.Reason != "pending_removal_unproven" || !strings.Contains(result.Detail, "nested mount in clone") {
		t.Fatalf("inspect with quarantine mount: %d %+v", code, result)
	}
	if err := syscall.Unmount(mountedAt, 0); err != nil {
		t.Fatal(err)
	}
	mountedAt = ""
	report, code = gcReport(t, "--apply", "tele/finish")
	result = report.Candidates[0]
	if code != 0 || result.Outcome != "removed" || result.Reason != "pending_removal" {
		t.Fatalf("quarantine retry: %d %+v", code, result)
	}
	if _, err := os.Stat(trees[0]); !os.IsNotExist(err) {
		t.Fatal("quarantine survived retry", err)
	}
	for file, want := range map[string]string{
		filepath.Join(path, "replacement"): "keep replacement",
		filepath.Join(outside, "sentinel"): "survives",
		resources.receipt:                  resources.owned + "\n",
	} {
		if body, err := os.ReadFile(file); err != nil || string(body) != want {
			t.Errorf("%s = %q, %v, want %q", file, body, err, want)
		}
	}
	t.Log("late same-device bind stopped deletion; exact-run retry removed quarantine")
}
