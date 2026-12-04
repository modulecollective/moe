package cli

import (
	"bytes"
	"encoding/base64"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/runsock"
)

// rexRecord is one decoded OSC 7501 record.
type rexRecord struct{ ID, State, App, Title, Message string }

// rexRecords decodes every OSC 7501 record in out, in order, and fails on
// any byte outside one: the owner writes nothing else to the capture.
func rexRecords(t *testing.T, out string) []rexRecord {
	t.Helper()
	var recs []rexRecord
	for out != "" {
		body, ok := strings.CutPrefix(out, "\x1b]7501;")
		if !ok {
			t.Fatalf("bytes outside a record: %q", out)
		}
		body, rest, ok := strings.Cut(body, "\x1b\\")
		if !ok {
			t.Fatalf("unterminated record: %q", out)
		}
		out = rest
		var r rexRecord
		for field := range strings.SplitSeq(body, ":") {
			k, v, _ := strings.Cut(field, "=")
			decode := func() string {
				b, err := base64.StdEncoding.DecodeString(v)
				if err != nil {
					t.Fatalf("%s: %v", field, err)
				}
				return string(b)
			}
			switch k {
			case "id":
				r.ID = v
			case "state":
				r.State = v
			case "app":
				r.App = v
			case "title":
				r.Title = decode()
			case "msg":
				r.Message = decode()
			}
		}
		recs = append(recs, r)
	}
	return recs
}

// captureRexStatus points owners' Rex reports at a buffer, with the
// destination predicate answering enabled.
func captureRexStatus(t *testing.T, enabled bool) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevEnabled := rexStatusOut, rexStatusEnabled
	rexStatusOut = &buf
	rexStatusEnabled = func(w io.Writer) bool { return w == &buf && enabled }
	t.Cleanup(func() { rexStatusOut, rexStatusEnabled = prevOut, prevEnabled })
	return &buf
}

// An execution owner reports its own run to the Rex pane it runs in: one
// record per change of what the owner published, under an ID naming the
// run, and a clear when it lets go.
func TestOwnerReportsRunStatusToRex(t *testing.T) {
	root, md := controlFixture(t)
	buf := captureRexStatus(t, true)
	rel, err := ownRun(root, "moe", "change-auth", true)
	if err != nil {
		t.Fatal(err)
	}
	publishRun(root, "moe", "change-auth", func(st *runsock.Status) {
		st.Phase, st.Stage, st.Agent = runsock.PhaseRunning, "build", "claude"
	})
	before := buf.Len()
	publishRun(root, "moe", "change-auth", func(st *runsock.Status) { st.Activity = time.Now() })
	if buf.Len() != before {
		t.Fatalf("an activity tick wrote %q", buf.String()[before:])
	}
	publishPhase(root, md, runsock.PhaseDeciding, "", "the operator's answer at the terminal: ship it?")
	publishPhase(root, md, runsock.PhaseQuotaWait, "build", "claude resets 14:00")
	publishPhase(root, md, runsock.PhaseQuotaWait, "build", "claude resets 14:00") // unchanged: nothing
	if c := controlCheckpoint(root, md, "push", io.Discard); c != 0 {
		t.Fatal(c)
	}
	if err := rel(); err != nil {
		t.Fatal(err)
	}

	const id = "moe/run/moe/change-auth"
	want := []rexRecord{
		{id, "working", "moe", "moe/change-auth", "admission"},
		{id, "working", "moe", "moe/change-auth sdlc:build", "agent running · claude"},
		{id, "blocked", "moe", "moe/change-auth sdlc:build", "the operator's answer at the terminal: ship it?"},
		{id, "idle", "moe", "moe/change-auth sdlc:build", "quota wait — claude resets 14:00"},
		{id, "working", "moe", "moe/change-auth sdlc:build", "shipping · claude"},
		{ID: id, State: "clear"},
	}
	got := rexRecords(t, buf.String())
	if len(got) != len(want) {
		t.Fatalf("records = %+v\nwant %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("record %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// A destination that is not a Rex pane hears nothing, from the whole
// owner lifecycle.
func TestOwnerOutsideRexWritesNothing(t *testing.T) {
	root, md := controlFixture(t)
	buf := captureRexStatus(t, false)
	rel, err := ownRun(root, "moe", "change-auth", true)
	if err != nil {
		t.Fatal(err)
	}
	publishPhase(root, md, runsock.PhaseRunning, "build", "")
	publishPhase(root, md, runsock.PhaseDeciding, "", "why")
	if err := rel(); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Fatalf("wrote %q outside Rex", buf.String())
	}
}

// The production predicate refuses a non-terminal writer: the default
// wiring cannot emit into a pipe or a capture.
func TestRexStatusDefaultPredicateRefusesCapture(t *testing.T) {
	t.Setenv("REX_SESSION", "s")
	t.Setenv("REX_BLOCK", "b")
	var buf bytes.Buffer
	if rexStatusEnabled(&buf) {
		t.Fatal("a buffer passed the Rex destination predicate")
	}
}

// A failed write is dropped, never fails the owner, and the next change
// is written in full.
func TestRunStatusReporterRetriesAfterFailedWrite(t *testing.T) {
	w := &flakyWriter{fail: true}
	report := runStatusReporter(w)
	st := runsock.Status{Identity: runsock.Identity{Project: "p", Run: "r"}, Phase: runsock.PhaseRunning}
	report(st, false)
	w.fail = false
	report(st, false)
	report(st, true)
	got := rexRecords(t, w.buf.String())
	if len(got) != 2 || got[0].State != "working" || got[1].State != "clear" {
		t.Fatalf("records = %+v", got)
	}
}

type flakyWriter struct {
	fail bool
	buf  bytes.Buffer
}

func (w *flakyWriter) Write(p []byte) (int, error) {
	if w.fail {
		return 0, io.ErrClosedPipe
	}
	return w.buf.Write(p)
}
