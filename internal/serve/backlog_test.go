package serve

import (
	"slices"
	"strings"
	"testing"
)

// A committed Backlog post returns to the element it changed, which
// docket.js focuses: the moved run, the heading under its new name or
// parent, the parent of a removed subgroup, and the Docket an admission
// joined.
func TestBacklogLandingFollowsTheChange(t *testing.T) {
	for _, c := range []struct {
		op   BacklogOp
		want string
	}{
		{BacklogOp{Action: "move-run", Ref: "moe/a"}, "blr-moe/a"},
		{BacklogOp{Action: "return", Ref: "moe/b"}, "blr-moe/b"},
		{BacklogOp{Action: "new-group", Name: "Soon"}, headingID("Soon", "")},
		{BacklogOp{Action: "new-subgroup", Group: "Soon", Name: "Web"}, headingID("Soon", "Web")},
		{BacklogOp{Action: "edit-heading", Group: "Soon", Name: "Later"}, headingID("Later", "")},
		{BacklogOp{Action: "edit-heading", Group: "Soon", Subgroup: "Web", Name: "Mobile"}, headingID("Soon", "Mobile")},
		{BacklogOp{Action: "move-heading", Group: "Soon"}, headingID("Soon", "")},
		{BacklogOp{Action: "move-heading", Group: "Soon", Subgroup: "Web", ToGroup: "Later"}, headingID("Later", "Web")},
		{BacklogOp{Action: "move-heading", Group: "Soon", Subgroup: "Web"}, headingID("Soon", "Web")},
		{BacklogOp{Action: "remove-heading", Group: "Soon", Subgroup: "Web"}, headingID("Soon", "")},
		{BacklogOp{Action: "remove-heading", Group: "Soon"}, "backlog"},
		{BacklogOp{Action: "docket-group", Group: "Soon"}, "docket"},
	} {
		if got := backlogLanding(c.op); got != c.want {
			t.Errorf("%+v lands on %q, want %q", c.op, got, c.want)
		}
	}
	if headingID("a", "b") == headingID("a b", "") || !strings.HasPrefix(headingID("Ünïcode name", ""), "blh-") {
		t.Error("heading ids collide or lose their prefix")
	}
}

// Rows in a list body (Ungrouped once there are headings, a group, a
// subgroup) reserve the actions column as rows directly under a
// section do, so every Board row's status column lines up when wide.
func TestGroupedBacklogRowsLineUp(t *testing.T) {
	reserve := func(name, sel string) string {
		for _, r := range cssScopes(t, name)["(min-width: 48rem)"] {
			if slices.Contains(r.Selectors, sel) {
				return cssDecls(r.Body)["margin-right"]
			}
		}
		return ""
	}
	top := reserve("style.css", "section > .rows > .row > .row-meta")
	grouped := reserve("board.css", ".bl-body > .rows > .row > .row-meta")
	if top == "" || grouped != top {
		t.Fatalf("grouped rows reserve %q, rows under a section %q", grouped, top)
	}
}
