package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
)

func TestRetiredPulseInputIsInertAcrossCLIAndSurvey(t *testing.T) {
	root := surveyFixture(t)
	t.Setenv("MOE_HOME", root)
	const path = "projects/_cabinet/pulse-notes.json"
	const original = "legacy original operator text; intentionally not current JSON\n"
	gittest.WriteAndCommit(t, root, path, original, "retain legacy pulse input as inert history")
	head := gittest.HeadSHA(t, root)
	group, _ := LookupGroup("pulse")
	if group.Lookup("note") != nil {
		t.Fatal("pulse input writer still registered")
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"pulse", "note", "do not replay"}, &out, &errb); code == 0 {
		t.Fatal("retired pulse note accepted", code)
	}
	out.Reset()
	errb.Reset()
	if code := runInputList(nil, &out, &errb); code != 0 || strings.Contains(out.String(), "legacy original") || strings.Contains(out.String(), "for the pulse") {
		t.Fatalf("legacy input listed: %d %s %s", code, out.String(), errb.String())
	}
	prompt := pulseKickoffFromScan(mustPulseScan(t, root), root, "pulse-next", io.Discard)
	if strings.Contains(prompt, "legacy original") || strings.Contains(prompt, "Notes from the operator") {
		t.Fatal("legacy queue reached survey")
	}
	body, err := os.ReadFile(filepath.Join(root, path))
	if err != nil || string(body) != original || gittest.HeadSHA(t, root) != head || gittest.Output(t, root, "status", "--porcelain") != "" {
		t.Fatal("retirement changed or consumed legacy bytes", err)
	}
}
