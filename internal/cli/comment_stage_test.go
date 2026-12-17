package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
)

// replyingClaude dumps each turn's system prompt and, when the prompt
// carries a comment, answers it in the reply file the prompt names.
const replyingClaude = `#!/bin/sh
prompt=
next=0
for a in "$@"; do
  if [ "$next" = "1" ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
# The turn's opening message rides as the last argument.
for last in "$@"; do :; done
printf '%s\nOPENING: %s\n--END-PROMPT--\n' "$prompt" "$last" >> "$MOE_TEST_PROMPT_DUMP"
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
if [ -n "$canvas" ]; then printf 'a turn happened\n' >> "$canvas"; fi
replies=$(printf '%s' "$prompt" | awk '/feedback\/replies\.md$/ {gsub(/^ +| +$/, ""); print; exit}')
if [ -n "$replies" ]; then
  mkdir -p "$(dirname "$replies")"
  printf -- '- [ ] %s1%s — Hourly matches the upstream TTL.\n' '` + "`" + `' '` + "`" + `' >> "$replies"
fi
exit 0
`

// seedCommentRun opens an sdlc run whose design canvas has a passage, and
// holds one comment on it.
func seedCommentRun(t *testing.T, root string) {
	t.Helper()
	var out, errb bytes.Buffer
	if code := runNew("sdlc", []string{"--seed", "tele/cache"}, &out, &errb); code != 0 {
		t.Fatalf("runNew exit=%d stderr=%q", code, errb.String())
	}
	canvas := filepath.Join(root, run.ContentPath("tele", "cache", "design"))
	if err := os.MkdirAll(filepath.Dir(canvas), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canvas, []byte("# Design\n\nThe cache expires hourly.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "design passage")
	at, err := input.ParseAt("design:3")
	if err != nil {
		t.Fatal(err)
	}
	at.Locate = func(string) (string, error) { return root, nil }
	if _, err := input.AddWithOrigin(root, "tele", "cache", "Why hourly?", nil, &at); err != nil {
		t.Fatal(err)
	}
}

// A comment held when a stage turn starts is not in that turn's prompt;
// the stage-end check finds it undelivered, releases it and enters the
// stage again, whose prompt carries it as an anchored comment with the
// reply contract; the turn's success stamps it, the agent's reply is
// harvested onto it, and the stage does not enter a third time.
func TestStageReentersForHeldCommentAndHarvestsTheReply(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	stubEditor(t)
	suppressNextStagePrompt(t)
	promptFile := filepath.Join(t.TempDir(), "prompts.txt")
	t.Setenv("MOE_TEST_PROMPT_DUMP", promptFile)
	agenttest.FakeOnPath(t, "claude", replyingClaude)
	seedCommentRun(t, root)

	var out, errb bytes.Buffer
	if code := openSdlcDesign("tele", "cache", true, "", &out, &errb); code != 0 {
		t.Fatalf("design exit=%d stderr=%q", code, errb.String())
	}
	prompts := readPromptDump(t, promptFile)
	if len(prompts) != 2 {
		t.Fatalf("got %d turns, want the turn and one re-entry\nstdout=%s\nstderr=%s", len(prompts), out.String(), errb.String())
	}
	if strings.Contains(prompts[0], "Why hourly?") {
		t.Fatalf("a held comment reached the first turn:\n%s", prompts[0])
	}
	for _, want := range []string{
		"- #1 design `documents/design/content.md` L3 at blob ",
		"  > The cache expires hourly.",
		"  Why hourly?",
		"feedback/replies.md",
		"OPENING: This design turn was entered again because operator input arrived",
	} {
		if !strings.Contains(prompts[1], want) {
			t.Errorf("re-entry prompt missing %q:\n%s", want, prompts[1])
		}
	}
	if !strings.Contains(out.String()+errb.String(), "entering design again") {
		t.Errorf("no re-entry notice\nstdout=%s\nstderr=%s", out.String(), errb.String())
	}

	f, err := input.Load(root, "tele", "cache")
	if err != nil {
		t.Fatal(err)
	}
	e := f.Notes[0]
	if e.Held || e.DeliveredTo != "design" {
		t.Fatalf("comment = %+v, want released and delivered to design", e)
	}
	if e.Reply != "Hourly matches the upstream TTL." {
		t.Fatalf("reply = %q", e.Reply)
	}
	if !commitExists(t, root, "MoE-Input-Replied: tele/cache#1") {
		t.Fatal("no reply commit")
	}
	marked, err := os.ReadFile(filepath.Join(root, run.RepliesPath("tele", "cache")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(marked), "- [x] `1`") {
		t.Fatalf("reply file not marked harvested:\n%s", marked)
	}
}

// A reply addressed to something that is not a comment fails the turn's
// close loudly and attaches nothing.
func TestHarvestRepliesRefusesUnknownAddress(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	seedCommentRun(t, root)
	if _, err := input.Add(root, "tele", "cache", "a plain note"); err != nil {
		t.Fatal(err)
	}
	md, err := run.Load(root, "tele", "cache")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, run.RepliesPath("tele", "cache"))
	os.MkdirAll(filepath.Dir(path), 0o755)
	for body, want := range map[string]string{
		"- [ ] `2` — replying to a plain note\n": "no such comment",
		"- [ ] `9` — nobody\n":                   "no such comment",
		"- [ ] `x` — not an id\n":                "not a comment's entry id",
	} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		err := harvestReplies(root, md)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", body, err, want)
		}
	}
	f, _ := input.Load(root, "tele", "cache")
	for _, e := range f.Notes {
		if e.Reply != "" {
			t.Fatalf("a refused harvest attached %+v", e)
		}
	}
}

func TestParseReplies(t *testing.T) {
	body := []byte("intro line\n- [x] `1` — done before\n- [ ] `2` — first line\n  continues here\n- [ ] `3` — short\n")
	_, items, err := parseReplies(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].id != 2 || items[0].text != "first line\ncontinues here" || items[1].id != 3 {
		t.Fatalf("items = %+v", items)
	}
}
