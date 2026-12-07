package dash

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/run"
)

func activeRun(project, id string) *run.Metadata {
	return &run.Metadata{ID: id, Project: project, Workflow: "sdlc", Status: run.StatusInProgress}
}

func assertOrder(t *testing.T, active []Row, want ...string) {
	t.Helper()
	var got []string
	for _, r := range active {
		got = append(got, r.Project+"/"+r.Run)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("active order = %v, want %v", got, want)
	}
}

// rowsByKey runs BuildRows and returns the rows keyed by
// "<project>/<run>" so a test can assert one run's bucket and note
// without depending on section order.
// next and sessionDocs are keyed by bare slug for callsite brevity and
// re-qualified to "<project>/<slug>" here to match BuildRows' keys.
func rowsByKey(t *testing.T, runs []*run.Metadata, next map[string]NextDecision, sessionDocs map[string][]string) map[string]Row {
	t.Helper()
	qNext := make(map[string]NextDecision, len(next))
	qSession := make(map[string][]string, len(sessionDocs))
	for _, md := range runs {
		key := md.Project + "/" + md.ID
		if dec, ok := next[md.ID]; ok {
			qNext[key] = dec
		}
		if docs, ok := sessionDocs[md.ID]; ok {
			qSession[key] = docs
		}
	}
	rows, err := BuildRows(Inputs{
		Now:              time.Now().UTC(),
		Runs:             runs,
		Index:            &run.JournalIndex{},
		NextByRun:        qNext,
		SessionDocsByRun: qSession,
	})
	if err != nil {
		t.Fatalf("BuildRows: %v", err)
	}
	m := make(map[string]Row, len(rows))
	for _, r := range rows {
		m[r.Project+"/"+r.Run] = r
	}
	return m
}

// TestPerpetualDoneRendersRepeatableStageNotCloseNag exercises the
// generic perpetual-done branch: a non-chat perpetual workflow whose
// stages are all walked renders its repeatable stage (`wf:stage`), not
// the `· close?` nag. No such workflow ships today (chat, the one
// perpetual workflow, is caught by the earlier chat-specific branch),
// so the input is synthetic — the branch stays for any future
// multi-stage perpetual workflow.
func TestPerpetualDoneRendersRepeatableStageNotCloseNag(t *testing.T) {
	md := &run.Metadata{ID: "big-goal", Project: "moe", Workflow: "planner", Status: run.StatusInProgress}
	r := rowsByKey(t, []*run.Metadata{md},
		map[string]NextDecision{"big-goal": {Stage: "reconcile", Done: true, Perpetual: true}},
		nil)["moe/big-goal"]
	if r.Bucket != BucketBacklog {
		t.Fatalf("bucket=%v want an open row (Backlog: nothing owns it)", r.Bucket)
	}
	if r.Note != "planner:reconcile" {
		t.Fatalf("note=%q want %q", r.Note, "planner:reconcile")
	}
	if strings.Contains(r.Note, "done") || strings.Contains(r.Note, "close?") {
		t.Fatalf("perpetual done note must not nag to close: %q", r.Note)
	}
	if r.Stage != "reconcile" {
		t.Fatalf("stage=%q want reconcile", r.Stage)
	}
}

// TestCrossProjectSameSlugRowsDontBleed: two in-progress runs sharing a
// slug in different projects must each render their own next-stage note,
// live marker, and age — the qualified "<project>/<slug>" keying is what
// keeps one row from painting the other's state. A bare-slug key would
// collapse the NextByRun / SessionDocsByRun / LastActivity lookups.
func TestCrossProjectSameSlugRowsDontBleed(t *testing.T) {
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	runs := []*run.Metadata{
		{ID: "shared", Project: "alpha", Workflow: "sdlc", Status: run.StatusInProgress},
		{ID: "shared", Project: "beta", Workflow: "sdlc", Status: run.StatusInProgress},
	}
	idx := &run.JournalIndex{LastActivity: map[string]time.Time{
		"alpha/shared": base,
		"beta/shared":  base.Add(-72 * time.Hour),
	}}
	rows, err := BuildRows(Inputs{
		Now:   base,
		Runs:  runs,
		Index: idx,
		NextByRun: map[string]NextDecision{
			"alpha/shared": {Stage: "code"},
			"beta/shared":  {Stage: "design"},
		},
		SessionDocsByRun: map[string][]string{
			"alpha/shared": {"code"}, // alpha has a live session; beta does not.
		},
	})
	if err != nil {
		t.Fatalf("BuildRows: %v", err)
	}
	byKey := make(map[string]Row, len(rows))
	for _, r := range rows {
		byKey[r.Project+"/"+r.Run] = r
	}
	if got := byKey["alpha/shared"].Note; got != "sdlc:code [running]" {
		t.Errorf("alpha/shared note = %q, want %q", got, "sdlc:code [running]")
	}
	if got := byKey["beta/shared"].Note; got != "sdlc:design" {
		t.Errorf("beta/shared note = %q, want %q (must not borrow alpha's stage or marker)", got, "sdlc:design")
	}
	if !byKey["alpha/shared"].When.Equal(base) || !byKey["beta/shared"].When.Equal(base.Add(-72*time.Hour)) {
		t.Errorf("ages crossed: alpha=%v beta=%v", byKey["alpha/shared"].When, byKey["beta/shared"].When)
	}
}

// TestMergedSDLCRendersReopenHint: a merged sdlc run whose reopen chain
// is unextended advertises `· reopen?`. The merged row is where the
// operator looks for "how do I keep going", and the gesture they used to
// reach for (re-typing the stage verb) is now a refusal — so this is the
// row that has to name the real door.
func TestMergedSDLCRendersReopenHint(t *testing.T) {
	md := &run.Metadata{ID: "shipped", Project: "moe", Workflow: "sdlc", Status: run.StatusMerged}
	r := rowsByKey(t, []*run.Metadata{md}, nil, nil)["moe/shipped"]
	if r.Bucket != BucketCompletedRuns {
		t.Fatalf("bucket=%v want COMPLETED", r.Bucket)
	}
	if r.Note != "sdlc:merged · reopen?" {
		t.Fatalf("note=%q want %q", r.Note, "sdlc:merged · reopen?")
	}
}

// TestMergedSDLCSuppressesReopenHintOnceReopened: same gate the closed
// rows use — a run that already has a reopen descendant isn't the one to
// reopen again, so the hint drops.
func TestMergedSDLCSuppressesReopenHintOnceReopened(t *testing.T) {
	md := &run.Metadata{ID: "shipped", Project: "moe", Workflow: "sdlc", Status: run.StatusMerged}
	rows, err := BuildRows(Inputs{
		Now:   time.Now().UTC(),
		Runs:  []*run.Metadata{md},
		Index: &run.JournalIndex{ReopenedFrom: map[string]string{"moe/shipped-2026-07-25": "shipped"}},
	})
	if err != nil {
		t.Fatalf("BuildRows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows=%d want 1", len(rows))
	}
	if rows[0].Note != "sdlc:merged" {
		t.Fatalf("note=%q want %q", rows[0].Note, "sdlc:merged")
	}
}

// TestMergedNonSDLCHasNoReopenHint: reopen is an sdlc verb, so marking a
// merged run of another workflow would advertise an action the operator
// can't take.
func TestMergedNonSDLCHasNoReopenHint(t *testing.T) {
	md := &run.Metadata{ID: "groom", Project: "moe", Workflow: "chat", Status: run.StatusMerged}
	r := rowsByKey(t, []*run.Metadata{md}, nil, nil)["moe/groom"]
	if r.Note != "chat:retired · history" {
		t.Fatalf("note=%q want %q", r.Note, "chat:retired · history")
	}
}

func chainHead(project, id string) *run.Metadata {
	return &run.Metadata{ID: id, Project: project, Workflow: ChainWorkflow, Status: run.StatusInProgress}
}

// TestServeCluster pins the one line the CLI banner and the web header
// both carry. The compressions matter: "next 15m" not "next sweep in
// 15m", "unarmed" without the parenthetical restating it, and no
// failing token at all on a healthy board.
func TestServeCluster(t *testing.T) {
	for _, tc := range []struct {
		name    string
		armed   bool
		up      string
		host    string
		next    string
		failing int
		want    string
	}{
		{name: "armed", armed: true, up: "4m", next: "15m", want: "serve armed · up 4m · next 15m"},
		{name: "armed, no tick scheduled", armed: true, up: "4m", want: "serve armed · up 4m"},
		{name: "unarmed", up: "2h 5m", want: "serve unarmed · up 2h 5m"},
		{
			name: "one failing", armed: true, up: "4m", next: "15m", failing: 1,
			want: "serve armed · up 4m · next 15m · 1 failing",
		},
		{
			name: "unarmed with failures", up: "4m", failing: 3,
			want: "serve unarmed · up 4m · 3 failing",
		},
		// The host rides after uptime, armed only: an unarmed serve runs
		// no jobs and picks no host.
		{name: "rex", armed: true, up: "4m", host: "rex", next: "15m", want: "serve armed · up 4m · rex · next 15m"},
		{name: "local", armed: true, up: "4m", host: "local pty", next: "15m", want: "serve armed · up 4m · local pty · next 15m"},
		{
			name: "rex unusable", armed: true, up: "4m", host: "rex unusable", next: "15m", failing: 1,
			want: "serve armed · up 4m · rex unusable · next 15m · 1 failing",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ServeCluster(tc.armed, tc.up, tc.host, tc.next, tc.failing); got != tc.want {
				t.Errorf("ServeCluster = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestPushItem pins the origin item both dashes append to the cluster.
//
// The precedence is the whole design: the live ahead-count outranks
// anything the record says, because a serve that pushed at 10:00 and has
// been refused since 10:05 has a true "pushed 5m ago" and three commits
// nobody can see. And the failure only shows while commits are actually
// waiting — once the queue is empty the outage is history.
func TestPushItem(t *testing.T) {
	now := time.Now()
	failing := now.Add(-12 * time.Minute)

	for _, tc := range []struct {
		name         string
		serve        bool
		ahead        int
		failingSince time.Time
		want         string
	}{
		{
			name: "waiting and refused", serve: true, ahead: 3,
			failingSince: failing,
			want:         "push failing 12m · 3 unpushed",
		},
		{name: "waiting, drain healthy", serve: true, ahead: 3, want: "3 unpushed"},
		{name: "recovered queue, historical failure", serve: true, failingSince: failing, want: ""},
		// A live serve that has pushed nothing yet says nothing. An
		// ahead-count of zero reads the same on a caught-up box and on one
		// with no origin at all, so a standing "in sync" would be
		// permanently false on a local-only bureaucracy.
		{name: "nothing to push, none landed yet", serve: true, want: ""},
		// No serve vouching, nothing waiting: the banner is what it always
		// was. The floor this whole change is measured against.
		{name: "no serve, nothing waiting", want: ""},
		// A dead or absent serve still can't hide commits. Its recorded
		// fields are ignored — "pushed 2m ago" from a process that has
		// since crashed is the one reading that sends the operator away
		// happy while the journal sits on the box.
		{
			name: "no serve, commits waiting", ahead: 3,
			failingSince: failing,
			want:         "3 unpushed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PushItem(now, tc.serve, tc.ahead, tc.failingSince)
			if got != tc.want {
				t.Errorf("PushItem = %q, want %q", got, tc.want)
			}
		})
	}
}

// The two input hints read as action hints beside `· close?`: `· ask?`
// for a question needing the operator, `· input` for prose already given
// and not yet picked up. A run can wear both.
func TestBuildRowsMarksInputHints(t *testing.T) {
	md := &run.Metadata{ID: "fix-it", Project: "alpha", Status: run.StatusInProgress, Workflow: "sdlc"}
	base := func(in Inputs) Inputs {
		in.Runs = []*run.Metadata{md}
		in.Index = &run.JournalIndex{}
		in.NextByRun = map[string]NextDecision{"alpha/fix-it": {Stage: "code"}}
		return in
	}

	rows, err := BuildRows(base(Inputs{AwaitingAnswer: map[string]bool{"alpha/fix-it": true}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || !strings.Contains(rows[0].Note, "· ask?") {
		t.Fatalf("note = %+v, want the ask hint", rows)
	}

	rows, err = BuildRows(base(Inputs{PendingInput: map[string]bool{"alpha/fix-it": true}}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rows[0].Note, "· input") {
		t.Fatalf("note = %q, want the pending hint", rows[0].Note)
	}
	if strings.Contains(rows[0].Note, "ask?") {
		t.Fatalf("note = %q, want no ask hint with nothing open", rows[0].Note)
	}

	rows, err = BuildRows(base(Inputs{}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rows[0].Note, "input") || strings.Contains(rows[0].Note, "ask?") {
		t.Fatalf("note = %q, want no hints on an untouched run", rows[0].Note)
	}
}

// A run waiting for input leads ACTIVE however long it has sat: it is
// parked on the operator, so recency would sink it. The rest of ACTIVE
// keeps newest-first, and so does BACKLOG.
func TestBuildRowsSortsWaitingRowsFirstInActive(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	var runs []*run.Metadata
	next := map[string]NextDecision{}
	for _, id := range []string{"parked", "newer", "newest", "parked-too"} {
		runs = append(runs, &run.Metadata{ID: id, Project: "alpha", Status: run.StatusInProgress, Workflow: "sdlc"})
		next["alpha/"+id] = NextDecision{Stage: "build"}
	}
	for _, id := range []string{"brief-old", "brief-new"} {
		runs = append(runs, &run.Metadata{ID: id, Project: "alpha", Status: run.StatusInProgress, Workflow: "sdlc"})
		next["alpha/"+id] = NextDecision{Stage: "design"}
	}
	in := Inputs{
		Runs: runs,
		Index: &run.JournalIndex{LastActivity: map[string]time.Time{
			"alpha/parked":     day(1),
			"alpha/parked-too": day(2),
			"alpha/newer":      day(3),
			"alpha/newest":     day(4),
			"alpha/brief-old":  day(1),
			"alpha/brief-new":  day(4),
		}},
		NextByRun:      next,
		Owned:          map[string]bool{"alpha/newer": true, "alpha/newest": true},
		AwaitingAnswer: map[string]bool{"alpha/parked": true, "alpha/parked-too": true},
	}
	ids := func(b Bucket) []string {
		var out []string
		for _, r := range rowsInBucket(t, in, b) {
			out = append(out, r.Run)
		}
		return out
	}
	if got, want := ids(BucketActiveRuns), []string{"parked-too", "parked", "newest", "newer"}; !slices.Equal(got, want) {
		t.Errorf("active order = %v, want %v", got, want)
	}
	if got, want := ids(BucketBacklog), []string{"brief-new", "brief-old"}; !slices.Equal(got, want) {
		t.Errorf("backlog order = %v, want %v", got, want)
	}
}

// A run whose last machine turn was unfinished carries `· unfinished`
// on its ACTIVE row. No question mark: the mark is state rather than a question — but
// a row that dropped a turn and a row the loop never reached are
// otherwise identical, which is the archaeology the tombstone exists to
// spare.
func TestBuildRowsMarksAReapedRun(t *testing.T) {
	md := &run.Metadata{ID: "fix-it", Project: "alpha", Status: run.StatusInProgress, Workflow: "sdlc"}
	in := Inputs{
		Runs:      []*run.Metadata{md},
		Index:     &run.JournalIndex{},
		NextByRun: map[string]NextDecision{"alpha/fix-it": {Stage: "design"}},
	}

	rows, err := BuildRows(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || strings.Contains(rows[0].Note, "· unfinished") || strings.Contains(rows[0].Note, "· died") {
		t.Fatalf("note = %+v, want no unfinished marker on an untouched run", rows)
	}

	md.Reaped = &run.ReapNote{Doc: "design", At: "2026-08-23T23:14:14Z", Tip: "81c2d5a71"}
	rows, err = BuildRows(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rows[0].Note, "· unfinished") || strings.Contains(rows[0].Note, "· died") {
		t.Fatalf("note = %q, want only the unfinished marker", rows[0].Note)
	}
}

func TestRetiredProjectChatsStayReadableWithoutResumeHints(t *testing.T) {
	for _, status := range []string{run.StatusInProgress, run.StatusClosed} {
		md := &run.Metadata{ID: "ponder", Project: "moe", Workflow: ChatWorkflow, Status: status}
		row := rowsByKey(t, []*run.Metadata{md}, nil, nil)["moe/ponder"]
		if row.Bucket != BucketCompletedRuns || row.Note != "chat:retired · history" || row.Stage != "" {
			t.Fatalf("retired row: %+v", row)
		}
	}
}
