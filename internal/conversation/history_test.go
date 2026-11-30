package conversation

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func complete(t *testing.T, store *Store, request, text, reply string, at time.Time) Turn {
	t.Helper()
	turn, err := store.Accept(request, text, at)
	if err != nil {
		t.Fatal(err)
	}
	turn.Events = append(turn.Events, event(t, turn, Assistant, Message{ID: "reply-" + request, Text: reply}))
	turn.Events = append(turn.Events, event(t, turn, Terminal, TurnStatus{State: "completed"}))
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	return turn
}

func TestOriginalHistorySearchUsesIDsDatesTextAndStablePaging(t *testing.T) {
	store := fixture(t)
	first := complete(t, store, "one", "original compatibility\ncontract λ", "reply", instant)
	second := complete(t, store, "two", "another compatibility contract", "reply", instant.Add(2*time.Second))
	page, err := store.Search(SearchRequest{Limit: 1, Text: "compatibility contract"})
	if err != nil || len(page.Hits) != 1 || page.Hits[0].Reference.ID != second.Reference.ID || page.Before != second.Reference.Sequence {
		t.Fatalf("newest: %+v %v", page, err)
	}
	page, err = store.Search(SearchRequest{Limit: 1, Text: "compatibility contract", Before: page.Before})
	if err != nil || len(page.Hits) != 1 || page.Hits[0].Reference.ID != first.Reference.ID || page.Before != 0 {
		t.Fatalf("wrapped original/paging: %+v %v", page, err)
	}
	page, err = store.Search(SearchRequest{Limit: 20, Day: "2026-11-29", Text: "compatibility"})
	if err != nil || len(page.Hits) != 1 || page.Hits[0].Reference.ID != first.Reference.ID {
		t.Fatalf("UTC date lookup: %+v %v", page, err)
	}
	var original OperatorMessage
	if err := json.Unmarshal(first.Events[0].Payload, &original); err != nil {
		t.Fatal(err)
	}
	page, err = store.Search(SearchRequest{Limit: 20, MessageID: original.MessageID})
	if err != nil || len(page.Hits) != 1 || page.Hits[0].Sequence != 1 {
		t.Fatalf("message reference: %+v %v", page, err)
	}
	// Matching text is not an identity claim.
	complete(t, store, "three", "not-an-id", "reply", instant)
	page, err = store.Search(SearchRequest{Limit: 20, MessageID: "not-an-id"})
	if err != nil || len(page.Hits) != 0 {
		t.Fatalf("prose treated as an ID: %+v %v", page, err)
	}
	if _, err := store.Search(SearchRequest{Limit: 20, Day: "../escape"}); err == nil {
		t.Fatal("invalid date accepted")
	}
}

func TestBootstrapKeepsRecentOriginalsAndFindsOlderExchangeAfterReplacement(t *testing.T) {
	store := fixture(t)
	old := complete(t, store, "old", "OLD_TOKEN_λ", "original old response", instant)
	for i := range 22 {
		complete(t, store, fmt.Sprintf("request-%d", i), fmt.Sprintf("original request %d", i), fmt.Sprintf("original reply %d", i), instant)
	}
	current, err := store.Accept("current", "Refer to OLD_TOKEN_λ", instant)
	if err != nil {
		t.Fatal(err)
	}
	bootstrap, err := store.Bootstrap(current.Reference.ID)
	if err != nil || bootstrap.Turns != 20 || len(bootstrap.History) > 64<<10 || len(bootstrap.References) != 20 {
		t.Fatalf("bootstrap budget: %d %d %v", bootstrap.Turns, len(bootstrap.History), err)
	}
	if strings.Contains(bootstrap.History, "OLD_TOKEN") || !strings.Contains(bootstrap.History, "original reply 21") || strings.Contains(bootstrap.History, "original reply 0\"") {
		t.Fatal("bootstrap selected wrong recent turns")
	}
	if bootstrap.Current.Text != "Refer to OLD_TOKEN_λ" {
		t.Fatal("current request clipped")
	}
	page, err := store.Search(SearchRequest{Limit: 20, Text: "OLD_TOKEN_λ", Before: current.Reference.Sequence})
	if err != nil || len(page.Hits) != 1 || page.Hits[0].Reference.ID != old.Reference.ID {
		t.Fatalf("older original recovery: %+v %v", page, err)
	}
	recovered, err := store.Read(page.Hits[0].Reference.ID)
	if err != nil || !sameJSON(old, recovered) {
		t.Fatal("older exchange became a summary")
	}
}

func TestBootstrapOversizedPayloadHasExplicitExcerptAndReadReference(t *testing.T) {
	store := fixture(t)
	old := complete(t, store, "old", "full user message", strings.Repeat("λ", 100000), instant)
	current, err := store.Accept("current", strings.Repeat("x", 64<<10), instant)
	if err != nil {
		t.Fatal(err)
	}
	bootstrap, err := store.Bootstrap(current.Reference.ID)
	if err != nil || len(bootstrap.History) > 64<<10 || !utf8.ValidString(bootstrap.History) {
		t.Fatalf("history budget/encoding: %v", err)
	}
	if !strings.Contains(bootstrap.History, "EXCERPT original turn "+old.Reference.ID+" event 2") || len(bootstrap.Current.Text) != 64<<10 {
		t.Fatal("invisible clipping or missing original reference")
	}
	if !strings.Contains(bootstrap.History, "full user message") {
		t.Fatal("short original message unnecessarily discarded")
	}
}
