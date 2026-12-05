// Package stylesheet loads CSS-like model policy for workflow stages and
// shared conversation. The bureaucracy root supplies shared rules and a
// project's optional stylesheet adds its own rules after them.
//
// The grammar is a deliberate subset of CSS — `selector { prop: val; }`
// rules plus `/* ... */` comments — parsed by this hand-rolled stdlib
// parser rather than a dependency, same spirit as internal/md. The file
// is syntactically valid CSS (so the `.css` extension buys editor
// highlighting), but the semantics are moe's own and diverge in two
// knowing ways:
//
//   - Selectors are reinterpreted. Two axes only — workflow and stage.
//     A bare identifier (`sdlc`) is a workflow; a leading-dot identifier
//     (`.review`) is a stage in any workflow; `sdlc.review` is exactly
//     one workflow stage; `*` is every turn. (In real CSS `sdlc.review`
//     means element-with-class; here it means workflow-dot-stage.)
//
//   - Specificity is flatter. `*`=0, `sdlc`=1, `.review`=1,
//     `sdlc.review`=2. Highest specificity wins per property; equal
//     specificity is broken by source order (CSS's own tie-break).
//     Real CSS ranks a class above a type selector; here `sdlc` and
//     `.review` tie. Properties cascade independently — the winning
//     model choices and the winning `agent` need not share a rule.
//
// Values are bare tokens: a `model-<agent>` value is handed verbatim to
// that vendor CLI's `--model`, an `agent` is resolved through the agent
// registry.
// Validate (run at the load site) checks the sheet's own vocabulary
// against the live registries — selectors name workflows/stages or an
// explicit non-workflow turn, property names are ones moe reads, and `agent` values name
// registered backends — so a typo refuses the turn at load rather than
// matching nothing forever. Model values are the one exception: moe
// keeps no model catalog, so a bad model id floats through to fail
// loudly at turn start as the vendor CLI's own error, which is the
// truthful failure mode.
package stylesheet

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"
)

// FileName is the fixed name for both active stylesheets.
const FileName = "model-stylesheet.css"

// Sheet is a parsed stylesheet: an ordered list of rules. The zero value
// (and a nil *Sheet) is a valid empty sheet whose lookups return
// "" for everything — the no-rules default.
type Sheet struct {
	rules []rule
}

// rule is one `selector { decls }` block. Declarations stay in source
// order so validation also sees values shadowed by later declarations.
type rule struct {
	sel   selector
	decls []declaration
	line  int
}

type declaration struct {
	prop  string
	value string
	line  int
}

// selector is a parsed selector reduced to its two axes plus a
// specificity rank. An empty workflow (or stage) means that axis is
// unconstrained: `*` leaves both empty, `.review` leaves workflow empty,
// `sdlc` leaves stage empty.
type selector struct {
	workflow string
	stage    string
	spec     int
}

// matches reports whether sel applies to a (workflow, stage) turn. An
// unconstrained axis (empty string) matches anything.
func (sel selector) matches(workflow, stage string) bool {
	if sel.workflow != "" && sel.workflow != workflow {
		return false
	}
	if sel.stage != "" && sel.stage != stage {
		return false
	}
	return true
}

// Load reads and validates the root stylesheet followed by the optional
// stylesheet at projectDir, a path relative to root. An empty projectDir
// selects root policy alone. Missing files contribute no rules.
func Load(root, projectDir string, vocab Vocab) (*Sheet, error) {
	s, err := loadFile(filepath.Join(root, FileName), vocab, false)
	if err != nil || projectDir == "" {
		return s, err
	}
	projectSheet, err := loadFile(filepath.Join(root, projectDir, FileName), vocab, true)
	if err != nil {
		return nil, err
	}
	s.rules = append(s.rules, projectSheet.rules...)
	return s, nil
}

func loadFile(path string, vocab Vocab, projectFile bool) (*Sheet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &Sheet{}, nil
		}
		return nil, fmt.Errorf("stylesheet: read %s: %w", path, err)
	}
	s, err := Parse(data)
	if err == nil {
		err = s.validate(vocab, projectFile)
	}
	if err != nil {
		return nil, fmt.Errorf("stylesheet %s: %w", path, err)
	}
	return s, nil
}

// Agent returns the backend that applies to a (workflow, stage) turn.
// Empty means no rule set it — the caller keeps the agent ladder's next
// rung.
func (s *Sheet) Agent(workflow, stage string) string {
	return s.property(workflow, stage, "agent")
}

// ModelForAgent returns the backend-specific model for a turn. This
// property cascades independently of agent; it never selects a backend.
// Empty means no model was set for this agent.
func (s *Sheet) ModelForAgent(workflow, stage, agent string) string {
	return s.property(workflow, stage, "model-"+agent)
}

// property returns the winning value for one property across all
// matching rules. Higher specificity takes precedence, then later
// declarations in source order.
func (s *Sheet) property(workflow, stage, prop string) string {
	if s == nil {
		return ""
	}
	bestSpec := -1
	val := ""
	for _, r := range s.rules {
		if r.sel.spec < bestSpec || !r.sel.matches(workflow, stage) {
			continue
		}
		for _, decl := range r.decls {
			if decl.prop == prop {
				bestSpec = r.sel.spec
				val = decl.value
			}
		}
	}
	return val
}

// Vocab is the set of names Validate checks a sheet against: every
// registered workflow mapped to its stage names, and every registered
// agent backend, plus exact non-workflow turn selectors. The cli package
// owns the registries and builds this;
// keeping it a plain struct passed in leaves internal/stylesheet
// dependency-free.
type Vocab struct {
	Workflows map[string][]string // workflow name → its stage names
	Agents    []string            // registered backend names
	// Turns names exact non-workflow selectors, without registering runnable
	// workflows or accepting their bare namespace as a workflow selector.
	Turns []string
	// Retired maps a workflow to its retired stage names and each one's
	// replacement. A selector naming a retired stage refuses with the
	// replacement named, rather than the generic unknown-stage error —
	// and never silently selects the replacement, because the retired
	// stages' policies may have differed.
	Retired map[string]map[string]string
}

// Validate checks every rule against the known vocabulary v and returns
// the first violation, or nil if the whole sheet is legible. It is
// strict by design: a selector naming an unregistered workflow or stage,
// a property moe never reads, or an `agent` value with no registered
// backend each refuse loudly at load rather than matching nothing
// forever. Model values are not checked — moe keeps no model catalog.
// Errors carry the offending rule's 1-based line number and the set of
// known names, mirroring the LookupWorkflow / agent.Get error style.
//
// The whole file is validated, not just the rules matching the current
// turn: a rule that never applies is precisely the silent-typo case this
// guards against.
func (s *Sheet) Validate(v Vocab) error {
	return s.validate(v, false)
}

func (s *Sheet) validate(v Vocab, projectFile bool) error {
	if s == nil {
		return nil
	}
	properties := []string{"agent"}
	for _, name := range v.Agents {
		properties = append(properties, "model-"+name)
	}
	sort.Strings(properties)
	for _, r := range s.rules {
		if err := r.validate(v, properties, projectFile); err != nil {
			return err
		}
	}
	return nil
}

// validate checks one rule's selector and declarations against v.
func (r rule) validate(v Vocab, properties []string, projectFile bool) error {
	if err := r.sel.validate(v, r.line, projectFile); err != nil {
		return err
	}
	for _, decl := range r.decls {
		if !slices.Contains(properties, decl.prop) {
			return fmt.Errorf("line %d: unknown property %q (known: %s)", decl.line, decl.prop, strings.Join(properties, ", "))
		}
		if decl.prop == "agent" && !slices.Contains(v.Agents, decl.value) {
			return fmt.Errorf("line %d: unknown agent %q (known: %s)", decl.line, decl.value, strings.Join(v.Agents, ", "))
		}
	}
	return nil
}

// validate checks a selector's workflow and stage axes against v. A `*`
// selector (both axes empty) constrains nothing and always passes.
func (sel selector) validate(v Vocab, line int, projectFile bool) error {
	if turn := sel.workflow + "." + sel.stage; slices.Contains(v.Turns, turn) {
		if projectFile {
			return fmt.Errorf("line %d: %s is only allowed in the root %s", line, turn, FileName)
		}
		return nil
	}
	switch {
	case sel.workflow != "" && sel.stage != "": // wf.stage
		stages, ok := v.Workflows[sel.workflow]
		if !ok {
			return fmt.Errorf("line %d: unknown workflow %q (known: %s)", line, sel.workflow, strings.Join(workflowNames(v), ", "))
		}
		if !slices.Contains(stages, sel.stage) {
			if repl, ok := v.Retired[sel.workflow][sel.stage]; ok {
				return fmt.Errorf("line %d: stage %q in workflow %q was retired; use %q instead (rewrite the rule — retired stages' settings are not carried over)", line, sel.stage, sel.workflow, repl)
			}
			return fmt.Errorf("line %d: unknown stage %q in workflow %q (known: %s)", line, sel.stage, sel.workflow, strings.Join(stages, ", "))
		}
	case sel.workflow != "": // bare workflow
		if _, ok := v.Workflows[sel.workflow]; !ok {
			return fmt.Errorf("line %d: unknown workflow %q (known: %s)", line, sel.workflow, strings.Join(workflowNames(v), ", "))
		}
	case sel.stage != "": // bare .stage
		if !stageInAnyWorkflow(v, sel.stage) {
			for wf, retired := range v.Retired {
				if repl, ok := retired[sel.stage]; ok {
					return fmt.Errorf("line %d: stage %q was retired from workflow %q; use %q instead (rewrite the rule — retired stages' settings are not carried over)", line, sel.stage, wf, repl)
				}
			}
			return fmt.Errorf("line %d: unknown stage %q (known: %s)", line, sel.stage, strings.Join(allStages(v), ", "))
		}
	}
	return nil
}

// workflowNames returns v's workflow names, sorted, for error context.
func workflowNames(v Vocab) []string {
	names := make([]string, 0, len(v.Workflows))
	for n := range v.Workflows {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// stageInAnyWorkflow reports whether stage belongs to at least one
// registered workflow — the check for a bare `.stage` selector.
func stageInAnyWorkflow(v Vocab, stage string) bool {
	for _, stages := range v.Workflows {
		if slices.Contains(stages, stage) {
			return true
		}
	}
	return false
}

// allStages returns the sorted, deduplicated stage names across every
// registered workflow, for a bare-stage error's known set.
func allStages(v Vocab) []string {
	seen := map[string]bool{}
	for _, stages := range v.Workflows {
		for _, st := range stages {
			seen[st] = true
		}
	}
	out := make([]string, 0, len(seen))
	for st := range seen {
		out = append(out, st)
	}
	sort.Strings(out)
	return out
}

// Parse parses stylesheet source into a Sheet. Comments are stripped
// first, then the body is read as a sequence of `selector { decls }`
// blocks. Structural errors (unterminated comment or block, malformed
// selector, a declaration missing its colon or value) return an error
// with a 1-based line number. Unknown property names are not parse
// errors — rejecting them is Validate's job, so a sheet can be parsed
// without a vocabulary in hand.
func Parse(src []byte) (*Sheet, error) {
	s, err := stripComments(string(src))
	if err != nil {
		return nil, err
	}
	var rules []rule
	i := 0
	for {
		for i < len(s) && isSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			break
		}
		open := strings.IndexByte(s[i:], '{')
		if open < 0 {
			return nil, fmt.Errorf("line %d: selector %q has no '{'", lineAt(s, i), strings.TrimSpace(s[i:]))
		}
		selText := strings.TrimSpace(s[i : i+open])
		sel, err := parseSelector(selText, lineAt(s, i))
		if err != nil {
			return nil, err
		}
		rest := s[i+open+1:]
		closeRel := strings.IndexByte(rest, '}')
		if closeRel < 0 {
			return nil, fmt.Errorf("line %d: block for %q has no '}'", lineAt(s, i), selText)
		}
		body := rest[:closeRel]
		if strings.IndexByte(body, '{') >= 0 {
			return nil, fmt.Errorf("line %d: block for %q has a stray '{' (missing '}'?)", lineAt(s, i), selText)
		}
		decls, err := parseDecls(body, lineAt(s, i+open+1))
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule{sel: sel, decls: decls, line: lineAt(s, i)})
		i = i + open + 1 + closeRel + 1
	}
	return &Sheet{rules: rules}, nil
}

// parseSelector reduces one selector token to its two axes and
// specificity. Recognised shapes: `*`, `<workflow>`, `.<stage>`,
// `<workflow>.<stage>`.
func parseSelector(text string, line int) (selector, error) {
	if text == "" {
		return selector{}, fmt.Errorf("line %d: empty selector", line)
	}
	if text == "*" {
		return selector{spec: 0}, nil
	}
	if strings.HasPrefix(text, ".") {
		stage := text[1:]
		if !isIdent(stage) {
			return selector{}, fmt.Errorf("line %d: invalid stage selector %q", line, text)
		}
		return selector{stage: stage, spec: 1}, nil
	}
	if wf, stage, ok := strings.Cut(text, "."); ok {
		if !isIdent(wf) || !isIdent(stage) {
			return selector{}, fmt.Errorf("line %d: invalid selector %q", line, text)
		}
		return selector{workflow: wf, stage: stage, spec: 2}, nil
	}
	if !isIdent(text) {
		return selector{}, fmt.Errorf("line %d: invalid workflow selector %q", line, text)
	}
	return selector{workflow: text, spec: 1}, nil
}

// parseDecls parses the `prop: val; prop: val` body of a block. The
// trailing semicolon is optional (CSS allows it either way). An empty
// property or value, or a declaration with no colon, is a parse error.
func parseDecls(body string, line int) ([]declaration, error) {
	var decls []declaration
	for raw := range strings.SplitSeq(body, ";") {
		part := strings.TrimLeftFunc(raw, unicode.IsSpace)
		declLine := line + strings.Count(raw[:len(raw)-len(part)], "\n")
		line += strings.Count(raw, "\n")
		part = strings.TrimRightFunc(part, unicode.IsSpace)
		if part == "" {
			continue
		}
		rawProp, rawVal, ok := strings.Cut(part, ":")
		if !ok {
			return nil, fmt.Errorf("line %d: declaration %q missing ':'", declLine, part)
		}
		prop := strings.TrimSpace(rawProp)
		val := strings.TrimSpace(rawVal)
		if prop == "" {
			return nil, fmt.Errorf("line %d: declaration %q has empty property", declLine, part)
		}
		if val == "" {
			return nil, fmt.Errorf("line %d: property %q has empty value", declLine, prop)
		}
		decls = append(decls, declaration{prop: prop, value: val, line: declLine})
	}
	return decls, nil
}

// stripComments removes `/* ... */` spans, replacing each with a single
// space (so tokens on either side don't fuse) plus one newline per
// newline the comment spanned (so line numbers in later parse errors
// stay accurate). An unterminated comment is a parse error.
func stripComments(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); {
		if i+1 < len(s) && s[i] == '/' && s[i+1] == '*' {
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return "", fmt.Errorf("line %d: unterminated comment", lineAt(s, i))
			}
			comment := s[i+2 : i+2+end]
			b.WriteByte(' ')
			b.WriteString(strings.Repeat("\n", strings.Count(comment, "\n")))
			i = i + 2 + end + 2
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String(), nil
}

// lineAt returns the 1-based line number of byte offset i in s.
func lineAt(s string, i int) int {
	if i > len(s) {
		i = len(s)
	}
	return 1 + strings.Count(s[:i], "\n")
}

// isIdent reports whether s is a non-empty run of workflow/stage name
// characters: ASCII letters, digits, underscore, and hyphen.
func isIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// isSpace reports whether c is CSS whitespace.
func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}
