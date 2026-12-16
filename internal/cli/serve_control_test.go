package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/serve"
)

func TestServeLiveControlRevision(t *testing.T) {
	for _, status := range []string{run.StatusInProgress, run.StatusPushed} {
		t.Run(status, func(t *testing.T) {
			testServeLiveControlRevision(t, status)
		})
	}
}

func testServeLiveControlRevision(t *testing.T, status string) {
	t.Helper()
	const project, slug = "moe", "held-run"
	const key = project + "/" + slug
	const page = "/run/" + key
	root := seedCloseFixture(t, project, slug, sdlcWorkflow, status)
	path := filepath.Join(root, runcontrol.Path(project, slug))
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	post := func(values url.Values, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, page+"/control", strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("POST %v: %d %s, want %d", values, rec.Code, rec.Body.String(), want)
		}
		return rec
	}
	statusRow := func(path string) json.RawMessage {
		t.Helper()
		var rows map[string]json.RawMessage
		if err := json.Unmarshal([]byte(get(path)), &rows); err != nil || rows[key] == nil {
			t.Fatalf("run status has no %s row: %v, %v", key, rows, err)
		}
		return rows[key]
	}
	resumeFields := regexp.MustCompile(`name="action" value="resume".*?name="id" value="([^"]+)".*?name="revision" value="([^"]+)"`)
	checkHeld := func(revision int) (serve.RunRowStatus, url.Values) {
		t.Helper()
		want := serve.RunRowStatus{Status: status, Summary: "held", ControlRevision: revision}
		raw := statusRow("/run-status")
		var got serve.RunRowStatus
		if err := json.Unmarshal(raw, &got); err != nil || got != want {
			t.Fatalf("row = %s (%v), want %+v", raw, err, want)
		}
		// The live render's #actions region runs up to the input section.
		actions := htmlBetween(get(page+"?live=1"), `id="actions" data-live>`, "<section")
		form := htmlBetween(actions, `data-slot="pause"`, "</form>")
		fields := resumeFields.FindStringSubmatch(form)
		if fields == nil || fields[2] != strconv.Itoa(revision) {
			t.Fatalf("want Resume form with revision %d, got %s", revision, actions)
		}
		t.Logf("%s, live Resume revision %s", raw, fields[2])
		return got, url.Values{"action": {"resume"}, "id": {fields[1]}, "revision": {fields[2]}}
	}
	if raw := statusRow("/run-status"); strings.Contains(string(raw), "control_revision") {
		t.Fatalf("row with no control record includes a revision: %s", raw)
	}
	post(url.Values{"action": {"pause"}, "id": {"pause-one"}}, http.StatusSeeOther)
	older, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	post(url.Values{"action": {"resume"}, "id": {"resume-one"}, "revision": {"1"}}, http.StatusSeeOther)
	post(url.Values{"action": {"pause"}, "id": {"pause-two"}}, http.StatusSeeOther)
	newer, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// Resample two real holds at the same HEAD, as the reader can see a
	// different working control record before its writer moves HEAD.
	head := gittest.HeadSHA(t, root)
	if err := atomicfile.Write(path, older, 0o644); err != nil {
		t.Fatal(err)
	}
	_, staleForm := checkHeld(1)
	if err := atomicfile.Write(path, newer, 0o644); err != nil {
		t.Fatal(err)
	}
	final, freshForm := checkHeld(3)
	if repeated, _ := checkHeld(3); repeated != final {
		t.Fatalf("repeated read changed: %+v -> %+v", final, repeated)
	}
	if filtered := statusRow("/run-status?project=" + project); string(filtered) != string(statusRow("/run-status")) {
		t.Fatalf("project-filtered status changed the row: %s", filtered)
	}
	conflict := post(staleForm, http.StatusConflict)
	if !strings.Contains(conflict.Body.String(), "hold has changed") || gittest.HeadSHA(t, root) != head {
		t.Fatalf("stale Resume changed HEAD or returned the wrong refusal: %s", conflict.Body.String())
	}
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	failed := post(freshForm, http.StatusInternalServerError)
	if !strings.Contains(failed.Body.String(), "commit failed, nothing recorded") {
		t.Fatalf("Resume failed before the commit: %s", failed.Body.String())
	}
	if restored, _ := checkHeld(3); restored != final || gittest.HeadSHA(t, root) != head {
		t.Fatalf("failed Resume changed the row or HEAD: %+v", restored)
	}
	gittest.Run(t, root, "config", "--unset", "core.hooksPath")
	if released := post(freshForm, http.StatusSeeOther); released.Header().Get("Location") != page+"#run-status" {
		t.Fatalf("fresh Resume redirected to %q", released.Header().Get("Location"))
	}
	record, err := runcontrol.Load(root, project, slug)
	if err != nil || record.Held() || record.Revision != 4 {
		t.Fatalf("fresh Resume left %+v, %v", record, err)
	}
	t.Logf("fixed HEAD %.9s; stale Resume returned 409; failed commit returned 500 and restored revision 3; retry returned 303 and released at revision 4", head)
}
