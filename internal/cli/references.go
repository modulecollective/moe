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
	"slices"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/knowledge"
	"github.com/modulecollective/moe/internal/md"
	"github.com/modulecollective/moe/internal/project"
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
	g := NewCommandGroup(kind, "read and write "+kind+" entries")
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
		g.Register(&Command{Name: mode, Summary: description,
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
		g.Register(&Command{Name: mode, Summary: description,
			Shared: []sharedOperation{sharedMutation("", description, props, required,
				func(q referenceWriteRequest) (string, error) { return referenceTarget(kind, q.Project, q.Slug) },
				func(ctx context.Context, root string, q referenceWriteRequest, _ conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
					return writeReference(ctx, root, kind, mode, q, origin, recovering)
				})},
			Run: referenceWriteCLI(kind, mode)})
	}
	RegisterGroup(g)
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

func referenceDir(root, kind, p string) (string, error) {
	if kind == "lore" {
		return "lore", nil
	}
	if _, err := project.Load(root, p); err != nil {
		return "", err
	}
	return filepath.Join(project.Dir(p), "knowledge", "topics"), nil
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
	dir, err := referenceDir(root, kind, q.Project)
	if err != nil {
		return nil, err
	}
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
		return refusedOperation(err), nil
	}
	bound, err := origin.Bind(struct {
		Kind, Mode string
		Request    referenceWriteRequest
	}{kind, mode, q})
	if err != nil {
		return conversation.ActionResult{}, err
	}
	bound.ConversationTarget = target
	result := conversation.ActionResult{State: "edited", Reference: target}
	if mode == "add" {
		result.State = "added"
	}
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
		dir, err := referenceDir(root, kind, q.Project)
		if err != nil {
			result = refusedOperation(err)
			return nil
		}
		files, err := prepareReferenceFiles(root, dir, kind, mode, q)
		if err != nil {
			result = refusedOperation(err)
			return nil
		}
		if len(files) == 0 {
			result.State = "unchanged"
			return nil
		}
		verb := "Edit"
		if mode == "add" {
			verb = "Add"
		}
		msg := verb + " " + target + "\n\n"
		if origin != nil {
			if err := actionorigin.Write(root, bound, files, "", msg+bound.String()); err != nil {
				return err
			}
			result.Detail, err = git.HEAD(root)
			return err
		}
		return commitLocalReference(root, msg, files)
	})
	return result, err
}

func prepareReferenceFiles(root, dir, kind, mode string, q referenceWriteRequest) (map[string][]byte, error) {
	if md.IsEffectivelyEmpty(q.Body) {
		return nil, errors.New("reference body is empty")
	}
	fsRoot, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer fsRoot.Close()
	rel := filepath.Join(dir, q.Slug+".md")
	old, err := referenceFile(fsRoot, rel)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if mode == "add" && old != nil {
		return nil, errors.New("reference slug already exists")
	}
	if mode == "edit" && (old == nil || old.Revision != q.Revision) {
		return nil, errors.New("reference changed since inspection")
	}
	body := q.Body
	if kind == "lore" {
		if old == nil {
			if strings.TrimSpace(q.Title) == "" || strings.TrimSpace(q.AppliesWhen) == "" || strings.ContainsAny(q.Title+q.AppliesWhen, "\r\n\x00") {
				return nil, errors.New("lore requires a title and a one-line applies-when")
			}
			body = renderLoreFile(q.Title, q.AppliesWhen, "", "", q.Body)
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
	files := map[string][]byte{}
	if old == nil || old.Body != body {
		files[rel] = []byte(body)
	}
	if kind == "knowledge" {
		indexRel := filepath.Join(filepath.Dir(dir), "index.md")
		index, err := referenceFile(fsRoot, indexRel)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		revision := "missing"
		if index != nil {
			revision = index.Revision
		}
		if revision != q.IndexRevision {
			return nil, errors.New("knowledge index changed since inspection")
		}
		if err := requireCleanReferencePaths(root, indexRel, rel); err != nil {
			return nil, err
		}
		if index == nil || index.Body != q.Index {
			files[indexRel] = []byte(q.Index)
		}
		if err := checkProposedKnowledge(root, filepath.Dir(dir), files); err != nil {
			return nil, err
		}
	} else {
		if err := requireCleanReferencePaths(root, rel); err != nil {
			return nil, err
		}
		if len(files) == 0 {
			// A clean filter can discard local edits. Check that the journal
			// holds or can reproduce the exact inspected bytes using attributes
			// from the same commit as the blob.
			head, err := git.HEAD(root)
			if err != nil {
				return nil, err
			}
			object := head + ":" + filepath.ToSlash(rel)
			committed, err := git.Output(root, "cat-file", "blob", object)
			if err != nil {
				return nil, err
			}
			if committed != body {
				checkout, err := git.Output(root, "--attr-source="+head, "cat-file", "--filters", object)
				if err != nil {
					return nil, err
				}
				if checkout != body {
					return nil, fmt.Errorf("reference path has local edits: %s", rel)
				}
			}
		}
	}
	return files, nil
}

func requireCleanReferencePaths(root string, paths ...string) error {
	status, err := git.Status(root, paths...)
	if err != nil {
		return err
	}
	if len(status) != 0 {
		return fmt.Errorf("reference path has local edits: %s", status[0].Path)
	}
	// Porcelain can omit paths marked assume-unchanged or skip-worktree,
	// and Git may also omit writes to those paths from a scoped commit.
	flags, err := git.Output(root, append([]string{"ls-files", "-v", "-z", "--"}, paths...)...)
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(strings.TrimSuffix(flags, "\x00"), "\x00") {
		if entry != "" && !strings.HasPrefix(entry, "H ") {
			return fmt.Errorf("reference path has local edits or index flags: %s", entry[2:])
		}
	}
	return nil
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
		oid, err := git.FilteredBlob(root, path, body, true)
		if err != nil {
			return err
		}
		canonical, err := git.Output(root, "cat-file", "blob", oid)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(tmp, rel), []byte(canonical), 0o644); err != nil {
			return err
		}
	}
	index, err := os.ReadFile(filepath.Join(tmp, "index.md"))
	if err != nil || strings.TrimSpace(string(index)) == "" {
		return errors.New("knowledge index is missing or empty")
	}
	findings, err := knowledge.Scan(tmp)
	if err != nil {
		return err
	}
	if !findings.IsEmpty() {
		return errors.New(knowledge.Render(findings))
	}
	return nil
}

// CLI writes have no conversation intent. The enclosing repo lock still keeps
// the revision check, file changes, and scoped commit together.
func commitLocalReference(root, msg string, files map[string][]byte) error {
	fsRoot, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer fsRoot.Close()
	type snapshot struct {
		body []byte
		mode os.FileMode
	}
	prior := make(map[string]snapshot, len(files))
	paths := make([]string, 0, len(files))
	for rel := range files {
		for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
			info, err := os.Lstat(filepath.Join(root, dir))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err == nil && !info.IsDir() {
				return fmt.Errorf("reference parent is not a directory: %s", dir)
			}
		}
		body, mode, err := atomicfile.ReadRegularWithMode(fsRoot, rel)
		if errors.Is(err, os.ErrNotExist) {
			mode = 0o644
		} else if err != nil {
			return err
		}
		prior[rel] = snapshot{body, mode}
		paths = append(paths, rel)
	}
	slices.Sort(paths)
	restore := func(cause error) error {
		for rel, previous := range prior {
			abs := filepath.Join(root, rel)
			if previous.body != nil {
				cause = errors.Join(cause, atomicfile.Write(abs, previous.body, previous.mode))
			} else if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
				cause = errors.Join(cause, err)
			}
		}
		return errors.Join(cause, git.Run(root, append([]string{"reset", "HEAD", "--"}, paths...)...))
	}
	before, err := git.HEAD(root)
	if err != nil {
		return err
	}
	for _, rel := range paths {
		if err := atomicfile.Write(filepath.Join(root, rel), files[rel], prior[rel].mode); err != nil {
			return restore(err)
		}
	}
	if err := git.Run(root, append([]string{"add", "--"}, paths...)...); err != nil {
		return restore(err)
	}
	changed, err := git.CommitStagedPaths(root, before, strings.TrimSpace(msg), paths...)
	if errors.Is(err, git.ErrCommitOutcomeUnknown) {
		return err
	}
	if err != nil {
		return restore(err)
	}
	if !changed {
		return restore(run.ErrNothingToCommit)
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
		if mode == "edit" {
			fs.StringVar(&q.Revision, "revision", "", "revision from read")
		}
		var indexFile string
		if kind == "knowledge" {
			fs.StringVar(&q.IndexRevision, "index-revision", "", "revision from list, or missing")
			fs.StringVar(&indexFile, "index", "", "file containing the complete new index")
		} else if mode == "add" {
			fs.StringVar(&q.Title, "title", "", "lore title")
			fs.StringVar(&q.AppliesWhen, "applies-when", "", "when the entry applies")
		}
		if err := fs.Parse(reorderFlags(fs, args)); err != nil || fs.NArg() != 1 {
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
		body, err := io.ReadAll(os.Stdin)
		if err != nil {
			moePrintf(stderr, "%v\n", err)
			return 1
		}
		q.Body = string(body)
		root, err := findRoot(stderr)
		if err != nil {
			return 1
		}
		result, err := writeReference(context.Background(), root, kind, mode, q, nil, false)
		if err != nil {
			moePrintf(stderr, "%s %s: %v\n", kind, mode, err)
			return 1
		}
		if result.State == "refused" {
			moePrintf(stderr, "%s %s: %s\n", kind, mode, result.Detail)
			return 1
		}
		moePrintf(stdout, "%s %s\n", result.State, result.Reference)
		return 0
	}
}
