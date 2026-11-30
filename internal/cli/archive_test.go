package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/session"
)

func TestArchiveReadsOriginalSparseSnapshotWithoutLiveOwner(t *testing.T) {
	root := conversationContextFixture(t)
	store := &conversation.Store{Root: root}
	at := time.Date(2026, 11, 29, 23, 59, 59, 0, time.UTC)
	turn, err := store.Accept("original-request", "Original recoverable λ token.", at)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct {
		kind    string
		payload any
	}{{conversation.Assistant, conversation.Message{ID: "answer", Text: strings.Repeat("Large original λ payload.\n", 5000)}}, {conversation.Terminal, conversation.TurnStatus{State: "completed"}}} {
		e, err := conversation.NewEvent(turn.Reference.ID, uint64(len(turn.Events)+1), at, p.kind, p.payload)
		if err != nil {
			t.Fatal(err)
		}
		turn.Events = append(turn.Events, e)
	}
	if err = store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	stage, err := session.Open(root, "tele", "work", "design")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Abandon(stage)
	if _, err = os.Stat(filepath.Join(stage.WorktreePath, turn.Reference.Path())); !os.IsNotExist(err) {
		t.Fatal("raw original materialized in sparse stage", err)
	}
	head := gittest.HeadSHA(t, stage.WorktreePath)
	// New primary-root originals must not leak into this forensic reader.
	if _, err = store.Accept("later-live", "Only the live primary sees this.", at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOE_HOME", stage.WorktreePath)
	invoke := func(args ...string) []byte {
		t.Helper()
		var out, errb bytes.Buffer
		if code := runArchive(args, &out, &errb); code != 0 {
			t.Fatalf("%v exit %d: %s", args, code, errb.String())
		}
		return out.Bytes()
	}
	var hits conversation.SearchPage
	if err = json.Unmarshal(invoke("--text", "original recoverable", "--date", "2026-11-29"), &hits); err != nil || len(hits.Hits) != 1 || hits.Hits[0].Reference.ID != turn.Reference.ID {
		t.Fatalf("indexed hit: %+v %v", hits, err)
	}
	var absent conversation.SearchPage
	json.Unmarshal(invoke("--text", "Only the live primary"), &absent)
	if len(absent.Hits) != 0 {
		t.Fatal("archive normalized to live root")
	}
	var page struct {
		Events []conversation.Event
		More   bool
	}
	if err = json.Unmarshal(invoke("--turn", turn.Reference.ID, "--after", "0", "--limit", "1"), &page); err != nil || len(page.Events) != 1 || !page.More {
		t.Fatal("original exchange page inaccessible", err)
	}
	var all strings.Builder
	offset := 0
	for {
		var chunk conversation.EventPage
		if err = json.Unmarshal(invoke("--turn", turn.Reference.ID, "--event", "2", "--offset", strconv.Itoa(offset), "--limit", "65536"), &chunk); err != nil {
			t.Fatal(err)
		}
		all.WriteString(chunk.Data)
		if chunk.Done {
			break
		}
		if chunk.Next <= offset {
			t.Fatal("original paging made no progress")
		}
		offset = chunk.Next
	}
	expected, _ := json.Marshal(turn.Events[1])
	if all.String() != string(expected) {
		t.Fatal("large original changed/truncated")
	}
	if gittest.HeadSHA(t, stage.WorktreePath) != head || gittest.Output(t, stage.WorktreePath, "status", "--porcelain") != "" {
		t.Fatal("readonly archive changed staged snapshot")
	}
	if _, err = os.Stat(filepath.Join(stage.WorktreePath, turn.Reference.Path())); !os.IsNotExist(err) {
		t.Fatal("archive hydrated omitted originals")
	}
}
func TestArchiveRejectsInvalidRequestsBeforeRootDiscovery(t *testing.T) {
	t.Setenv("MOE_HOME", "/missing-archive-root")
	for _, args := range [][]string{{"send", "hello"}, {"--turn", "x", "--event", "0"}, {"--after", "1"}, {"--event", "2", "--turn", "x", "--text", "query"}, {"--limit", "101"}, {"--turn", "x", "--event", "2", "--limit", "65537"}, {"--turn", "x", "--offset", "1"}, {"--before", "-1"}} {
		var out, errb bytes.Buffer
		if code := runArchive(args, &out, &errb); code != 2 || out.Len() != 0 {
			t.Fatalf("invalid %v exit %d: %s", args, code, errb.String())
		}
	}
}
