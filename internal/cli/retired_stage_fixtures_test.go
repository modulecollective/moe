package cli

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestRetiredSDLCStageFixtures(t *testing.T) {
	workflow, err := lookupWorkflow(sdlcWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() && path != root {
			switch {
			case strings.HasPrefix(name, "."), name == "vendor", name == "node_modules", name == "cache", name == "caches":
				return filepath.SkipDir
			}
		}
		if entry.IsDir() || !strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		file, err := parser.ParseFile(fset, rel, source, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, literal := range retiredFixtureLiterals(file, fset.File(file.Pos()), source, workflow) {
			t.Errorf("%s: retired SDLC stage %q; use %q", fset.Position(literal.Pos()), fixtureString(literal), workflow.retired[fixtureString(literal)])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func retiredFixtureLiterals(file *ast.File, positions *token.File, source []byte, workflow *workflowDef) []*ast.BasicLit {
	// A reasoned block comment immediately after the literal exempts only
	// that occurrence, even if the line contains other stage references.
	const exception = "/* retired-stage: "
	exceptions := make(map[int]bool)
	for _, group := range file.Comments {
		for _, comment := range group.List {
			reason, ok := strings.CutPrefix(comment.Text, exception)
			if !ok || strings.TrimSpace(strings.TrimSuffix(reason, "*/")) == "" {
				continue
			}
			offset := positions.Offset(comment.Pos())
			for offset > 0 && (source[offset-1] == ' ' || source[offset-1] == '\t') {
				offset--
			}
			exceptions[offset] = true
		}
	}

	var findings []*ast.BasicLit
	check := func(expr ast.Expr) {
		literal, ok := expr.(*ast.BasicLit)
		if ok && workflow.retired[fixtureString(literal)] != "" && !exceptions[positions.Offset(literal.End())] {
			findings = append(findings, literal)
		}
	}
	stages := workflow.Stages()
	ast.PreorderStack(file, nil, func(node ast.Node, parents []ast.Node) bool {
		switch node := node.(type) {
		case *ast.CompositeLit:
			array, ok := fixtureLiteralType(node, parents).(*ast.ArrayType)
			if !ok || fixtureIdentifier(array.Elt) != "string" {
				break
			}
			if slices.ContainsFunc(node.Elts, func(expr ast.Expr) bool {
				return slices.Contains(stages, fixtureString(expr))
			}) {
				for _, expr := range node.Elts {
					check(expr)
				}
			}
		case *ast.KeyValueExpr:
			switch fixtureIdentifier(node.Key) {
			case "Stage", "stage", "DocID", "Doc", "DeliveredTo":
				check(node.Value)
			}
		case *ast.IndexExpr:
			if fixtureIdentifier(node.X) == "Documents" {
				check(node.Index)
			}
		case *ast.CallExpr:
			switch fixtureIdentifier(node.Fun) {
			case "ensureClaudeDocument", "runStageSession", "commitSessionStart", "commitTurn", "operationalCore", "ContentPath":
				const documentArg = 2
				if len(node.Args) > documentArg {
					check(node.Args[documentArg])
				}
			}
		}
		return true
	})
	return findings
}

// Elided literals inherit their type from the enclosing slice, array or map.
func fixtureLiteralType(literal *ast.CompositeLit, parents []ast.Node) ast.Expr {
	if literal.Type != nil || len(parents) == 0 {
		return literal.Type
	}
	var isMapKey bool
	if field, ok := parents[len(parents)-1].(*ast.KeyValueExpr); ok {
		isMapKey = field.Key == literal
		parents = parents[:len(parents)-1]
	}
	if len(parents) == 0 {
		return nil
	}
	enclosing, ok := parents[len(parents)-1].(*ast.CompositeLit)
	if !ok {
		return nil
	}
	switch typ := fixtureLiteralType(enclosing, parents[:len(parents)-1]).(type) {
	case *ast.ArrayType:
		return typ.Elt
	case *ast.MapType:
		if isMapKey {
			return typ.Key
		}
		return typ.Value
	}
	return nil
}

func fixtureIdentifier(expr ast.Expr) string {
	switch expr := expr.(type) {
	case *ast.Ident:
		return expr.Name
	case *ast.SelectorExpr:
		return expr.Sel.Name
	default:
		return ""
	}
}

func fixtureString(expr ast.Expr) string {
	literal, ok := expr.(*ast.BasicLit)
	if !ok || literal.Kind != token.STRING {
		return ""
	}
	value, _ := strconv.Unquote(literal.Value)
	return value
}

func TestRetiredFixtureLiteralPositions(t *testing.T) {
	source := []byte(`package fixtures
var ladder = []string{
	"design",
	"code",
	` + "`test`" + `,
}
var stages = map[string][]string{"sdlc": {"build", "test"}}
var cfg = options{Stage: "c\x6fde", DocID: "test", Doc: "review", LockPurpose: "test"}
var current = md.Documents["code"]
var path = run.ContentPath("p", "r", "test")
var build = []string{"build", "code.md", "test.md"}
var history = options{Stage: "code" /* retired-stage: historical reader */, Doc: "test"}
var emptyReason = options{Stage: "code" /* retired-stage: */}
var unrelated = []struct{ name, lockPurpose string }{{"design", "test"}}
var nested = [][][2]string{{{"review", "code"}}}
`)
	workflow, err := lookupWorkflow(sdlcWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixtures_test.go", source, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, literal := range retiredFixtureLiterals(file, fset.File(file.Pos()), source, workflow) {
		got = append(got, strconv.Itoa(fset.Position(literal.Pos()).Line)+":"+fixtureString(literal))
	}
	want := []string{"4:code", "5:test", "7:test", "8:code", "8:test", "9:code", "10:test", "12:test", "13:code", "15:code"}
	if !slices.Equal(got, want) {
		t.Fatalf("findings = %v, want %v", got, want)
	}
}
