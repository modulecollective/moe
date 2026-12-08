package cli

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// Mirror image of TestWorkflowNoArgsPrintsUsage — commandGroup is the
// dispatch shape extracted from workflowDef, so the dispatcher contract is
// pinned the same way.

func TestCommandGroupNoArgsPrintsUsage(t *testing.T) {
	g := newCommandGroup("g", "test group")
	g.Register(&command{Name: "alpha", Summary: "A", Run: nopRun})
	g.Register(&command{Name: "beta", Summary: "B", Run: nopRun})

	var out, errb bytes.Buffer
	code := g.Command().Run(nil, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	got := out.String()
	if !strings.Contains(got, "usage: moe g <subcommand>") {
		t.Fatalf("missing usage header: %q", got)
	}
	for _, want := range []string{"alpha", "beta", "A", "B"} {
		if !strings.Contains(got, want) {
			t.Fatalf("usage missing %q: %q", want, got)
		}
	}
	if errb.Len() != 0 {
		t.Fatalf("stderr should be empty, got %q", errb.String())
	}
}

func TestCommandGroupHelpFlags(t *testing.T) {
	g := newCommandGroup("g", "test group")
	g.Register(&command{Name: "alpha", Summary: "A", Run: nopRun})

	for _, arg := range []string{"-h", "--help", "help"} {
		var out, errb bytes.Buffer
		code := g.Command().Run([]string{arg}, &out, &errb)
		if code != 0 {
			t.Fatalf("%s: exit=%d stderr=%q", arg, code, errb.String())
		}
		if !strings.Contains(out.String(), "usage: moe g <subcommand>") {
			t.Fatalf("%s: expected usage in stdout, got %q", arg, out.String())
		}
	}
}

func TestCommandGroupUnknownSubcommand(t *testing.T) {
	g := newCommandGroup("g", "test group")
	g.Register(&command{Name: "alpha", Summary: "A", Run: nopRun})

	var out, errb bytes.Buffer
	code := g.Command().Run([]string{"bogus"}, &out, &errb)
	if code == 0 {
		t.Fatal("expected non-zero exit on unknown subcommand")
	}
	if !strings.Contains(errb.String(), `unknown g subcommand "bogus"`) {
		t.Fatalf("stderr=%q", errb.String())
	}
}

func TestCommandGroupRoutesArgsToSubcommand(t *testing.T) {
	g := newCommandGroup("g", "test group")
	var gotArgs []string
	g.Register(&command{
		Name:    "alpha",
		Summary: "A",
		Run: func(args []string, stdout, stderr io.Writer) int {
			gotArgs = append([]string(nil), args...)
			return 7
		},
	})

	var out, errb bytes.Buffer
	code := g.Command().Run([]string{"alpha", "p", "r", "--flag"}, &out, &errb)
	if code != 7 {
		t.Fatalf("exit=%d want=7 stderr=%q", code, errb.String())
	}
	want := []string{"p", "r", "--flag"}
	if len(gotArgs) != len(want) {
		t.Fatalf("args=%v want=%v", gotArgs, want)
	}
	for i := range want {
		if gotArgs[i] != want[i] {
			t.Fatalf("args[%d]=%q want %q", i, gotArgs[i], want[i])
		}
	}
}

func TestCommandGroupRegisterPanicsOnDuplicate(t *testing.T) {
	g := newCommandGroup("g", "test group")
	g.Register(&command{Name: "alpha", Summary: "A", Run: nopRun})
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on duplicate subcommand registration")
		}
	}()
	g.Register(&command{Name: "alpha", Summary: "A2", Run: nopRun})
}

// Hidden subcommands stay reachable by exact name but drop out of the
// usage listing. Mirrors the same rule on command at the top level.
func TestCommandGroupHidesHiddenFromUsage(t *testing.T) {
	g := newCommandGroup("g", "test group")
	g.Register(&command{Name: "alpha", Summary: "A", Run: nopRun})
	g.Register(&command{Name: "secret", Summary: "S", Run: nopRun, Hidden: true})

	var out, errb bytes.Buffer
	code := g.Command().Run(nil, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "alpha") {
		t.Fatalf("usage missing alpha: %q", out.String())
	}
	if strings.Contains(out.String(), "secret") {
		t.Fatalf("hidden subcommand leaked into usage: %q", out.String())
	}
	// Hidden subcommand still dispatches by exact name.
	var got bytes.Buffer
	if code := g.Command().Run([]string{"secret"}, &got, &errb); code != 0 {
		t.Fatalf("hidden secret should still dispatch; got exit=%d stderr=%q", code, errb.String())
	}
}

// The top-level one-liner is generated from the dispatch table —
// prefix + registered names, registration order, hidden excluded. This
// is the contract that keeps `moe help` from drifting when verbs are
// added to a group.
func TestCommandGroupComposedSummary(t *testing.T) {
	g := newCommandGroup("g", "test group")
	g.Register(&command{Name: "gamma", Summary: "C", Run: nopRun})
	g.Register(&command{Name: "alpha", Summary: "A", Run: nopRun})
	g.Register(&command{Name: "secret", Summary: "S", Run: nopRun, Hidden: true})
	g.Register(&command{Name: "beta", Summary: "B", Run: nopRun})

	got := g.Command().Summary
	want := "test group: gamma, alpha, beta"
	if got != want {
		t.Fatalf("composed summary = %q, want %q", got, want)
	}
}

// printUsage lists subcommands in registration order, matching the
// composed summary — not alphabetically.
func TestCommandGroupUsagePreservesRegistrationOrder(t *testing.T) {
	g := newCommandGroup("g", "test group")
	g.Register(&command{Name: "gamma", Summary: "C", Run: nopRun})
	g.Register(&command{Name: "alpha", Summary: "A", Run: nopRun})

	var out, errb bytes.Buffer
	if code := g.Command().Run(nil, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	got := out.String()
	if gi, ai := strings.Index(got, "gamma"), strings.Index(got, "alpha"); gi < 0 || ai < 0 || gi > ai {
		t.Fatalf("expected gamma before alpha in usage: %q", got)
	}
}

// A Register after registerGroup would dispatch fine but never show up
// in the composed `moe help` one-liner — exactly the drift this
// machinery exists to prevent — so it panics.
func TestCommandGroupRegisterAfterRegisterGroupPanics(t *testing.T) {
	g := newCommandGroup("__testseal", "test group")
	g.Register(&command{Name: "alpha", Summary: "A", Run: nopRun})
	registerGroup(g)
	defer delete(groups, "__testseal")
	defer delete(commands, "__testseal")
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on Register after registerGroup")
		}
	}()
	g.Register(&command{Name: "late", Summary: "L", Run: nopRun})
}

func TestCommandGroupLookup(t *testing.T) {
	g := newCommandGroup("g", "test group")
	alpha := &command{Name: "alpha", Summary: "A", Run: nopRun}
	g.Register(alpha)

	if got := g.Lookup("alpha"); got != alpha {
		t.Fatalf("Lookup(alpha) = %v, want %p", got, alpha)
	}
	if got := g.Lookup("missing"); got != nil {
		t.Fatalf("Lookup(missing) = %v, want nil", got)
	}
}
