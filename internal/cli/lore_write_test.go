package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/journal"
)

func TestLoreEditPreservesFileModes(t *testing.T) {
	for _, tc := range []struct {
		name, caller string
		mode         os.FileMode
		reject       bool
	}{
		{"CLI success", "CLI", 0o700, false},
		{"registered success", "registered", 0o700, false},
		{"CLI rejected", "CLI", 0o700, true},
		{"registered rejected", "registered", 0o700, true},
		{"CLI mode ignored by Git", "CLI", 0o600, false},
		{"registered mode ignored by Git", "registered", 0o600, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			const rel = "lore/wire.md"
			const original = "---\ntitle: Wire\napplies-when: reading wire\n---\n\n# Wire\n\nThe first fact.\n"
			const newBody = "# Wire\n\nReplacement fact.\n"
			path := filepath.Join(root, rel)
			writeFile(t, path, original)
			if err := os.Chmod(path, 0o700); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "add", "--", rel)
			gittest.Run(t, root, "commit", "-m", "Seed executable lore")
			start := gittest.HeadSHA(t, root)
			if tc.mode != 0o700 {
				gittest.Run(t, root, "config", "core.filemode", "false")
				if err := os.Chmod(path, tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			if tc.reject {
				rejectParityCommit(t, root, "Edit lore/wire")
			}
			revision := documentRevision([]byte(original))
			if tc.caller == "CLI" {
				var out, stderr bytes.Buffer
				code := runCLIWithReferenceBody(t, []string{"lore", "edit", "wire", "--revision", revision}, newBody, &out, &stderr)
				if tc.reject && (code != 1 || !strings.Contains(stderr.String(), "test commit rejected by hook")) || !tc.reject && code != 0 {
					t.Errorf("edit result: %d %s %s", code, &out, &stderr)
				}
			} else {
				client, generation, message := openRegisteredToolTurn(t, root, "Edit lore/wire with the replacement fact.")
				req := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
					Kind: "lore_edit", ID: "edit", MessageID: message, Target: "lore/wire",
					Arguments: contextRequest(t, referenceWriteRequest{Slug: "wire", Revision: revision, Body: newBody}),
				}}
				var result conversation.ActionResult
				err := client.Call(t.Context(), "action", req, &result)
				if tc.reject && (err == nil || !strings.Contains(err.Error(), "test commit rejected by hook")) ||
					!tc.reject && (err != nil || result.State != "edited") {
					t.Errorf("edit result: %+v %v", result, err)
				}
			}
			want := strings.Replace(original, "The first fact.", "Replacement fact.", 1)
			if tc.reject {
				want = original
				if tip := gittest.Output(t, root, "log", "-1", "--format=%H", "--", rel); tip != start {
					t.Errorf("rejected edit changed lore at %s", tip)
				}
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != want {
				t.Errorf("working reference: %q %v, want %q", body, err, want)
			}
			assertGitFile(t, root, "HEAD:"+rel, want)
			assertGitFile(t, root, ":"+rel, want)
			assertEditorModes(t, root, rel, tc.mode, "100755")
		})
	}
}

func TestUnchangedLoreRequiresCommittedTarget(t *testing.T) {
	const rel = "lore/wire.md"
	const original = "# Wire\n\nFirst fact.\n"
	const draft = "# Wire\n\nLocal fact.\n"
	for _, caller := range []string{"cli", "registered"} {
		for _, kind := range []string{"unstaged", "staged", "assume-unchanged", "skip-worktree", "cached stat"} {
			t.Run(caller+"/"+kind, func(t *testing.T) {
				root := conversationContextFixture(t)
				t.Setenv("MOE_HOME", root)
				gittest.WriteAndCommit(t, root, "other.md", "old", "Seed independent file")
				gittest.WriteAndCommit(t, root, rel, original, "Seed lore")
				loreCommit := gittest.HeadSHA(t, root)
				var client conversation.Client
				var generation, message string
				if caller == "registered" {
					client, generation, message = openRegisteredToolTurn(t, root, "Save lore/wire.")
				}
				writeFile(t, filepath.Join(root, "other.md"), "unrelated draft")
				indexBody := original
				oldTime := time.Unix(1600000000, 0)
				path := filepath.Join(root, rel)
				switch kind {
				case "cached stat":
					gittest.Run(t, root, "config", "core.trustctime", "false")
					if err := os.Chtimes(path, oldTime, oldTime); err != nil {
						t.Fatal(err)
					}
					gittest.Run(t, root, "add", "--", rel)
				case "staged":
					indexBody = "different staged fact\n"
					writeFile(t, filepath.Join(root, rel), indexBody)
					gittest.Run(t, root, "add", "--", rel)
				case "assume-unchanged", "skip-worktree":
					gittest.Run(t, root, "update-index", "--"+kind, "--", rel)
				}
				writeFile(t, path, draft)
				if kind == "cached stat" {
					if err := os.Chtimes(path, oldTime, oldTime); err != nil {
						t.Fatal(err)
					}
					if status := gittest.Output(t, root, "status", "--porcelain", "--", rel); status != "" {
						t.Fatalf("expected Git to trust the cached file stat: %s", status)
					}
				}
				edit := func(id, body, want string) {
					t.Helper()
					revision := documentRevision([]byte(body))
					if caller == "cli" {
						var out, stderr bytes.Buffer
						code := runCLIWithReferenceBody(t, []string{"lore", "edit", "wire", "--revision", revision}, body, &out, &stderr)
						if want == "refused" {
							if code != 1 || !strings.Contains(stderr.String(), "journal: "+rel) {
								t.Fatalf("lore draft: %d %s %s", code, &out, &stderr)
							}
						} else if code != 0 || strings.TrimSpace(out.String()) != "unchanged lore/wire" {
							t.Fatalf("clean lore: %d %s %s", code, &out, &stderr)
						}
						return
					}
					a := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
						Kind: "lore_edit", ID: id, MessageID: message, Target: "lore/wire",
						Arguments: contextRequest(t, referenceWriteRequest{Slug: "wire", Revision: revision, Body: body}),
					}}
					var result conversation.ActionResult
					if err := client.Call(t.Context(), "action", a, &result); err != nil || result.State != want ||
						(want == "refused" && !strings.Contains(result.Detail, "journal: "+rel)) {
						t.Fatalf("registered edit: %+v %v", result, err)
					}
				}
				edit("edit", draft, "refused")
				assertGitFile(t, root, "HEAD:"+rel, original)
				assertGitFile(t, root, ":"+rel, indexBody)
				if b, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(b) != draft {
					t.Fatalf("working draft: %q %v", b, err)
				}
				if kind == "assume-unchanged" || kind == "skip-worktree" {
					gittest.Run(t, root, "update-index", "--no-"+kind, "--", rel)
				}
				gittest.Run(t, root, "restore", "--source=HEAD", "--staged", "--", rel)
				writeFile(t, path, original)
				if caller == "registered" {
					edit("edit", draft, "refused")
				}
				edit("fresh", original, "unchanged")
				if got := gittest.Output(t, root, "log", "-1", "--format=%H", "--", rel); got != loreCommit {
					t.Fatalf("unexpected lore commit %s", got)
				}
				if b, err := os.ReadFile(filepath.Join(root, "other.md")); err != nil || string(b) != "unrelated draft" {
					t.Fatalf("unrelated draft: %q %v", b, err)
				}
			})
		}
	}
}

func TestUnchangedLoreCheckoutEvidence(t *testing.T) {
	const rel = "lore/wire.md"
	const attributesFile = ".gitattributes"
	const originalAttributes = "# Lore uses the default attributes.\n"
	const markdown = "# Wire\n\nOriginal.\n"
	const frontmatter = "---\ntitle: Wire\napplies-when: checking checkout evidence\n---\n\n"
	const original = frontmatter + markdown
	const replaced = frontmatter + "# Wire\n\nReplaced.\n"
	const restoreOriginal = "sed s/Replaced/Original/g"
	const smudgeReplacement = "sed s/Original/Replaced/g"
	for _, tc := range []struct {
		name, attributes, clean, smudge string
		checkout, draft                 string
		localAttributes                 string
	}{
		{
			name: "lossy clean filter", attributes: "filter=normalize",
			clean: restoreOriginal, checkout: original, draft: replaced,
		},
		{
			name: "unstaged attributes", attributes: "filter=normalize",
			clean: restoreOriginal, smudge: smudgeReplacement,
			checkout: original, draft: replaced, localAttributes: "unstaged",
		},
		{
			name: "staged attributes", attributes: "filter=normalize",
			clean: restoreOriginal, smudge: smudgeReplacement,
			checkout: original, draft: replaced, localAttributes: "staged",
		},
		{
			name: "CRLF", attributes: "text eol=crlf",
			checkout: strings.ReplaceAll(original, "\n", "\r\n"),
		},
		{
			name: "round-trip filter", attributes: "filter=normalize",
			clean: "sed s/Checkout/Original/g", smudge: "sed s/Original/Checkout/g",
			checkout: frontmatter + "# Wire\n\nCheckout.\n",
		},
	} {
		for _, caller := range []string{"cli", "registered"} {
			t.Run(caller+"/"+tc.name, func(t *testing.T) {
				root := conversationContextFixture(t)
				t.Setenv("MOE_HOME", root)
				gittest.Run(t, root, "config", "core.autocrlf", "false")
				attributes := rel + " " + tc.attributes + "\n"
				committedAttributes := attributes
				if tc.localAttributes != "" {
					committedAttributes = originalAttributes
				}
				gittest.WriteAndCommit(t, root, attributesFile, committedAttributes, "Set lore attributes")
				if tc.clean != "" {
					gittest.Run(t, root, "config", "filter.normalize.clean", tc.clean)
				}
				if tc.smudge != "" {
					gittest.Run(t, root, "config", "filter.normalize.smudge", tc.smudge)
				}
				var out, stderr bytes.Buffer
				args := []string{"lore", "add", "wire", "--title", "Wire", "--applies-when", "checking checkout evidence"}
				if code := runCLIWithReferenceBody(t, args, "Original.\n", &out, &stderr); code != 0 {
					t.Fatalf("CLI add: %d %s %s", code, &out, &stderr)
				}
				loreCommit := gittest.HeadSHA(t, root)
				path := filepath.Join(root, rel)
				restoreCheckout := func() {
					t.Helper()
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					gittest.Run(t, root, "restore", "--worktree", "--", rel)
				}
				restoreCheckout()
				var client conversation.Client
				var generation, message string
				if caller == "registered" {
					client, generation, message = openRegisteredToolTurn(t, root, "Save the exact lore/wire text.")
				}
				read := func(want string) referenceDocument {
					t.Helper()
					var out, stderr bytes.Buffer
					var doc referenceDocument
					if code := Run([]string{"lore", "read", "wire"}, &out, &stderr); code != 0 {
						t.Fatalf("CLI read: %d %s", code, &stderr)
					}
					if err := json.Unmarshal(out.Bytes(), &doc); err != nil || doc.Body != want {
						t.Fatalf("CLI read body: %q %v, want %q", doc.Body, err, want)
					}
					return doc
				}
				assertUnmodified := func() {
					t.Helper()
					assertGitFile(t, root, "HEAD:"+rel, original)
					assertGitFile(t, root, ":"+rel, original)
					if got := gittest.Output(t, root, "log", "-1", "--format=%H", "--", rel); got != loreCommit {
						t.Errorf("unexpected lore commit %s", got)
					}
				}
				edit := func(id string, doc referenceDocument, want string) {
					t.Helper()
					body := doc.Body[strings.Index(doc.Body, "# Wire"):]
					if caller == "cli" {
						var out, stderr bytes.Buffer
						args := []string{"lore", "edit", "wire", "--revision", doc.Revision}
						code := runCLIWithReferenceBody(t, args, body, &out, &stderr)
						if want == "refused" {
							if code != 1 || !strings.Contains(stderr.String(), "journal: "+rel) {
								t.Errorf("CLI draft: %d %s %s", code, &out, &stderr)
							}
						} else if code != 0 || out.String() != "unchanged lore/wire\n" {
							t.Errorf("CLI unchanged: %d %s %s", code, &out, &stderr)
						}
						return
					}
					action := conversation.ActionRequest{Generation: generation, Action: conversation.Action{
						Kind: "lore_edit", ID: id, MessageID: message, Target: "lore/wire",
						Arguments: contextRequest(t, referenceWriteRequest{Slug: "wire", Revision: doc.Revision, Body: body}),
					}}
					var result conversation.ActionResult
					if err := client.Call(t.Context(), "action", action, &result); err != nil || result.State != want ||
						(want == "refused" && !strings.Contains(result.Detail, "journal: "+rel)) {
						t.Errorf("registered edit: %+v %v, want %s", result, err, want)
					}
					q := conversation.ReadToolRequest{Generation: generation, Name: "project_ship", Arguments: contextRequest(t, projectRequest{"tele"})}
					var route string
					if err := client.Call(t.Context(), "read_tool", q, &route); err != nil || route != "pr" {
						t.Errorf("project ship after lore edit: %q %v", route, err)
					}
				}
				read(tc.checkout)
				if tc.draft != "" {
					indexAttributes := committedAttributes
					if tc.localAttributes != "" {
						writeFile(t, filepath.Join(root, attributesFile), attributes)
						if tc.localAttributes == "staged" {
							gittest.Run(t, root, "add", "--", attributesFile)
							indexAttributes = attributes
						}
					}
					writeFile(t, path, tc.draft)
					if status := gittest.Output(t, root, "status", "--porcelain", "--", rel); status != "" {
						t.Fatalf("expected clean status after filtering the draft: %s", status)
					}
					draft := read(tc.draft)
					edit("draft", draft, "refused")
					read(tc.draft)
					assertUnmodified()
					if tc.localAttributes != "" {
						assertGitFile(t, root, "HEAD:"+attributesFile, committedAttributes)
						assertGitFile(t, root, ":"+attributesFile, indexAttributes)
						if b, err := os.ReadFile(filepath.Join(root, attributesFile)); err != nil || string(b) != attributes {
							t.Fatalf("working attributes: %q %v", b, err)
						}
						gittest.Run(t, root, "restore", "--source=HEAD", "--staged", "--worktree", "--", attributesFile)
					}
					restoreCheckout()
					if caller == "registered" {
						edit("draft", draft, "refused")
					}
				}
				// A checkout Git smudged differs from HEAD's bytes, so the
				// byte-exact journal refuses it as unsettled (condition 5).
				fresh := "unchanged"
				if tc.checkout != original {
					fresh = "refused"
				}
				edit("fresh", read(tc.checkout), fresh)
				read(tc.checkout)
				assertUnmodified()
			})
		}
	}
}

func TestLocalLoreCommitOutcome(t *testing.T) {
	const rel = "lore/wire.md"
	const original = "# Wire\n\nOriginal.\n"
	const replacement = "# Wire\n\nReplacement.\n"
	for _, tc := range []struct {
		outcome, count, diagnostic string
		code                       int
	}{
		{"lost reply", "1", "", 0},
		{"rejected", "0", "test commit rejected by hook", 1},
		{"ambiguous", "2", journal.ErrOutcomeUnknown.Error(), 1},
		// Byte-exact journal paths: conversion is refused (condition 7).
		{"normalized to original", "0", "Git would convert", 1},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			root := conversationContextFixture(t)
			t.Setenv("MOE_HOME", root)
			gittest.WriteAndCommit(t, root, rel, original, "Seed lore")
			gittest.WriteAndCommit(t, root, "other.md", "original", "Seed independent file")
			writeFile(t, filepath.Join(root, "other.md"), "staged")
			gittest.Run(t, root, "add", "other.md")
			writeFile(t, filepath.Join(root, "other.md"), "local")
			switch tc.outcome {
			case "rejected":
				rejectParityCommit(t, root, "Edit lore/wire")
			case "normalized to original":
				// Repository-local attributes leave the unrelated staged file alone.
				info := gittest.Output(t, root, "rev-parse", "--path-format=absolute", "--git-path", "info/attributes")
				writeFile(t, info, rel+" filter=normalize\n")
				gittest.Run(t, root, "config", "filter.normalize.clean", "sed s/Replacement/Original/g")
			default:
				if tc.outcome == "ambiguous" {
					advanceAfterCommit(t, root)
				}
				gittest.LoseCommitAcknowledgment(t, "Edit lore/wire")
			}
			before := gittest.HeadSHA(t, root)
			var out, stderr bytes.Buffer
			code := runCLIWithReferenceBody(t, []string{"lore", "edit", "wire", "--revision", documentRevision([]byte(original))}, replacement, &out, &stderr)
			if code != tc.code || !strings.Contains(stderr.String(), tc.diagnostic) || (code == 0 && strings.TrimSpace(out.String()) != "edited lore/wire") {
				t.Fatalf("CLI edit: %d %s %s", code, &out, &stderr)
			}
			if count := gittest.Output(t, root, "rev-list", "--count", before+"..HEAD"); count != tc.count {
				t.Fatalf("edit added %s commits, want %s", count, tc.count)
			}
			want := replacement
			if tc.count == "0" {
				want = original
			}
			assertGitFile(t, root, "HEAD:"+rel, want)
			if tc.outcome == "ambiguous" {
				// Outcome unknown: the checkout is preserved, not published.
				want = original
			}
			assertGitFile(t, root, ":"+rel, want)
			assertGitFile(t, root, "HEAD:other.md", "original")
			assertGitFile(t, root, ":other.md", "staged")
			for path, content := range map[string]string{rel: want, "other.md": "local"} {
				if b, err := os.ReadFile(filepath.Join(root, path)); err != nil || string(b) != content {
					t.Fatalf("working %s: %q %v, want %q", path, b, err, content)
				}
			}
		})
	}
}
