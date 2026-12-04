package serve

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
)

// TestProjectShipRouteSetsAndRendersTheSwitch: the hub's second switch
// writes the same field every unflagged ship reads.
func TestProjectShipRouteSetsAndRendersTheSwitch(t *testing.T) {
	s := gitPanelServer(t)
	if rec := postForm(t, s, "/projects/alpha/ship", "ship=merge"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /projects/alpha/ship = %d, want 303: %s", rec.Code, rec.Body.String())
	}
	if got := project.ReadShip(s.opts.Root, "alpha"); got != project.ShipMerge {
		t.Fatalf("ReadShip after the click = %q, want merge", got)
	}
	body := getBody(t, s, "/projects/alpha")
	if !strings.Contains(body, `aria-pressed="true" title="Finished runs merge straight`) {
		t.Errorf("hub should render merge as the current, inert choice:\n%s", body)
	}
	if !strings.Contains(body, `value="pr"`) {
		t.Errorf("hub missing the pr submit:\n%s", body)
	}
	// And back to pr, which is stored as absent rather than as a word.
	if rec := postForm(t, s, "/projects/alpha/ship", "ship=pr"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST ship=pr = %d, want 303: %s", rec.Code, rec.Body.String())
	}
	if got := project.ReadShip(s.opts.Root, "alpha"); got != project.ShipPR {
		t.Errorf("ReadShip after pr = %q, want pr", got)
	}
}

// TestProjectShipRouteRejectsAnUnknownRoute: an unrecognised route 400s
// rather than normalizing — the write path is the only thing keeping
// project.json's ship field to two spellings.
func TestProjectShipRouteRejectsAnUnknownRoute(t *testing.T) {
	s := gitPanelServer(t)
	for _, form := range []string{"ship=", "ship=ff", "ship=PR", "ship=rebase"} {
		if rec := postForm(t, s, "/projects/alpha/ship", form); rec.Code != http.StatusBadRequest {
			t.Errorf("POST /projects/alpha/ship %q = %d, want 400", form, rec.Code)
		}
	}
	if got := project.ReadShip(s.opts.Root, "alpha"); got != project.ShipPR {
		t.Errorf("a rejected route must not have been written: %q", got)
	}
}

// TestProjectShipRouteWritesConfig: setting a route writes config and
// spawns nothing — it is a preference the pulse reads later, so it
// answers like the mode switch beside it.
func TestProjectShipRouteWritesConfig(t *testing.T) {
	gittest.SetupEnv(t)
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed")
	gittest.Run(t, root, "add", "-A")
	gittest.Commit(t, root, "seed projects")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	if rec := postForm(t, s, "/projects/alpha/ship", "ship=merge"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST ship = %d, want 303: %s", rec.Code, rec.Body.String())
	}
	if got := project.ReadShip(root, "alpha"); got != project.ShipMerge {
		t.Errorf("ReadShip = %q, want merge", got)
	}
}

func TestProjectSettingsHubRedirects(t *testing.T) {
	s := gitPanelServer(t)
	const hub = "/projects/alpha"
	if body := getBody(t, s, hub); strings.Contains(body, `name="from" value="projects"`) {
		t.Fatalf("hub renders an index return marker:\n%s", body)
	}
	for _, setting := range []struct{ field, on, off string }{
		{"ship", "merge", "pr"},
	} {
		t.Run(setting.field, func(t *testing.T) {
			path := hub + "/" + setting.field
			form := url.Values{setting.field: {setting.on}}
			if rec := postForm(t, s, path, form.Encode()); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != hub {
				t.Fatalf("hub POST: status=%d location=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body)
			}

			form.Set(setting.field, setting.off)
			form.Set("from", "https://example.test/")
			if rec := postForm(t, s, path, form.Encode()); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != hub {
				t.Fatalf("unknown marker: status=%d location=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body)
			}

			form.Set("from", "projects ")
			head := gittest.HeadSHA(t, s.opts.Root)
			if rec := postForm(t, s, path+"?from=projects", form.Encode()); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != hub {
				t.Fatalf("query and inexact form marker: status=%d location=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body)
			}
			form.Set(setting.field, "invalid")
			form.Set("from", "projects")
			if rec := postForm(t, s, path, form.Encode()); rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
				t.Fatalf("invalid setting: status=%d location=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body)
			}
			if got := gittest.HeadSHA(t, s.opts.Root); got != head {
				t.Fatalf("repeat and invalid submission moved HEAD from %s to %s", head, got)
			}
		})
	}
}

func TestProjectHubCIRepairLimit(t *testing.T) {
	s := gitPanelServer(t)
	const hub = "/projects/alpha"
	const path = hub + "/ci-repair-limit"
	form := url.Values{}
	getForm := func(want string) string {
		t.Helper()
		body := htmlSection(t, getBody(t, s, hub), `id="project-ci-repair-limit"`, "</form>")
		if !strings.Contains(body, `value="`+want+`" required`) {
			t.Fatalf("GET %s: missing limit %s in %s", hub, want, body)
		}
		_, revision, _ := strings.Cut(body, `name="revision" value="`)
		revision, _, _ = strings.Cut(revision, `"`)
		if revision == "" {
			t.Fatalf("GET %s: no setting revision", hub)
		}
		return revision
	}
	post := func(code int) {
		t.Helper()
		res := postForm(t, s, path, form.Encode())
		if res.Code != code {
			t.Fatalf("POST %s %v: status %d, want %d: %s", path, form, res.Code, code, res.Body)
		}
		if code == http.StatusSeeOther && res.Header().Get("Location") != hub {
			t.Fatalf("POST redirect %q", res.Header().Get("Location"))
		}
		t.Logf("POST %s returned %d", path, res.Code)
	}
	first := getForm("3")
	form.Set("revision", first)
	form.Set("limit", "1.5")
	post(http.StatusBadRequest)
	form.Set("limit", "0")
	post(http.StatusSeeOther)
	second := getForm("0")
	post(http.StatusSeeOther) // repeated request is idempotent
	form.Set("limit", "6")
	post(http.StatusConflict)
	form.Set("revision", second)
	form.Set("reset", "1")
	post(http.StatusSeeOther)
	if got := getForm("3"); got != first {
		t.Fatalf("reset revision %q, want absent-field revision %q", got, first)
	}
}
