package chore

import (
	"bytes"
	"slices"
	"testing"
	"time"
)

// Every shipped template is a valid definition, and its chore.json is
// already in the writer's layout, so installing one through the form
// commits the template's own bytes.
func TestShippedTemplatesAreValidDefinitions(t *testing.T) {
	names := TemplateNames()
	for _, want := range []string{SeedDigitalTwin, "outside-activity"} {
		if !slices.Contains(names, want) {
			t.Fatalf("TemplateNames() = %v, missing %s", names, want)
		}
	}
	for _, name := range names {
		d, err := DefaultDefinition("p", name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s, ok := TemplateSpec(name)
		if !ok || s.Prompt != d.Prompt || s.Prompt == "" {
			t.Fatalf("%s: TemplateSpec = (%+v, %v)", name, s, ok)
		}
		if err := s.Check("p", name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, ok := TemplateSpec("no-such"); ok {
		t.Fatal("unknown template reported shipped")
	}
	if _, ok := TemplateSpec("../templates/outside-activity"); ok {
		t.Fatal("a path was accepted as a template name")
	}
}

func TestOutsideActivityTemplateIsAWeeklyCadence(t *testing.T) {
	d, err := DefaultDefinition("p", "outside-activity")
	if err != nil {
		t.Fatal(err)
	}
	week := 7 * 24 * time.Hour
	if d.Cadence != week || d.Cooldown != week || d.ReviewOnly() || d.Trigger != "" || d.Workflow != DefaultWorkflow {
		t.Fatalf("definition %+v", d)
	}
	s, _ := TemplateSpec("outside-activity")
	want, err := templates.ReadFile("templates/outside-activity/chore.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := encodeSpec(s.normalized())
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("writer layout %q, template %q (%v)", got, want, err)
	}
}
