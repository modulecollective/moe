package serve

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

// Reopen fails closed: with no ReopenRun wired, or on a workflow that did
// not declare reopen, a closed run keeps its disabled Close and the route
// refuses without calling anything.
func TestReopenFailsClosedWithoutTheCapability(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	seedRun(t, root, "alpha", "old", "pulse")
	setStatus(t, root, "alpha", "fix-it", run.StatusClosed)
	setStatus(t, root, "alpha", "old", run.StatusClosed)
	called := false
	reopen := func(string, string, string) (*run.Metadata, error) { called = true; return nil, errors.New("no") }
	for name, opts := range map[string]Options{
		"no callback": {Addr: "127.0.0.1:0", Root: root},
		"undeclared":  {Addr: "127.0.0.1:0", Root: root, ReopenRun: reopen, WorkflowUI: func(string) (WorkflowUI, bool) { return WorkflowUI{Close: true}, true }},
	} {
		s := newTestServer(t, opts)
		if ids := slotIDs(t, getBody(t, s, "/run/alpha/fix-it")); slices.Contains(ids, "reopen") || !slices.Contains(ids, "close") {
			t.Errorf("%s: slots %v, want a disabled close and no reopen", name, ids)
		}
		for _, slug := range []string{"fix-it", "old"} {
			if rr := postForm(t, s, "/run/alpha/"+slug+"/reopen", "successors=x"); rr.Code != http.StatusConflict {
				t.Errorf("%s %s: POST = %d, want 409", name, slug, rr.Code)
			}
		}
	}
	if called {
		t.Fatal("a refused reopen reached the callback")
	}
}

// The route passes the form's revision through and maps the callback's
// answer: the successor's page on success, 409 for a stale form or a
// refusal, 404 for a missing run, 500 for anything else.
func TestReopenRouteMapsTheCallback(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	setStatus(t, root, "alpha", "fix-it", run.StatusMerged)
	var gotRevision string
	var answer error
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		ReopenRun: func(p, slug, revision string) (*run.Metadata, error) {
			gotRevision = revision
			if answer != nil {
				return nil, answer
			}
			return &run.Metadata{Project: p, ID: slug + "-2026-12-16"}, nil
		}})
	for _, tc := range []struct {
		answer error
		code   int
		has    string
	}{
		{nil, http.StatusSeeOther, ""},
		{refusal.Mark(runopen.ErrReopenStale), http.StatusConflict, "Reload"},
		{refusal.Mark(errors.New(`workspace "dev" is claimed by run alpha/other`)), http.StatusConflict, "alpha/other"},
		{refusal.Mark(fmt.Errorf("alpha/fix-it: %w", run.ErrRunNotFound)), http.StatusNotFound, "no such run"},
		{errors.New("disk on fire"), http.StatusInternalServerError, "disk on fire"},
	} {
		answer = tc.answer
		rr := postForm(t, s, "/run/alpha/fix-it/reopen", url.Values{"successors": {"abc"}}.Encode())
		if rr.Code != tc.code || !strings.Contains(rr.Body.String(), tc.has) {
			t.Errorf("answer %v: %d %q, want %d with %q", tc.answer, rr.Code, rr.Body.String(), tc.code, tc.has)
		}
		if tc.answer == nil && rr.Header().Get("Location") != "/run/alpha/fix-it-2026-12-16" {
			t.Errorf("success redirects to %q", rr.Header().Get("Location"))
		}
		if gotRevision != "abc" {
			t.Errorf("revision passed = %q", gotRevision)
		}
	}
}
