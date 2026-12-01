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
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("unshare", "--user", "--map-root-user", "--mount", "--fork", exe, "-test.run=^TestCloneGCBindMountHelper$", "-test.v")
	cmd.Env = append(os.Environ(), "MOE_TEST_CLONE_BIND=1")
	out, err := cmd.CombinedOutput()
	if err != nil && strings.HasPrefix(string(out), "unshare: ") && strings.Contains(string(out), "Operation not permitted") {
		t.Skipf("isolated bind fixture unavailable: %s", out)
	}
	if err != nil {
		t.Fatalf("bind fixture: %v\n%s", err, out)
	}
	for _, want := range []string{"same-device bind held before teardown", "late same-device bind stopped deletion; exact-run retry removed quarantine"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("helper did not exercise %q: %s", want, out)
		}
	}
	t.Log(strings.TrimSpace(string(out)))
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
	writeFile(t, script, string(body)+`mount --bind "$TEST_CLOSE_PARENT/outside" "$MOE_SANDBOX/mounted dir"
`)
	gittest.Run(t, root, "add", script)
	gittest.Commit(t, root, "exercise bind introduced by teardown")
	resources := allocateCloseResources(t, root, "tele", "finish")
	commitGCState(t, root, run.StatusMerged, time.Now().UTC().Add(-time.Hour))
	outside := filepath.Join(parent, "outside")
	writeFile(t, filepath.Join(outside, "sentinel"), "survives")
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
	writeFile(t, filepath.Join(path, "replacement"), "keep replacement")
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
