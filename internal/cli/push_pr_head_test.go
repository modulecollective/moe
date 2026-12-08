package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

func (f *prRecordFixture) pushPR(t *testing.T) (stdout, stderr string, code int) {
	t.Helper()
	return f.runInRoot("sdlc", "push", "--pr", f.projectID+"/"+f.runID)
}

func (f *prRecordFixture) commitToClone(t *testing.T, name string) string {
	t.Helper()
	gittest.WriteFile(t, filepath.Join(f.clonePath, name), name+"\n")
	gittest.Run(t, f.clonePath, "add", name)
	gittest.Run(t, f.clonePath, "commit", "-m", "add "+name)
	return gittest.HeadSHA(t, f.clonePath)
}

func mustPRHeadIndex(t *testing.T, root, key string) (head, url, consent string) {
	t.Helper()
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	return idx.PRHead[key], idx.PRURL[key], idx.PushConsent[key]
}

func TestPushPRRecordsShippedHeadOnFirstPushAndUpdates(t *testing.T) {
	f := newPRRecordFixture(t)
	key := f.projectID + "/" + f.runID
	func() {
		defer withRideMode(rideDynamic)()
		if _, stderr, code := f.pushPR(t); code != 0 {
			t.Fatalf("first push: exit=%d stderr=%s", code, stderr)
		}
	}()
	first := lastCommitMessage(t, f.root)
	for _, want := range []string{"MoE-PR: " + f.url, "MoE-PR-Head: " + f.tipSHA} {
		if !strings.Contains(first, want) {
			t.Fatalf("first record missing %q:\n%s", want, first)
		}
	}
	if head, url, consent := mustPRHeadIndex(t, f.root, key); head != f.tipSHA || url != f.url || consent != "dynamic" {
		t.Fatalf("after first push: head=%s url=%s consent=%s", head, url, consent)
	}
	base := f.originHead()
	f.assertReviewPins(base, f.tipSHA)

	defer withRideMode(rideNone)()
	next := f.commitToClone(t, "second.txt")
	if _, stderr, code := f.pushPR(t); code != 0 {
		t.Fatalf("update push: exit=%d stderr=%s", code, stderr)
	}
	if got := gittest.Output(t, f.origin, "rev-parse", f.branch); strings.TrimSpace(got) != next {
		t.Fatalf("origin branch %s, want %s", got, next)
	}
	update := lastCommitMessage(t, f.root)
	if !strings.HasPrefix(update, run.PushSubject(f.projectID, f.runID, "PR head")) ||
		!strings.Contains(update, "MoE-PR-Head: "+next) || strings.Contains(update, "MoE-PR: ") {
		t.Fatalf("update record has the wrong shape:\n%s", update)
	}
	if files := gittest.Output(t, f.root, "show", "--format=", "--name-only", "HEAD"); strings.TrimSpace(files) != "" {
		t.Fatalf("head record touched files: %s", files)
	}
	if head, url, consent := mustPRHeadIndex(t, f.root, key); head != next || url != f.url || consent != "dynamic" {
		t.Fatalf("after update: head=%s url=%s consent=%s (URL and push consent must not move)", head, url, consent)
	}
	// Each push replaces the pins with the head it shipped.
	f.assertReviewPins(base, next)

	before := gittest.HeadSHA(t, f.root)
	if _, stderr, code := f.pushPR(t); code != 0 {
		t.Fatalf("same-tip push: exit=%d stderr=%s", code, stderr)
	}
	if gittest.HeadSHA(t, f.root) != before {
		t.Fatalf("re-push of the recorded head committed:\n%s", lastCommitMessage(t, f.root))
	}
}

func TestPushPRHeadRecordFailureRecoversOnRerun(t *testing.T) {
	f := newPRRecordFixture(t)
	defer withRideMode(rideNone)()
	if _, stderr, code := f.pushPR(t); code != 0 {
		t.Fatalf("first push: exit=%d stderr=%s", code, stderr)
	}
	next := f.commitToClone(t, "second.txt")

	hooks := t.TempDir()
	subject := run.PushSubject(f.projectID, f.runID, "PR head")
	script := fmt.Sprintf("#!/bin/sh\n[ \"$(head -1 \"$1\")\" = %q ] && exit 1\nexit 0\n", subject)
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, f.root, "config", "core.hooksPath", hooks)
	_, stderr, code := f.pushPR(t)
	if code == 0 || !strings.Contains(stderr, "only the record of its head is missing") {
		t.Fatalf("failed head record: exit=%d stderr=%s", code, stderr)
	}
	if got := strings.TrimSpace(gittest.Output(t, f.origin, "rev-parse", f.branch)); got != next {
		t.Fatalf("branch should be updated even though the record failed: %s", got)
	}
	if head, _, _ := mustPRHeadIndex(t, f.root, f.projectID+"/"+f.runID); head != f.tipSHA {
		t.Fatalf("failed record moved PRHead to %s", head)
	}
	gittest.Run(t, f.root, "config", "--unset", "core.hooksPath")
	if _, stderr, code := f.pushPR(t); code != 0 {
		t.Fatalf("rerun: exit=%d stderr=%s", code, stderr)
	}
	if head, _, _ := mustPRHeadIndex(t, f.root, f.projectID+"/"+f.runID); head != next {
		t.Fatalf("rerun did not record head: %s", head)
	}
}

func TestPushPRPendingRecordCarriesHead(t *testing.T) {
	f := newPRRecordFixture(t)
	defer withRideMode(rideNone)()
	lift, _ := strandPRRecord(t, f)
	if p := readPRPendingRecord(t, f.pushFixture); !strings.Contains(p.Msg, "MoE-PR-Head: "+f.tipSHA) {
		t.Fatalf("pending record lacks the shipped head:\n%s", p.Msg)
	}
	lift()
	if _, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID); code != 0 {
		t.Fatalf("resume: exit=%d stderr=%s", code, stderr)
	}
	if head, _, _ := mustPRHeadIndex(t, f.root, f.projectID+"/"+f.runID); head != f.tipSHA {
		t.Fatalf("resumed record head=%q, want %s", head, f.tipSHA)
	}
}
