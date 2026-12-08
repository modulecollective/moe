package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/knowledge"
	"github.com/modulecollective/moe/internal/md"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
)

type referenceRequest struct {
	Project string `json:"project,omitempty"`
	Slug    string `json:"slug,omitempty"`
	Query   string `json:"query,omitempty"`
}

type referenceWriteRequest struct {
	Project       string `json:"project,omitempty"`
	Slug          string `json:"slug"`
	Revision      string `json:"revision,omitempty"`
	IndexRevision string `json:"index_revision,omitempty"`
	Body          string `json:"body"`
	Index         string `json:"index,omitempty"`
	Title         string `json:"title,omitempty"`
	AppliesWhen   string `json:"applies_when,omitempty"`
}

type loreRemoveRequest struct {
	Slug     string `json:"slug"`
	Revision string `json:"revision"`
}

type referenceDocument struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
	Body     string `json:"body"`
}

type referenceMatch struct {
	Slug     string `json:"slug"`
	Path     string `json:"path"`
	Revision string `json:"revision"`
	Line     string `json:"line,omitempty"`
}

type referenceList struct {
	Index   *referenceDocument `json:"index,omitempty"`
	Entries []referenceMatch   `json:"entries"`
}

func init() {
	registerReferences("lore")
	registerReferences("knowledge")
}

func registerReferences(kind string) {
	g := newCommandGroup(kind, "read and write "+kind+" entries")
	for _, mode := range []string{"list", "search", "read"} {
		props := properties{}
		var required []string
		if kind == "knowledge" {
			props["project"] = textProperty
			required = append(required, "project")
		}
		switch mode {
		case "read":
			props["slug"] = textProperty
			required = append(required, "slug")
		case "search":
			props["query"] = textProperty
			required = append(required, "query")
		}
		read := func(ctx context.Context, root string, q referenceRequest) (any, error) {
			return readReference(ctx, root, kind, mode, q)
		}
		description := mode + " " + kind + " entries. Reads include their revision."
		g.Register(&command{Name: mode, Summary: description,
			Shared: []sharedOperation{sharedRead("", description, props, required, read)},
			Run:    referenceReadCLI(kind, mode, read)})
	}
	for _, mode := range []string{"add", "edit"} {
		props := properties{"slug": textProperty, "body": textProperty}
		required := []string{"slug", "body"}
		if mode == "edit" {
			props["revision"] = textProperty
			required = append(required, "revision")
		}
		if kind == "knowledge" {
			props["project"], props["index"], props["index_revision"] = textProperty, textProperty, textProperty
			required = append(required, "project", "index", "index_revision")
		} else if mode == "add" {
			props["title"], props["applies_when"] = textProperty, textProperty
			required = append(required, "title", "applies_when")
		}
		description := mode + " the exact " + kind + " slug using the supplied wording. Read current revisions before editing."
		if kind == "knowledge" {
			description += " Supply the complete updated index and its revision. Use index_revision=missing only when there is no index."
		} else if mode == "edit" {
			description += " Supply the full Markdown body after the existing frontmatter, including its title heading."
		}
		g.Register(&command{Name: mode, Summary: description,
			Shared: []sharedOperation{sharedMutation("", description, props, required,
				func(q referenceWriteRequest) (string, error) { return referenceTarget(kind, q.Project, q.Slug) },
				func(ctx context.Context, root string, q referenceWriteRequest, _ conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
					return writeReference(ctx, root, kind, mode, q, origin, recovering)
				})},
			Run: referenceWriteCLI(kind, mode)})
	}
	if kind == "lore" {
		const description = "Remove the exact lore entry only when the current operator message explicitly requests its deletion. Read it with lore_read first and use the fresh revision."
		g.Register(&command{Name: "rm", Summary: "remove one lore entry by slug and revision",
			Shared: []sharedOperation{sharedMutation("", description,
				properties{"slug": textProperty, "revision": textProperty}, []string{"slug", "revision"},
				func(q loreRemoveRequest) (string, error) { return referenceTarget("lore", "", q.Slug) },
				func(ctx context.Context, root string, q loreRemoveRequest, _ conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
					return writeReference(ctx, root, "lore", "rm", referenceWriteRequest{Slug: q.Slug, Revision: q.Revision}, origin, recovering)
				})},
			Run: referenceWriteCLI(kind, "rm")})
	}
	registerGroup(g)
}

func referenceTarget(kind, p, slug string) (string, error) {
	if !run.ValidID(slug) {
		return "", errors.New("exact reference slug required")
	}
	if kind == "lore" {
		return "lore/" + slug, nil
	}
	ref, err := qualifiedTarget(p, slug)
	if err != nil {
		return "", err
	}
	return "knowledge/" + ref, nil
}

func referenceDir(kind, p string) string {
	if kind == "lore" {
		return "lore"
	}
	return filepath.Join(project.Dir(p), "knowledge", "topics")
}

func documentRevision(body []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(body))
}

func referenceFile(fs *os.Root, rel string) (*referenceDocument, error) {
	body, err := atomicfile.ReadRegular(fs, rel)
	if err != nil {
		return nil, err
	}
	return &referenceDocument{Path: rel, Revision: documentRevision(body), Body: string(body)}, nil
}

func readReference(ctx context.Context, root, kind, mode string, q referenceRequest) (any, error) {
	if kind == "knowledge" {
		if _, err := project.Load(root, q.Project); err != nil {
			return nil, err
		}
	}
	dir := referenceDir(kind, q.Project)
	fsRoot, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer fsRoot.Close()
	if mode == "read" {
		if _, err := referenceTarget(kind, q.Project, q.Slug); err != nil {
			return nil, err
		}
		return referenceFile(fsRoot, filepath.Join(dir, q.Slug+".md"))
	}
	query := strings.ToLower(strings.TrimSpace(q.Query))
	if mode == "search" && query == "" {
		return nil, errors.New("search text is required")
	}
	out := referenceList{Entries: []referenceMatch{}}
	if kind == "knowledge" {
		out.Index, err = referenceFile(fsRoot, filepath.Join(filepath.Dir(dir), "index.md"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	entries, err := fs.ReadDir(fsRoot.FS(), filepath.ToSlash(dir))
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		slug, ok := strings.CutSuffix(entry.Name(), ".md")
		if !ok || !run.ValidID(slug) || !entry.Type().IsRegular() {
			continue
		}
		doc, err := referenceFile(fsRoot, filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		line := ""
		if query != "" {
			for candidate := range strings.SplitSeq(doc.Body, "\n") {
				if strings.Contains(strings.ToLower(candidate), query) {
					line = candidate
					break
				}
			}
			if line == "" && !strings.Contains(slug, query) {
				continue
			}
		}
		out.Entries = append(out.Entries, referenceMatch{slug, doc.Path, doc.Revision, line})
	}
	return out, nil
}

func writeReference(ctx context.Context, root, kind, mode string, q referenceWriteRequest, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
	target, err := referenceTarget(kind, q.Project, q.Slug)
	if err != nil {
		return conversation.ActionResult{}, refusal.Mark(err)
	}
	bound, err := origin.Bind(struct {
		Kind, Mode string
		Request    referenceWriteRequest
	}{kind, mode, q})
	if err != nil {
		return conversation.ActionResult{}, err
	}
	bound.ConversationTarget = target
	verb, state := "Edit", "edited"
	switch mode {
	case "add":
		verb, state = "Add", "added"
	case "rm":
		verb, state = "Remove", "removed"
	}
	result := conversation.ActionResult{State: state, Reference: target}
	err = repolock.With(root, repolock.Options{Purpose: kind + "-" + mode}, func() error {
		receipt, found, err := actionorigin.Find(root, bound)
		if err != nil {
			return err
		}
		if found {
			result.Detail = receipt.Commit
			return nil
		}
		if recovering {
			result = interruptedJournalOperation
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if kind == "knowledge" {
			if _, err := project.LoadTarget(root, q.Project); err != nil {
				return err
			}
		}
		files, err := prepareReferenceFiles(root, referenceDir(kind, q.Project), kind, mode, q)
		if err != nil {
			return err
		}
		res, err := journal.Commit(root, journal.Change{Message: verb + " " + target + "\n\n" + bound.String(), Files: files})
		if err != nil {
			return err
		}
		if !res.Changed {
			result.State = "unchanged"
		}
		result.Detail = res.Commit
		return nil
	})
	return result, err
}

func prepareReferenceFiles(root, dir, kind, mode string, q referenceWriteRequest) (map[string][]byte, error) {
	if mode != "rm" && md.IsEffectivelyEmpty(q.Body) {
		return nil, refusal.Mark(errors.New("reference body is empty"))
	}
	rel := filepath.Join(dir, q.Slug+".md")
	old, err := committedReference(root, rel)
	if err != nil {
		return nil, err
	}
	if mode == "rm" {
		switch {
		case old == nil:
			return nil, refusal.Mark(fmt.Errorf("%s is missing", rel))
		case q.Revision == "":
			return nil, refusal.Mark(errors.New("revision from moe lore read is required"))
		case old.Revision != q.Revision:
			return nil, refusal.Mark(errors.New("reference changed since inspection"))
		}
		return map[string][]byte{rel: nil}, nil
	}
	if mode == "add" && old != nil {
		return nil, refusal.Mark(errors.New("reference slug already exists"))
	}
	if mode == "edit" && (old == nil || old.Revision != q.Revision) {
		return nil, refusal.Mark(errors.New("reference changed since inspection"))
	}
	body := q.Body
	if kind == "lore" {
		if old == nil {
			if strings.TrimSpace(q.Title) == "" || strings.TrimSpace(q.AppliesWhen) == "" || strings.ContainsAny(q.Title+q.AppliesWhen, "\r\n\x00") {
				return nil, refusal.Mark(errors.New("lore requires a title and a one-line applies-when"))
			}
			body = renderLoreFile(q.Title, q.AppliesWhen, q.Body)
		} else {
			first, rest, ok := strings.Cut(old.Body, "\n")
			if ok && strings.TrimSpace(first) == "---" {
				prefix := len(first) + 1
				closed := false
				for line := range strings.Lines(rest) {
					prefix += len(line)
					if strings.TrimSpace(line) == "---" {
						closed = true
						break
					}
				}
				if !closed {
					return nil, errors.New("existing lore frontmatter has no closing fence")
				}
				markdown := old.Body[prefix:]
				prefix += len(markdown) - len(strings.TrimLeft(markdown, "\r\n"))
				frontmatter := old.Body[:prefix]
				if !strings.HasSuffix(frontmatter, "\n") {
					frontmatter += "\n"
				}
				body = frontmatter + strings.TrimLeft(q.Body, "\r\n")
			}
		}
	}
	files := map[string][]byte{rel: []byte(body)}
	if kind == "knowledge" {
		indexRel := filepath.Join(filepath.Dir(dir), "index.md")
		index, err := committedReference(root, indexRel)
		if err != nil {
			return nil, err
		}
		revision := "missing"
		if index != nil {
			revision = index.Revision
		}
		if revision != q.IndexRevision {
			return nil, refusal.Mark(errors.New("knowledge index changed since inspection"))
		}
		files[indexRel] = []byte(q.Index)
		if err := checkProposedKnowledge(root, filepath.Dir(dir), files); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// committedReference reads a reference through the journal, so a revision
// check and a no-op decision see what HEAD records. Nil means absent.
func committedReference(root, rel string) (*referenceDocument, error) {
	body, exists, err := journal.Read(root, rel)
	if err != nil || !exists {
		return nil, err
	}
	return &referenceDocument{Path: rel, Revision: documentRevision(body), Body: string(body)}, nil
}

func checkProposedKnowledge(root, dir string, files map[string][]byte) error {
	head, err := git.HEAD(root)
	if err != nil {
		return err
	}
	// A scoped commit inherits every path omitted from files from HEAD.
	// Validate that tree, including an index or topic omitted as unchanged.
	tree, err := git.Output(root, "ls-tree", "-rz", head, "--", filepath.ToSlash(dir)+"/")
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "moe-knowledge-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.Mkdir(filepath.Join(tmp, "topics"), 0o755); err != nil {
		return err
	}
	for entry := range strings.SplitSeq(strings.TrimSuffix(tree, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		meta, path, ok := strings.Cut(entry, "\t")
		if !ok {
			return errors.New("invalid committed knowledge tree entry")
		}
		rel := strings.TrimPrefix(path, filepath.ToSlash(dir)+"/")
		if rel != "index.md" && (filepath.Dir(rel) != "topics" || !strings.HasSuffix(rel, ".md")) {
			continue
		}
		if _, changed := files[path]; changed {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			return errors.New("invalid committed knowledge tree entry")
		}
		if fields[0] != "100644" && fields[0] != "100755" {
			return fmt.Errorf("knowledge path is not a regular file: %s", path)
		}
		body, err := git.Output(root, "cat-file", "blob", fields[2])
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(tmp, rel), []byte(body), 0o644); err != nil {
			return err
		}
	}
	for path, body := range files {
		rel := strings.TrimPrefix(path, filepath.ToSlash(dir)+"/")
		if err := os.WriteFile(filepath.Join(tmp, rel), body, 0o644); err != nil {
			return err
		}
	}
	index, err := os.ReadFile(filepath.Join(tmp, "index.md"))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(index)) == "" {
		return refusal.Mark(errors.New("knowledge index is missing or empty"))
	}
	findings, err := knowledge.Scan(tmp)
	if err != nil {
		return err
	}
	if !findings.IsEmpty() {
		return refusal.Mark(errors.New(knowledge.Render(findings)))
	}
	return nil
}

func referenceReadCLI(kind, mode string, read func(context.Context, string, referenceRequest) (any, error)) func([]string, io.Writer, io.Writer) int {
	return func(args []string, stdout, stderr io.Writer) int {
		var q referenceRequest
		if kind == "knowledge" && mode == "read" && len(args) == 1 {
			var err error
			q.Project, q.Slug, err = splitProjectRun(args[0])
			if err != nil {
				moePrintf(stderr, "%v\n", err)
				return 2
			}
		} else {
			if kind == "knowledge" {
				if len(args) == 0 {
					moePrintf(stderr, "usage: moe knowledge %s <project> [query]\n", mode)
					return 2
				}
				q.Project, args = args[0], args[1:]
			}
			switch {
			case mode == "list" && len(args) == 0:
			case mode == "search" && len(args) == 1:
				q.Query = args[0]
			case kind == "lore" && mode == "read" && len(args) == 1:
				q.Slug = args[0]
			default:
				moePrintf(stderr, "%s %s: invalid arguments\n", kind, mode)
				return 2
			}
		}
		root, err := findRoot(stderr)
		if err != nil {
			return 1
		}
		result, err := read(context.Background(), root, q)
		if err == nil {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			err = enc.Encode(result)
		}
		if err != nil {
			moePrintf(stderr, "%s %s: %v\n", kind, mode, err)
			return 1
		}
		return 0
	}
}

func referenceWriteCLI(kind, mode string) func([]string, io.Writer, io.Writer) int {
	return func(args []string, stdout, stderr io.Writer) int {
		var q referenceWriteRequest
		fs := flag.NewFlagSet(kind+" "+mode, flag.ContinueOnError)
		fs.SetOutput(stderr)
		if mode == "edit" || mode == "rm" {
			fs.StringVar(&q.Revision, "revision", "", "revision from read")
		}
		if mode == "rm" {
			fs.Usage = func() {
				moePrintln(stderr, "usage: moe lore rm <slug> --revision <revision>")
				moePrintln(stderr, "Remove one entry using the revision from moe lore read <slug>.")
			}
		}
		var indexFile string
		if kind == "knowledge" {
			fs.StringVar(&q.IndexRevision, "index-revision", "", "revision from list, or missing")
			fs.StringVar(&indexFile, "index", "", "file containing the complete new index")
		} else if mode == "add" {
			fs.StringVar(&q.Title, "title", "", "lore title")
			fs.StringVar(&q.AppliesWhen, "applies-when", "", "when the entry applies")
		}
		err := fs.Parse(reorderFlags(fs, args))
		if mode == "rm" && errors.Is(err, flag.ErrHelp) {
			return 0
		}
		if err != nil || fs.NArg() != 1 {
			fs.Usage()
			return 2
		}
		if kind == "knowledge" {
			var err error
			q.Project, q.Slug, err = splitProjectRun(fs.Arg(0))
			if err == nil {
				var index []byte
				index, err = os.ReadFile(indexFile)
				q.Index = string(index)
			}
			if err != nil {
				moePrintf(stderr, "%v\n", err)
				return 2
			}
		} else {
			q.Slug = fs.Arg(0)
		}
		if mode != "rm" {
			body, err := io.ReadAll(os.Stdin)
			if err != nil {
				moePrintf(stderr, "%v\n", err)
				return 1
			}
			q.Body = string(body)
		}
		root, err := findRoot(stderr)
		if err != nil {
			return 1
		}
		result, err := writeReference(context.Background(), root, kind, mode, q, nil, false)
		if err != nil {
			moePrintf(stderr, "%s %s: %v\n", kind, mode, err)
			return 1
		}
		moePrintf(stdout, "%s %s\n", result.State, result.Reference)
		return 0
	}
}

// renderLoreFile assembles a new lore/<slug>.md body: frontmatter
// carrying title and applies-when, a Markdown H1, then the prose. The
// same shape an agent writes in place and the hygiene gate checks
// (lore.Scan).
func renderLoreFile(title, appliesWhen, prose string) string {
	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "title: %s\n", title)
	fmt.Fprintf(&b, "applies-when: %s\n", appliesWhen)
	b.WriteString("---\n\n")
	fmt.Fprintf(&b, "# %s\n", title)
	if prose != "" {
		b.WriteString("\n")
		b.WriteString(prose)
		if !strings.HasSuffix(prose, "\n") {
			b.WriteString("\n")
		}
	}
	return b.String()
}
