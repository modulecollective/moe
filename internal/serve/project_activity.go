package serve

import (
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	projectactivity "github.com/modulecollective/moe/internal/activity"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/md"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
)

type activityTab struct {
	Label, URL string
	Current    bool
}

type activityRow struct {
	projectactivity.Entry
	Date, Instant, Short, FullRange, RunURL, DesignURL string
	Prose                                              template.HTML
	Excerpt                                            string
}

type activityChore struct {
	choreVM
	OpenRunListed bool
}

type activityPage struct {
	Project, Branch                    string
	Tabs                               []activityTab
	Rows                               []activityRow
	Problems                           []string
	Manage, Setup, Latest, Older       string
	OpenRuns                           []string
	Chores                             []activityChore
	Outside, Stale, HasOutside, Invite bool
	OutsideIncomplete, BoundaryUnclear bool
	ChoreSettingsIncomplete            bool
}

func activityURL(project, source, before string) string {
	path := "/projects/" + project + "/activity"
	query := url.Values{}
	if source != "" && source != projectactivity.All {
		query.Set("source", source)
	}
	if before != "" {
		query.Set("before", before)
	}
	if len(query) == 0 {
		return path
	}
	return path + "?" + query.Encode()
}

func choreTemplateURL(project string) string {
	return "/projects/" + project + "/chores/new?template=" + chore.OutsideActivity
}

func (s *server) handleProjectActivity(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	source, before := r.URL.Query().Get("source"), r.URL.Query().Get("before")
	if source == "" {
		source = projectactivity.All
	}
	if !projectactivity.ValidSource(source) {
		http.Error(w, "Unknown activity source. Choose all, moe or outside.", http.StatusBadRequest)
		return
	}
	if s.opts.ProjectActivity == nil {
		http.Error(w, "Project activity is unavailable.", http.StatusServiceUnavailable)
		return
	}
	result, err := s.opts.ProjectActivity(projectactivity.Query{Project: projectID, Source: source, Before: before, PageSize: 5})
	if errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	vm := activityPage{
		Project: projectID, Branch: result.Branch, Problems: result.Problems,
		Outside:    source == projectactivity.Outside,
		HasOutside: result.HasOutside, Stale: result.Stale,
		OutsideIncomplete:       result.OutsideIncomplete || err != nil,
		BoundaryUnclear:         result.BoundaryUnclear,
		ChoreSettingsIncomplete: result.ChoreSettingsIncomplete,
	}
	if source != projectactivity.MoE {
		vm.OpenRuns = result.OpenRuns
	}
	if err != nil {
		s.logf("activity %s: %v", projectID, err)
		vm.Problems = append(vm.Problems, "The project activity journal could not be read.")
	}
	for _, tab := range []struct{ source, label string }{
		{projectactivity.All, "All"}, {projectactivity.MoE, "MoE merges"}, {projectactivity.Outside, "Outside activity"},
	} {
		vm.Tabs = append(vm.Tabs, activityTab{tab.label, activityURL(projectID, tab.source, ""), source == tab.source})
	}
	if before != "" {
		vm.Latest = activityURL(projectID, source, "")
	}
	if result.Next != "" {
		vm.Older = activityURL(projectID, source, result.Next)
	}
	now := time.Now()
	for _, st := range result.Chores {
		vm.Chores = append(vm.Chores, activityChore{newChoreVM(now, st), slices.Contains(vm.OpenRuns, st.OpenRun)})
	}
	switch {
	case len(vm.Chores) == 1 && !vm.Outside && !(source == projectactivity.All && len(result.Entries) == 0):
		vm.Manage = "/chore/" + projectID + "/" + vm.Chores[0].Name
	case len(vm.Chores) > 1 && !vm.Outside && !(source == projectactivity.All && len(result.Entries) == 0):
		vm.Manage = activityURL(projectID, projectactivity.Outside, "")
	case len(vm.Chores) == 0:
		vm.Setup = choreTemplateURL(projectID)
	}
	vm.Invite = !vm.Stale && (vm.Outside || source == projectactivity.All && len(result.Entries) == 0)
	refs := canvasReferences(projectID, githubCommitBase(result.Remote), func(projectID, slug string) bool {
		if result.Revision == "" {
			return false
		}
		path := filepath.ToSlash(filepath.Join(run.Dir(projectID, slug), "run.json"))
		body, exists, err := journal.ReadAt(s.opts.Root, result.Revision, path)
		if err != nil || !exists {
			return false
		}
		_, err = run.ParseSnapshotMetadata(projectID, slug, body)
		return err == nil
	})
	for _, entry := range result.Entries {
		row := activityRow{
			Entry: entry, Date: entry.Published.Local().Format("Jan 2, 2006"),
			Instant: entry.Published.Local().Format(time.RFC3339),
			RunURL:  "/run/" + entry.Run,
		}
		if entry.Source == projectactivity.Outside {
			row.DesignURL = canvasImageBase(projectID, entry.Slug, "design")
			row.Prose = template.HTML(md.RenderWith(entry.Body, md.Options{
				Origin: requestOrigin(r), Reference: refs,
				Image: imageURL(activityURL(projectID, "", "") + "/" + entry.Slug + "/" + entry.Publication),
			}))
			if entry.Range != nil {
				row.Short = git.ShortSHA(entry.Range.From) + ".." + git.ShortSHA(entry.Range.To)
				row.FullRange = entry.Range.From + ".." + entry.Range.To
			}
		} else {
			row.Short = git.ShortSHA(entry.Landing)
			row.Excerpt = canvasLede(entry.Body)
		}
		vm.Rows = append(vm.Rows, row)
	}
	s.renderPage(w, r, "project_activity.html", pageMeta{
		Title: "Activity", Current: "project:" + projectID, Crumbs: projectCrumbs(projectID, crumb{Label: "Activity"}),
	}, vm)
}

var activityRevision = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// Activity renders publication bytes, so the accompanying image also
// comes from that revision, in the same confined canvas directory.
func (s *server) handleActivityImage(w http.ResponseWriter, r *http.Request) {
	id, slug, revision, name := r.PathValue("project"), r.PathValue("slug"), r.PathValue("revision"), r.PathValue("name")
	kind := md.ImageType(name)
	if kind == "" || !project.ValidID(id) || !run.ValidID(slug) || !activityRevision.MatchString(revision) {
		http.NotFound(w, r)
		return
	}
	path := filepath.ToSlash(filepath.Join(run.DocDir(id, slug, "design"), name))
	body, exists, err := journal.ReadAt(s.opts.Root, revision, path)
	if err != nil || !exists {
		http.NotFound(w, r)
		return
	}
	writeImage(w, r, name, kind, time.Time{}, body)
}
