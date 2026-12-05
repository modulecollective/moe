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

// The CI repair allowance is fixed: the hub offers no setting for it and
// the route is gone.
func TestProjectHubHasNoCIRepairLimit(t *testing.T) {
	s := gitPanelServer(t)
	if body := getBody(t, s, "/projects/alpha"); strings.Contains(body, "ci-repair-limit") || strings.Contains(body, "CI repairs per PR") {
		t.Fatal("the hub still offers a CI repair limit")
	}
	if res := postForm(t, s, "/projects/alpha/ci-repair-limit", "limit=4"); res.Code == http.StatusSeeOther {
		t.Fatalf("the CI repair limit route still accepts a post: %d", res.Code)
	}
}
