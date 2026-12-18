package serve

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// A committed Backlog post returns to the element it changed, which
// docket.js focuses: the moved run, the group under its new name, and the
// Docket an admission joined.
func TestBacklogLandingFollowsTheChange(t *testing.T) {
	for _, c := range []struct {
		op   BacklogOp
		want string
	}{
		{BacklogOp{Action: "move-run", Ref: "moe/a"}, "blr-moe/a"},
		{BacklogOp{Action: "return", Ref: "moe/b"}, "blr-moe/b"},
		{BacklogOp{Action: "new-group", Name: "Soon"}, headingID("Soon")},
		{BacklogOp{Action: "edit-heading", Group: "Soon", Name: "Later"}, headingID("Later")},
		{BacklogOp{Action: "move-heading", Group: "Soon", Before: "Later"}, headingID("Soon")},
		{BacklogOp{Action: "remove-heading", Group: "Soon"}, "backlog"},
		{BacklogOp{Action: "docket-group", Group: "Soon"}, "docket"},
	} {
		if got := backlogLanding(c.op); got != c.want {
			t.Errorf("%+v lands on %q, want %q", c.op, got, c.want)
		}
	}
	if headingID("a") == headingID("a b") || !strings.HasPrefix(headingID("Ünïcode name"), "blh-") {
		t.Error("group ids collide or lose their prefix")
	}
}

// Every subgroup request an older page can send is refused before the
// writer sees it: never applied to the parent group.
func TestBacklogRefusesSubgroupRequests(t *testing.T) {
	var reached []BacklogOp
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), EditBacklog: func(op BacklogOp) error {
		reached = append(reached, op)
		return nil
	}})
	post := func(form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/backlog", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	for _, form := range []url.Values{
		{"action": {"new-subgroup"}, "group": {"G"}, "name": {"S"}},
		{"action": {"edit-heading"}, "group": {"G"}, "subgroup": {"S"}, "name": {"T"}},
		{"action": {"remove-heading"}, "group": {"G"}, "subgroup": {"S"}},
		{"action": {"move-heading"}, "group": {"G"}, "subgroup": {"S"}, "to_group": {"H"}},
		{"action": {"move-heading"}, "group": {"G"}, "to_group": {"H"}},
		{"action": {"move-run"}, "ref": {"moe/a"}, "to_group": {"G"}, "to_subgroup": {"S"}},
		{"action": {"move-run"}, "ref": {"moe/a"}, "dest": {"g=G&s=S&b="}},
		{"action": {"docket-group"}, "group": {"G"}, "subgroup": {"S"}},
		{"action": {"return"}, "ref": {"moe/a"}, "to_group": {"G"}, "to_subgroup": {"S"}},
	} {
		rec := post(form)
		want := "/?backlog=nested#backlog"
		if form.Get("action") == "docket-group" {
			want = "/?docket=nested#docket"
		}
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != want {
			t.Errorf("%v: %d %s", form, rec.Code, rec.Header().Get("Location"))
		}
	}
	if len(reached) != 0 {
		t.Fatalf("subgroup requests reached the writer: %+v", reached)
	}
	// The flat forms still go through.
	for _, form := range []url.Values{
		{"action": {"move-run"}, "ref": {"moe/a"}, "dest": {"g=G&b="}},
		{"action": {"move-heading"}, "group": {"G"}, "before": {"H"}},
	} {
		if rec := post(form); rec.Code != http.StatusSeeOther || strings.Contains(rec.Header().Get("Location"), "nested") {
			t.Errorf("%v: %d %s", form, rec.Code, rec.Header().Get("Location"))
		}
	}
	if len(reached) != 2 || reached[0].ToGroup != "G" || reached[1].Before != "H" {
		t.Fatalf("flat requests reached the writer as %+v", reached)
	}
}
