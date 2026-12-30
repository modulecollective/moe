package chore

import (
	"embed"
	"fmt"
	"sort"
	"strings"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/trailers"
)

const SeedDigitalTwin = "seed-digital-twin"
const OutsideActivity = "outside-activity"

// NewTemplate validates an explicitly selected starting point.
func NewTemplate(name string) (Spec, error) {
	s, ok := TemplateSpec(name)
	if !ok {
		return Spec{}, invalid("unknown chore template %q", name)
	}
	if s.When != "" || s.OnceIfMissing != "" {
		return Spec{}, invalid("chore template %q is installed by review", name)
	}
	return s, nil
}

//go:embed templates/*/*
var templates embed.FS

// TemplateNames lists the shipped templates, sorted.
func TemplateNames() []string {
	entries, err := templates.ReadDir("templates")
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

// TemplateSpec is the shipped template of that name as a definition the
// operator could have typed, for a new-chore form to start from.
func TemplateSpec(name string) (Spec, bool) {
	if !namePattern.MatchString(name) {
		return Spec{}, false
	}
	s, err := loadSpec("", name, func(file string) ([]byte, error) {
		return templates.ReadFile("templates/" + name + "/" + file)
	})
	return s, err == nil
}

// DefaultDefinition describes a shipped template before it is installed.
// An executable definition is always loaded from the project.
func DefaultDefinition(projectID, name string) (Definition, error) {
	spec, err := loadSpec(projectID, name, func(file string) ([]byte, error) {
		return templates.ReadFile("templates/" + name + "/" + file)
	})
	if err != nil {
		return Definition{}, err
	}
	d, err := spec.parse(projectID, name)
	if err != nil {
		return d, err
	}
	return d, validate(d)
}

// DefaultUnused requires both paths to be absent now and throughout
// reachable history. A deleted definition is an operator decision.
func DefaultUnused(root, projectID, name string) (bool, error) {
	dir := Dir(projectID, name)
	paths := []string{dir + "/chore.json", dir + "/prompt.md"}
	for _, path := range paths {
		_, exists, err := journal.Read(root, path)
		if err != nil || exists {
			return false, err
		}
	}
	out, err := git.Output(root, "log", "-1", "--full-history", "--format=%H", "HEAD", "--", paths[0], paths[1])
	return out == "", err
}

// InstallDefaultLocked copies a shipped template into a fresh project slot.
// The caller holds the writer lock and has verified absence of its target
// and availability of admission.
func InstallDefaultLocked(root string, d Definition, consent string) error {
	unused, err := DefaultUnused(root, d.Project, d.Name)
	if err != nil || !unused {
		return err
	}
	files := make(map[string][]byte, 2)
	for _, file := range []string{"chore.json", "prompt.md"} {
		body, err := templates.ReadFile("templates/" + d.Name + "/" + file)
		if err != nil {
			return err
		}
		files[Dir(d.Project, d.Name)+"/"+file] = body
	}
	tr := trailers.Block{Project: d.Project, Consent: consent}
	_, err = journal.Commit(root, journal.Change{Message: "Add chore " + d.Key() + "\n\n" + tr.String(), Files: files})
	return err
}

// CheckHistory refuses an absence claim across a shallow boundary.
func CheckHistory(root string) error {
	out, err := git.Output(root, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) != "false" {
		return fmt.Errorf("cannot verify one-time admission in shallow journal history")
	}
	return nil
}
