package serve

import (
	"errors"
	"strings"
	"testing"
)

// followupsServer wires a read-only run at alpha/src whose RunFollowups
// callback returns the given ideas.
func followupsServer(t *testing.T, ideas []RunFollowup, err error) *server {
	t.Helper()
	root := t.TempDir()
	seedRun(t, root, "alpha", "src", "sdlc")
	return newTestServer(t, Options{
		Addr: "127.0.0.1:0", Root: root, MoeBin: "/bin/echo",
		RunFollowups: func(string, string) ([]RunFollowup, error) {
			return ideas, err
		},
	})
}

// TestRunPageListsFollowups: the ideas a run opened, each linked to its
// idea run with that run's current status badged ("did it land, and
// where is it now"). An idea no longer on disk is named, unlinked.
func TestRunPageListsFollowups(t *testing.T) {
	s := followupsServer(t, []RunFollowup{
		{Ref: "alpha/landed", Title: "Count expired records", URL: "/run/alpha/landed", Status: "closed"},
		{Ref: "beta/cross", Title: "Cross-project work", URL: "/run/beta/cross", Status: "in_progress"},
		{Ref: "alpha/vanished", Title: "alpha/vanished"},
	}, nil)
	body := getRunPage(t, s, "/run/alpha/src")

	for _, want := range []string{
		`<h2>Followups</h2>`,
		`href="/run/alpha/landed">alpha/landed</a>`,
		`<span>Count expired records</span>`,
		`<span class="status-label">Closed</span>`,
		`href="/run/beta/cross">beta/cross</a>`,
		`>alpha/vanished</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("run page missing %q\n%s", want, body)
		}
	}
	if strings.Contains(body, `href="/run/alpha/vanished"`) {
		t.Errorf("a missing idea must not link:\n%s", body)
	}
	for _, gone := range []string{"<h2>Lore</h2>", "<h2>Twin notes</h2>", "Harvested"} {
		if strings.Contains(body, gone) {
			t.Errorf("run page still renders %q\n%s", gone, body)
		}
	}
}

// TestRunPageFollowupsDegradeNotFail: no callback wired, a lookup that
// errors, and a run that opened nothing all leave the section off —
// the canvas links and meta line are still worth serving.
func TestRunPageFollowupsDegradeNotFail(t *testing.T) {
	for name, s := range map[string]*server{
		"no callback": func() *server {
			root := t.TempDir()
			seedRun(t, root, "alpha", "src", "sdlc")
			return newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, MoeBin: "/bin/echo"})
		}(),
		"lookup errors": followupsServer(t, nil, errors.New("index unreadable")),
		"none opened":   followupsServer(t, nil, nil),
	} {
		body := getRunPage(t, s, "/run/alpha/src")
		if strings.Contains(body, "<h2>Followups</h2>") {
			t.Errorf("%s: page should carry no Followups section\n%s", name, body)
		}
	}
}
