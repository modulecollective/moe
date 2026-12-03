package serve

import (
	"html/template"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/lore"
	"github.com/modulecollective/moe/internal/md"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/repolock"
	// Aliased: serve.go in this package imports the stdlib sync, and one
	// package can't spell the same identifier two ways.
	"github.com/modulecollective/moe/internal/twin"
)

// slugRe bounds the {name}/{topic}/{doc}/{project} path segments to a
// safe leaf: word chars and hyphens, no dots or slashes. We append the
// ".md" ourselves, so a legitimate doc name never carries one — and
// rejecting dots/slashes closes path traversal (no "..", no escaping the
// content directory).
var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// crumb is one breadcrumb in a doc page's trail.
type crumb struct {
	Label string
	Href  string // empty for the current (non-link) crumb
}

// docVM backs the generic rendered-doc page (lore entry, knowledge
// topic, twin doc). One template, three callers.
type docVM struct {
	Title       string
	Crumbs      []crumb
	AppliesWhen string // lore only; empty elsewhere
	Meta        fileMeta
	Body        template.HTML
}

// --- lore -------------------------------------------------------------

type loreIndexVM struct {
	Entries []loreItemVM
}

type loreItemVM struct {
	Name        string        // slug for the link
	Title       template.HTML // codeSpansHTML of the front-matter title
	AppliesWhen template.HTML // codeSpansHTML of applies-when
}

// codeSpansHTML escapes s and renders each `backtick` span as <code>.
// Nothing else is interpreted: a front-matter string is plain text that
// quotes commands, so emphasis markers and the rest stay literal. An
// unpaired backtick stays as text.
func codeSpansHTML(s string) template.HTML {
	var b strings.Builder
	for {
		open := strings.IndexByte(s, '`')
		if open < 0 {
			break
		}
		end := strings.IndexByte(s[open+1:], '`')
		if end < 0 {
			break
		}
		b.WriteString(template.HTMLEscapeString(s[:open]))
		b.WriteString("<code>")
		b.WriteString(template.HTMLEscapeString(s[open+1 : open+1+end]))
		b.WriteString("</code>")
		s = s[open+1+end+1:]
	}
	b.WriteString(template.HTMLEscapeString(s))
	return template.HTML(b.String())
}

// handleLoreIndex lists lore/*.md. Cheap: a frontmatter read per file,
// no git calls (provenance lives on the entry page).
func (s *Server) handleLoreIndex(w http.ResponseWriter, r *http.Request) {
	dir := lore.Dir(s.opts.Root)
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		http.Error(w, "lore read: "+err.Error(), http.StatusInternalServerError)
		return
	}
	var vm loreIndexVM
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".md") {
			continue
		}
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		front, _ := splitFrontmatter(readFileString(filepath.Join(dir, name)))
		slug := strings.TrimSuffix(name, ".md")
		title := front["title"]
		if title == "" {
			title = slug
		}
		vm.Entries = append(vm.Entries, loreItemVM{
			Name:        slug,
			Title:       codeSpansHTML(title),
			AppliesWhen: codeSpansHTML(front["applies-when"]),
		})
	}
	sort.Slice(vm.Entries, func(i, j int) bool { return vm.Entries[i].Name < vm.Entries[j].Name })
	s.renderPage(w, r, "lore_index.html", pageMeta{Title: "Lore", Current: "lore"}, vm)
}

// handleLoreEntry renders a single lore/*.md entry.
func (s *Server) handleLoreEntry(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !slugRe.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	rel := filepath.Join(lore.DirRel, name+".md")
	src, ok := s.readDoc(w, r, rel)
	if !ok {
		return
	}
	front, body := splitFrontmatter(src)
	title := front["title"]
	if title == "" {
		title = name
	}
	// Lore is flat: a relative "other.md" link resolves to its entry.
	resolve := func(target string) string {
		if base, ok := relMDLeaf(target); ok {
			return "/lore/" + base
		}
		return ""
	}
	vm := docVM{
		Title:       title,
		AppliesWhen: front["applies-when"],
		Crumbs: []crumb{
			{Label: "Lore", Href: "/lore"},
			{Label: name},
		},
		Meta: s.gatherFileMeta(time.Now().UTC(), rel),
		Body: template.HTML(md.Render(body, resolve)),
	}
	s.renderDoc(w, r, vm)
}

// renderDoc renders a rendered-markdown page: its crumbs are the path, its
// title the doc's own.
func (s *Server) renderDoc(w http.ResponseWriter, r *http.Request, vm docVM) {
	current := "lore"
	if len(vm.Crumbs) > 0 && vm.Crumbs[0].Label == "Projects" {
		current = "project:" + vm.Crumbs[1].Label
	}
	s.renderPage(w, r, "doc.html", pageMeta{Title: vm.Title, Crumbs: vm.Crumbs, Current: current}, vm)
}

// --- projects ---------------------------------------------------------

type projectsIndexVM struct {
	Projects []projectItemVM
}

type projectItemVM struct {
	ID       string
	Mode     string
	Ship     string
	Runs     int
	Chores   int
	Topics   int
	TwinDocs int
}

// shipLabel is a ship route's display word.
func shipLabel(s string) string {
	if s == string(project.ShipPR) {
		return "PR"
	}
	return sentence(s)
}

// projectSettings are the hub's mode and ship segmented controls. The root
// project's settings are fixed: the writers accept registered projects only,
// so it shows its one value as the only segment.
func projectSettings(projectID string, md *project.Metadata) []segmentedVM {
	mode := segmentedVM{ID: "project-mode", Name: "Mode", Small: true, Action: "/projects/" + projectID + "/mode", Field: "mode"}
	ship := segmentedVM{ID: "project-ship", Name: "Ship", Small: true, Action: "/projects/" + projectID + "/ship", Field: "ship"}
	curMode, curShip := string(project.ModeOf(md)), string(project.ShipOf(md))
	modes, ships := project.Modes, project.Ships
	if projectID == project.RootID {
		modes, ships = []project.Mode{project.ModeOf(md)}, []project.ShipMode{project.ShipOf(md)}
	}
	for _, m := range modes {
		mode.add(string(m), sentence(string(m)), curMode, tip(string(m)))
	}
	for _, sh := range ships {
		ship.add(string(sh), shipLabel(string(sh)), curShip, tip(string(sh)))
	}
	return []segmentedVM{mode, ship}
}

// handleProjectsIndex lists registered projects with cheap counts. No
// per-file git calls: run/chore counts come from the single GatherDash
// the dash already uses; knowledge/twin counts are directory reads.
func (s *Server) handleProjectsIndex(w http.ResponseWriter, r *http.Request) {
	mds, _, err := project.List(s.opts.Root)
	if err != nil {
		http.Error(w, "projects: "+err.Error(), http.StatusInternalServerError)
		return
	}
	runCounts, choreCounts := s.runChoreCounts()
	var vm projectsIndexVM
	for _, p := range mds {
		vm.Projects = append(vm.Projects, projectItemVM{
			ID:       p.ID,
			Mode:     sentence(string(project.ModeOf(p))),
			Ship:     shipLabel(string(project.ShipOf(p))),
			Runs:     runCounts[p.ID],
			Chores:   choreCounts[p.ID],
			Topics:   countMarkdown(s.knowledgeTopicsDir(p.ID)),
			TwinDocs: countMarkdown(twin.Dir(s.opts.Root, p.ID)),
		})
	}
	s.renderPage(w, r, "projects_index.html", pageMeta{Title: "Projects", Current: "projects"}, vm)
}

type hubVM struct {
	// rowBuckets is the same Active/Intents/Chores/Backlog/Completed split the
	// home dash renders, over this project's rows alone.
	rowBuckets
	Project  string
	Settings []segmentedVM
	// Live marks a session open now in this project.
	Live         bool
	HasKnowledge bool
	TopicCount   int
	// InputCount is this project's open questions, matching what the
	// status line's link opens (/input?project=…).
	InputCount int
	Twin       []twinDocVM
	Composer   composerVM
}

// composerVM is the page composer: the subject line its sends lead with.
type composerVM struct {
	Subject     string
	Placeholder string
}

type twinDocVM struct {
	Name string // slug for the link
}

// handleProjectHub aggregates everything under one project: runs and
// chores (filtered from GatherDash — no re-gather), a link to the
// knowledge page, and the twin docs. COMPLETED
// pages exactly as the home dash does, through the same ?completed=N
// and ?fragment=1 query params.
func (s *Server) handleProjectHub(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	if !project.ValidID(projectID) {
		http.NotFound(w, r)
		return
	}
	if _, err := os.Stat(filepath.Join(s.opts.Root, project.Dir(projectID))); err != nil {
		http.NotFound(w, r)
		return
	}

	now := time.Now().UTC()
	vm := hubVM{Project: projectID}
	if s.opts.GatherDash != nil {
		// The hub's rows are the board snapshot's, filtered: the same
		// rows a scoped gather returns, and the page's only gather.
		snap := s.boardSnapshot(now)
		if snap.err != nil {
			http.Error(w, "hub gather: "+snap.err.Error(), http.StatusInternalServerError)
			return
		}
		var rows []dash.Row
		for _, row := range snap.rows {
			if row.Project == projectID {
				rows = append(rows, row)
			}
		}
		vm.Live = dash.Live(rows)
		vm.rowBuckets = newRowBuckets(now, rows, completedCap(r))
	}

	if r.URL.Query().Get("fragment") != "" {
		// A show-more fetch wants the COMPLETED rows and nothing else —
		// return before stat-ing the knowledge and twin files the full
		// page needs.
		s.render(w, r, "completed_chunk.html", vm.Completed)
		return
	}

	vm.InputCount = s.openPingCount(projectID)
	// Completed fragments have no settings. A full page can still render
	// with the default choices if its metadata is unavailable.
	pmd, err := project.Load(s.opts.Root, projectID)
	if err != nil {
		s.logf("project hub %s: read settings: %v", projectID, err)
	}
	vm.Settings = projectSettings(projectID, pmd)
	vm.Composer = composerVM{Subject: "project " + projectID, Placeholder: "Message MoE about " + projectID}
	vm.TopicCount = countMarkdown(s.knowledgeTopicsDir(projectID))
	if _, err := os.Stat(filepath.Join(s.knowledgeDir(projectID), "index.md")); err == nil {
		vm.HasKnowledge = true
	}

	twinDir := twin.Dir(s.opts.Root, projectID)
	for _, name := range listMarkdown(twinDir) {
		slug := strings.TrimSuffix(name, ".md")
		vm.Twin = append(vm.Twin, twinDocVM{Name: slug})
	}
	s.renderPage(w, r, "project_hub.html", pageMeta{Title: projectID, Crumbs: []crumb{{Label: "Projects", Href: "/projects"}, {Label: projectID}}, Current: "project:" + projectID, Composer: true}, vm)
}

// handleProjectMode sets the explicit mode selected on the index or hub.
// The locked writer makes repeated submissions of that mode a no-op.
func (s *Server) handleProjectMode(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	if !project.ValidID(projectID) {
		http.NotFound(w, r)
		return
	}
	mode, err := project.ParseMode(strings.TrimSpace(r.FormValue("mode")))
	if err != nil {
		http.Error(w, "project mode: "+err.Error(), http.StatusBadRequest)
		return
	}
	err = repolock.With(s.opts.Root, repolock.Options{Purpose: "project-mode"}, func() error {
		return project.SetMode(s.opts.Root, projectID, mode)
	})
	if err != nil {
		s.logf("project mode %s: %v", projectID, err)
		http.Error(w, "project mode: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.logf("project %s mode: %s", projectID, mode)
	redirectAfterProjectSetting(w, r, projectID)
}

// handleProjectShip sets the explicit ship route selected on the index or hub.
func (s *Server) handleProjectShip(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	if !project.ValidID(projectID) {
		http.NotFound(w, r)
		return
	}
	ship, err := project.ParseShip(strings.TrimSpace(r.FormValue("ship")))
	if err != nil {
		http.Error(w, "project ship: "+err.Error(), http.StatusBadRequest)
		return
	}
	err = repolock.With(s.opts.Root, repolock.Options{Purpose: "project-ship"}, func() error {
		return project.SetShip(s.opts.Root, projectID, ship)
	})
	if err != nil {
		s.logf("project ship %s: %v", projectID, err)
		http.Error(w, "project ship: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.logf("project %s ship: %s", projectID, ship)
	redirectAfterProjectSetting(w, r, projectID)
}

func redirectAfterProjectSetting(w http.ResponseWriter, r *http.Request, projectID string) {
	http.Redirect(w, r, "/projects/"+projectID, http.StatusSeeOther)
}

// --- knowledge --------------------------------------------------------

// libraryIndexVM is a project library's landing page: knowledge topics or
// digital-twin docs, one template for both.
type libraryIndexVM struct {
	Project  string
	Title    string // "Knowledge" or "Digital twin"
	Unit     string // "topic" or "doc"
	Base     string // the route each entry hangs off
	HasIndex bool
	Index    template.HTML
	Topics   []topicItemVM
}

type topicItemVM struct {
	Name string
}

// handleKnowledge renders the curated index.md as a header and lists
// every topics/*.md below it. The listing — not the curated index — is
// the source of truth for navigation: a stale index.md must never
// orphan a topic.
func (s *Server) handleKnowledge(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	if !project.ValidID(projectID) {
		http.NotFound(w, r)
		return
	}
	if _, err := os.Stat(filepath.Join(s.opts.Root, project.Dir(projectID))); err != nil {
		http.NotFound(w, r)
		return
	}

	vm := libraryIndexVM{Project: projectID, Title: "Knowledge", Unit: "topic", Base: "/projects/" + projectID + "/knowledge"}

	// Curated index.md (optional): rewrite its topics/*.md links to the
	// topic routes so the rendered front door is clickable.
	resolve := func(target string) string {
		if name, ok := topicLeaf(target); ok {
			return "/projects/" + projectID + "/knowledge/" + name
		}
		return ""
	}
	if src := readFileString(filepath.Join(s.knowledgeDir(projectID), "index.md")); src != "" {
		_, body := splitFrontmatter(src)
		vm.Index = template.HTML(md.Render(body, resolve))
		vm.HasIndex = true
	}

	// Names + links only: no per-topic git provenance. gatherFileMeta is an
	// N+1 of git subprocesses that does not belong on an index page; the
	// "updated · run" badge lives on each topic's detail page instead.
	for _, name := range listMarkdown(s.knowledgeTopicsDir(projectID)) {
		slug := strings.TrimSuffix(name, ".md")
		vm.Topics = append(vm.Topics, topicItemVM{Name: slug})
	}
	s.renderPage(w, r, "library_index.html", pageMeta{Title: "Knowledge", Crumbs: []crumb{{Label: "Projects", Href: "/projects"}, {Label: projectID, Href: "/projects/" + projectID}, {Label: "Knowledge"}}, Current: "project:" + projectID}, vm)
}

// handleTwinIndex lists a project's digital-twin docs, the twin's landing
// page beside knowledge's.
func (s *Server) handleTwinIndex(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	if !project.ValidID(projectID) {
		http.NotFound(w, r)
		return
	}
	if _, err := os.Stat(filepath.Join(s.opts.Root, project.Dir(projectID))); err != nil {
		http.NotFound(w, r)
		return
	}
	vm := libraryIndexVM{Project: projectID, Title: "Digital twin", Unit: "doc", Base: "/projects/" + projectID + "/twin"}
	for _, name := range listMarkdown(twin.Dir(s.opts.Root, projectID)) {
		vm.Topics = append(vm.Topics, topicItemVM{Name: strings.TrimSuffix(name, ".md")})
	}
	s.renderPage(w, r, "library_index.html", pageMeta{Title: "Digital twin", Crumbs: []crumb{{Label: "Projects", Href: "/projects"}, {Label: projectID, Href: "/projects/" + projectID}, {Label: "Digital twin"}}, Current: "project:" + projectID}, vm)
}

// handleKnowledgeTopic renders one topics/*.md.
func (s *Server) handleKnowledgeTopic(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	topic := r.PathValue("topic")
	if !project.ValidID(projectID) || !slugRe.MatchString(topic) {
		http.NotFound(w, r)
		return
	}
	rel := relTo(s.opts.Root, filepath.Join(s.knowledgeTopicsDir(projectID), topic+".md"))
	src, ok := s.readDoc(w, r, rel)
	if !ok {
		return
	}
	resolve := func(target string) string {
		if target == "index.md" || target == "../index.md" {
			return "/projects/" + projectID + "/knowledge"
		}
		if base, ok := relMDLeaf(target); ok {
			return "/projects/" + projectID + "/knowledge/" + base
		}
		return ""
	}
	_, body := splitFrontmatter(src)
	vm := docVM{
		Title: topic,
		Crumbs: []crumb{
			{Label: "Projects", Href: "/projects"},
			{Label: projectID, Href: "/projects/" + projectID},
			{Label: "Knowledge", Href: "/projects/" + projectID + "/knowledge"},
			{Label: topic},
		},
		Meta: s.gatherFileMeta(time.Now().UTC(), rel),
		Body: template.HTML(md.Render(body, resolve)),
	}
	s.renderDoc(w, r, vm)
}

// handleTwinDoc renders one digital-twin/*.md.
func (s *Server) handleTwinDoc(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	doc := r.PathValue("doc")
	if !project.ValidID(projectID) || !slugRe.MatchString(doc) {
		http.NotFound(w, r)
		return
	}
	rel := relTo(s.opts.Root, filepath.Join(twin.Dir(s.opts.Root, projectID), doc+".md"))
	src, ok := s.readDoc(w, r, rel)
	if !ok {
		return
	}
	resolve := func(target string) string {
		if base, ok := relMDLeaf(target); ok {
			return "/projects/" + projectID + "/twin/" + base
		}
		return ""
	}
	_, body := splitFrontmatter(src)
	vm := docVM{
		Title: doc,
		Crumbs: []crumb{
			{Label: "Projects", Href: "/projects"},
			{Label: projectID, Href: "/projects/" + projectID},
			{Label: "Digital twin", Href: "/projects/" + projectID + "/twin"},
			{Label: doc},
		},
		Meta: s.gatherFileMeta(time.Now().UTC(), rel),
		Body: template.HTML(md.Render(body, resolve)),
	}
	s.renderDoc(w, r, vm)
}

// --- helpers ----------------------------------------------------------

// readDoc reads root-relative rel and writes the right status on
// failure: 404 for a missing file (a stale bookmark shouldn't 500), 500
// for anything else. ok=false means a response was already written.
func (s *Server) readDoc(w http.ResponseWriter, r *http.Request, rel string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(s.opts.Root, rel))
	if err != nil {
		if os.IsNotExist(err) {
			http.NotFound(w, r)
			return "", false
		}
		http.Error(w, "read: "+err.Error(), http.StatusInternalServerError)
		return "", false
	}
	return string(b), true
}

func (s *Server) knowledgeDir(projectID string) string {
	return filepath.Join(s.opts.Root, "projects", projectID, "knowledge")
}

func (s *Server) knowledgeTopicsDir(projectID string) string {
	return filepath.Join(s.knowledgeDir(projectID), "topics")
}

// runChoreCounts buckets the single GatherDash result into per-project
// run and chore counts. Returns empty maps when GatherDash is unset.
func (s *Server) runChoreCounts() (runs, chores map[string]int) {
	runs, chores = map[string]int{}, map[string]int{}
	if s.opts.GatherDash == nil {
		return runs, chores
	}
	snap := s.boardSnapshot(time.Now())
	if snap.err != nil {
		return runs, chores
	}
	for _, row := range snap.rows {
		if row.Bucket == dash.BucketChores {
			chores[row.Project]++
		} else {
			runs[row.Project]++
		}
	}
	return runs, chores
}

// splitFrontmatter separates a leading YAML frontmatter block from the
// body. The frontmatter is parsed only for the flat "key: value" pairs
// the corpus uses (lore's title / applies-when); no YAML parser. When
// there's no frontmatter the whole input is the body.
func splitFrontmatter(src string) (front map[string]string, body string) {
	front = map[string]string{}
	if !strings.HasPrefix(src, "---\n") {
		return front, src
	}
	rest := src[len("---\n"):]
	block, after, ok := strings.Cut(rest, "\n---")
	if !ok {
		return front, src // unterminated → treat as body, don't eat content
	}
	for line := range strings.SplitSeq(block, "\n") {
		i := strings.IndexByte(line, ':')
		if i <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:i])
		val := strings.TrimSpace(line[i+1:])
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		front[key] = val
	}
	// Body starts after the closing fence line.
	after = strings.TrimPrefix(after, "\n")
	return front, strings.TrimPrefix(after, "\n")
}

// relMDLeaf reports whether target is a relative, single-segment ".md"
// link (e.g. "patterns.md") and returns the leaf without the suffix.
func relMDLeaf(target string) (string, bool) {
	if strings.Contains(target, "://") || strings.HasPrefix(target, "/") || strings.HasPrefix(target, "#") {
		return "", false
	}
	if strings.Contains(target, "/") || !strings.HasSuffix(target, ".md") {
		return "", false
	}
	return strings.TrimSuffix(target, ".md"), true
}

// topicLeaf reports whether target is a "topics/<name>.md" relative link
// and returns <name>.
func topicLeaf(target string) (string, bool) {
	if !strings.HasPrefix(target, "topics/") || !strings.HasSuffix(target, ".md") {
		return "", false
	}
	name := strings.TrimSuffix(strings.TrimPrefix(target, "topics/"), ".md")
	if strings.Contains(name, "/") {
		return "", false
	}
	return name, true
}

// relTo returns path relative to root (for `git log -- <rel>`); falls
// back to path on any error.
func relTo(root, path string) string {
	if rel, err := filepath.Rel(root, path); err == nil {
		return rel
	}
	return path
}

func readFileString(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

// listMarkdown returns the sorted .md filenames in dir, minus
// dot/underscore-prefixed files. Missing dir → nil.
func listMarkdown(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".md") {
			continue
		}
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func countMarkdown(dir string) int {
	return len(listMarkdown(dir))
}
