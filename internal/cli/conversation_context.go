package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

func conversationReadTools(root string) map[string]conversation.ReadToolHandler {
	return map[string]conversation.ReadToolHandler{
		"read_state": func(ctx context.Context, raw json.RawMessage) (any, error) {
			return conversationReadState(ctx, root, raw)
		},
		"read_context": func(ctx context.Context, raw json.RawMessage) (any, error) {
			return conversationReadContext(ctx, root, raw)
		},
		"read_journal": func(ctx context.Context, raw json.RawMessage) (any, error) {
			return conversationReadJournal(ctx, root, raw)
		},
	}
}

type conversationProject struct {
	ID     string `json:"id"`
	Mode   string `json:"mode"`
	Ship   string `json:"ship"`
	Source string `json:"source"`
}

type conversationQuestion struct {
	ID        string `json:"question_id"`
	Text      string `json:"text"`
	Excerpted bool   `json:"excerpted"`
	Path      string `json:"path"`
}

type conversationStateItem struct {
	Row           dash.Row              `json:"row"`
	Metadata      *run.Metadata         `json:"metadata,omitempty"`
	Control       string                `json:"control,omitempty"`
	Details       []string              `json:"details,omitempty"`
	Question      *conversationQuestion `json:"question,omitempty"`
	PendingInputs int                   `json:"pending_inputs"`
}

type conversationStatePage struct {
	ObservedAt     time.Time               `json:"observed_at"`
	Projects       []conversationProject   `json:"projects"`
	Items          []conversationStateItem `json:"items"`
	Next           int                     `json:"next"`
	Done           bool                    `json:"done"`
	Warnings       []string                `json:"warnings,omitempty"`
	Guidance       map[string][]string     `json:"guidance_hints"`
	Automation     string                  `json:"automation,omitempty"`
	AutomaticQuota string                  `json:"automatic_quota,omitempty"`
}

func conversationReadState(ctx context.Context, root string, raw json.RawMessage) (conversationStatePage, error) {
	var q struct {
		Project string `json:"project"`
		Offset  int    `json:"offset"`
		Limit   int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &q); err != nil {
		return conversationStatePage{}, err
	}
	if q.Offset < 0 || q.Limit < 1 || q.Limit > 100 {
		return conversationStatePage{}, errors.New("invalid state page")
	}
	if q.Project != "" {
		if _, err := project.Load(root, q.Project); err != nil {
			return conversationStatePage{}, err
		}
	}
	projects, warnings, err := project.List(root)
	if err != nil {
		return conversationStatePage{}, err
	}
	now := time.Now()
	snap, err := GatherDashSnapshot(root, now, DashFilter{ProjectFilter: q.Project})
	if err != nil {
		return conversationStatePage{}, err
	}
	p := conversationStatePage{ObservedAt: now, Projects: []conversationProject{}, Items: []conversationStateItem{}, Guidance: map[string][]string{}}
	clock := readServeState(root)
	p.Automation, p.AutomaticQuota = clock.bannerCluster(now), clock.quota.Summary(now)
	if clock.err != nil {
		p.Warnings = append(p.Warnings, clock.err.Error())
	}
	for _, md := range projects {
		if q.Project != "" && md.ID != q.Project {
			continue
		}
		source := project.SubmoduleDir(md.ID)
		if md.ID == project.RootID {
			source = ""
		}
		p.Projects = append(p.Projects, conversationProject{ID: md.ID, Mode: string(project.ModeOf(md)), Ship: string(project.ShipOf(md)), Source: source})
		p.Guidance[md.ID] = []string{"source:AGENTS.md", "bureaucracy:digital-twin/vision.md", "bureaucracy:knowledge/index.md"}
		if md.ID == project.RootID {
			p.Guidance[md.ID] = []string{"bureaucracy:project.json"}
		}
	}
	for _, w := range warnings {
		p.Warnings = append(p.Warnings, w.ID+": "+w.Err.Error())
	}
	if snap.SessionError != nil {
		p.Warnings = append(p.Warnings, snap.SessionError.Error())
	}
	for _, err := range snap.InputErrors {
		p.Warnings = append(p.Warnings, err.Error())
	}
	start := min(q.Offset, len(snap.Rows))
	end := start + min(q.Limit, len(snap.Rows)-start)
	for _, row := range snap.Rows[start:end] {
		if err := ctx.Err(); err != nil {
			return conversationStatePage{}, err
		}
		key := row.Project + "/" + row.Run
		item := conversationStateItem{Row: row, Metadata: snap.Runs[key]}
		if observation, found := snap.Observations[key]; found {
			item.Control, item.Details = observation.Summary(now), observation.Details(now)
		}
		if item.Metadata != nil {
			inputs, err := input.Load(root, row.Project, row.Run)
			if err != nil {
				return conversationStatePage{}, err
			}
			item.PendingInputs = len(inputs.Pending())
			if question, found := inputs.OpenPing(); found {
				text := question.Question
				if len(text) > 512 {
					end := 512
					for !utf8.RuneStart(text[end]) {
						end--
					}
					text = text[:end]
				}
				item.Question = &conversationQuestion{ID: strconv.Itoa(question.ID), Text: text, Excerpted: len(text) < len(question.Question), Path: filepath.ToSlash(filepath.Join("runs", row.Run, input.FileName))}
			}
		}
		p.Items = append(p.Items, item)
	}
	p.Next, p.Done = end, end == len(snap.Rows)
	return p, nil
}

type conversationContextChunk struct {
	Kind    string   `json:"kind"`
	Path    string   `json:"path"`
	Data    string   `json:"data,omitempty"`
	Entries []string `json:"entries,omitempty"`
	Next    int64    `json:"next"`
	Done    bool     `json:"done"`
}

func contextPath(name string) bool {
	if !filepath.IsLocal(name) {
		return false
	}
	for _, part := range strings.Split(filepath.Clean(name), string(os.PathSeparator)) {
		if part == ".git" || part == ".moe" {
			return false
		}
	}
	return true
}

func conversationReadContext(ctx context.Context, root string, raw json.RawMessage) (conversationContextChunk, error) {
	var q struct {
		Project string `json:"project"`
		Area    string `json:"area"`
		Path    string `json:"path"`
		Offset  int64  `json:"offset"`
		Limit   int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &q); err != nil {
		return conversationContextChunk{}, err
	}
	if _, err := project.Load(root, q.Project); err != nil {
		return conversationContextChunk{}, err
	}
	if q.Path == "" {
		q.Path = "."
	}
	if !contextPath(q.Path) || q.Offset < 0 || q.Limit < 1 || q.Limit > 64<<10 {
		return conversationContextChunk{}, errors.New("invalid context path or chunk")
	}
	base := filepath.Join(root, project.Dir(q.Project))
	switch q.Area {
	case "source":
		if q.Project == project.RootID {
			return conversationContextChunk{}, errors.New("the cabinet has no source checkout")
		}
		base = filepath.Join(root, project.SubmoduleDir(q.Project))
	case "bureaucracy":
	default:
		return conversationContextChunk{}, errors.New("unknown context area")
	}
	base, err := filepath.EvalSymlinks(base)
	if err != nil {
		return conversationContextChunk{}, err
	}
	target, err := filepath.EvalSymlinks(filepath.Join(base, q.Path))
	if err != nil {
		return conversationContextChunk{}, err
	}
	rel, err := filepath.Rel(base, target)
	if err != nil || !contextPath(rel) {
		return conversationContextChunk{}, errors.New("context path escapes the registered project area")
	}
	// Root keeps the resolved target confined even if a source writer swaps a
	// symlink between resolution and open. Nonblocking open also rejects FIFOs
	// without letting a context read hang the bridge.
	dir, err := os.OpenRoot(base)
	if err != nil {
		return conversationContextChunk{}, err
	}
	defer dir.Close()
	file, err := dir.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return conversationContextChunk{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return conversationContextChunk{}, err
	}
	if err := ctx.Err(); err != nil {
		return conversationContextChunk{}, err
	}
	chunk := conversationContextChunk{Path: filepath.ToSlash(q.Path)}
	if info.IsDir() {
		entries, err := file.ReadDir(-1)
		if err != nil {
			return chunk, err
		}
		for _, entry := range entries {
			if entry.Name() == ".git" || entry.Name() == ".moe" {
				continue
			}
			name := entry.Name()
			if entry.IsDir() {
				name += "/"
			}
			chunk.Entries = append(chunk.Entries, name)
		}
		slices.Sort(chunk.Entries)
		total := len(chunk.Entries)
		start := int(min(q.Offset, int64(total)))
		end := start + min(q.Limit, 100, total-start)
		chunk.Entries = chunk.Entries[start:end]
		chunk.Kind, chunk.Next, chunk.Done = "directory", int64(end), end == total
		return chunk, nil
	}
	if !info.Mode().IsRegular() || q.Offset > info.Size() {
		return chunk, errors.New("context must be a regular UTF-8 file with a valid byte offset")
	}
	body := make([]byte, q.Limit+utf8.UTFMax)
	n, err := file.ReadAt(body, q.Offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return chunk, err
	}
	body = body[:n]
	end := min(q.Limit, len(body))
	for end > 0 && end < len(body) && !utf8.RuneStart(body[end]) {
		end--
	}
	if !utf8.Valid(body[:end]) || (end == 0 && q.Offset < info.Size()) {
		return chunk, errors.New("context chunk is not UTF-8 or its limit cannot contain the next rune")
	}
	chunk.Kind, chunk.Data, chunk.Next = "file", string(body[:end]), q.Offset+int64(end)
	chunk.Done = chunk.Next >= info.Size()
	return chunk, nil
}

type conversationJournalEntry struct {
	Commit string `json:"commit"`
	Body   string `json:"body"`
}

type conversationJournalPage struct {
	Entries []conversationJournalEntry `json:"entries"`
	Before  string                     `json:"before"`
}

func conversationReadJournal(ctx context.Context, root string, raw json.RawMessage) (conversationJournalPage, error) {
	var q struct {
		Project string `json:"project"`
		Run     string `json:"run"`
		Before  string `json:"before"`
		Limit   int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &q); err != nil {
		return conversationJournalPage{}, err
	}
	if q.Limit < 1 || q.Limit > 20 || (q.Run != "" && (q.Project == "" || !run.ValidID(q.Run))) {
		return conversationJournalPage{}, errors.New("invalid journal filter/page")
	}
	if q.Project != "" {
		if _, err := project.Load(root, q.Project); err != nil {
			return conversationJournalPage{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return conversationJournalPage{}, err
	}
	args := []string{"log", "-" + strconv.Itoa(q.Limit), "--format=%H%x00%B%x00", "--all-match"}
	if q.Project != "" {
		args = append(args, "--grep", trailers.GrepPattern("MoE-Project", q.Project))
	}
	if q.Run != "" {
		args = append(args, "--grep", trailers.GrepPattern("MoE-Run", q.Run))
	}
	if q.Before != "" {
		if !gitFullObjectID(q.Before) {
			return conversationJournalPage{}, errors.New("journal cursor must be a full commit ID")
		}
		args = append(args, "--skip=1", q.Before)
	}
	args = append(args, "--")
	body, err := git.Output(root, args...)
	if err != nil {
		return conversationJournalPage{}, err
	}
	p := conversationJournalPage{Entries: []conversationJournalEntry{}}
	parts := strings.Split(body, "\x00")
	for i := 0; i+1 < len(parts); i += 2 {
		commit := strings.TrimSpace(parts[i])
		if !gitFullObjectID(commit) {
			return p, fmt.Errorf("malformed journal commit identity %q", commit)
		}
		p.Entries = append(p.Entries, conversationJournalEntry{Commit: commit, Body: parts[i+1]})
	}
	if len(p.Entries) == q.Limit {
		p.Before = p.Entries[len(p.Entries)-1].Commit
	}
	return p, nil
}

func gitFullObjectID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, c := range value {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
