package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
)

func TestServePauseCLIWriter(t *testing.T) {
	root := spawnFixture(t)
	t.Setenv("MOE_HOME", root)
	var out bytes.Buffer
	command := func(args ...string) string {
		t.Helper()
		out.Reset()
		if code := Run(append([]string{"serve"}, args...), &out, &out); code != 0 {
			t.Fatalf("serve %v: %d %s", args, code, &out)
		}
		return out.String()
	}
	if got := command("status"); !strings.Contains(got, "unpaused") {
		t.Fatal(got)
	}
	if got := command("pause"); !strings.Contains(got, "new docket rides paused") {
		t.Fatal(got)
	}
	state, err := overrides.Read(root)
	if err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, root)
	command("pause")
	command("status")
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("duplicate/status committed")
	}
	if state.Revision != 1 {
		t.Fatalf("pause revision = %d", state.Revision)
	}
	if got := readServeState(root).bannerCluster(time.Now()); !strings.Contains(got, "new docket rides paused") {
		t.Fatal("pause invisible with serve stopped: " + got)
	}
	if got := command("unpause"); !strings.Contains(got, "unpaused") {
		t.Fatal(got)
	}
	if got := readServeState(root).bannerCluster(time.Now()); strings.Contains(got, "rides paused") {
		t.Fatal("unpause still on the banner: " + got)
	}
	for _, args := range [][]string{{"pause", "extra"}, {"unpause", "--dynamic"}, {"status", "extra"}} {
		out.Reset()
		if code := Run(append([]string{"serve"}, args...), &out, &out); code != 2 {
			t.Fatalf("extra operands %v: %d %s", args, code, &out)
		}
	}
	if got := strings.Join(completeWords(root, []string{"serve", ""}), ","); got != "pause,resolve-rex,status,unpause" {
		t.Fatalf("completion: %s", got)
	}
	if err := os.WriteFile(filepath.Join(root, overrides.FileName), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := Run([]string{"serve", "status"}, &out, &out); code != 1 || !strings.Contains(out.String(), "overrides.json") {
		t.Fatalf("malformed status: %d %s", code, &out)
	}
	if got := readServeState(root).bannerCluster(time.Now()); !strings.Contains(got, "pause unavailable") {
		t.Fatal("dash error missing: " + got)
	}
}
