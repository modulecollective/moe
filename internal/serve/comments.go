package serve

// Comments on a canvas or on a run's diff: the rail on the canvas page
// and the Diff page, and the four writes behind it. A comment is an input
// entry with an anchor (internal/input);
// it is saved held as it is written, and one Send releases every held
// comment on the run to the agent. The writes are journal-only, like the
// input box's, and each answers JSON for the page's script.

import (
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff"
)

// commentsVM is a page's comment rail: the canvas page's or the Diff
// page's.
type commentsVM struct {
	Project, Slug, Stage string
	BaseReader           bool
	// Open says the run can take input: the rail offers new comments and
	// Send. A run that can no longer take input keeps its comments,
	// read-only.
	Open bool
	// Kept says the page shows commits MoE kept rather than the source
	// tree, so it takes no new comments even while the run is open.
	Kept bool
	// Held counts the saved comments Send would release, run-wide.
	Held int
	// Total is the count the header shows: the page's comments, or on a
	// stage with tabs every tab's, since the header sits above them.
	Total int
	Items []commentVM
	// Away lists the comments a page could not place: on the Diff page,
	// those whose file has left the diff or has no lines to show.
	Away []commentVM
}

// commentVM is one comment in the rail. File, Start and End place a
// canvas comment beside its block; Path, Side and Row place a code
// comment beside its row. Quote is what it commented on; Changed says
// that text is no longer where it was.
type commentVM struct {
	ID         int
	File       string
	Path, Side string
	// Row names the Diff page row the comment sits beside; Where is its
	// address as the rail prints it.
	Row, Where string
	Start, End int
	Quote      string
	Text       string
	TextHTML   template.HTML
	Version    string
	State      string
	Held       bool
	Withdrawn  bool
	Changed    bool
	Reply      string
	ReplyLive  bool
	WhenText   string
	WhenTitle  string
	// Hunk is a code comment's stored copy of the rows around it, shown
	// when the page cannot show those rows as they were. AsReviewed links
	// the diff the comment was made on, when this box still has it.
	Hunk       *commentHunkVM
	AsReviewed string
	OpenFile   string
}

// commentHunkVM is a stored hunk as the rail shows it.
type commentHunkVM struct {
	Header string
	Rows   []diffRowVM
}

// storedHunkVM is a stored hunk for the rail, nil for none.
func storedHunkVM(h *input.Hunk) *commentHunkVM {
	if h == nil || len(h.Rows) == 0 {
		return nil
	}
	out := &commentHunkVM{Header: h.Header}
	for _, r := range h.Rows {
		row := diffRowVM{Old: r.Old, New: r.New, Text: r.Text, Kind: "ctx"}
		switch r.Kind {
		case string(rundiff.Added):
			row.Kind = "add"
		case string(rundiff.Removed):
			row.Kind = "del"
		}
		out.Rows = append(out.Rows, row)
	}
	return out
}

// gatherComments reads the run's comments that keep selects into a rail.
// place settles each one against what the page shows: it may move the
// lines and mark the text changed, and it returns false for a comment
// the page cannot show, which the rail lists under Away. Replies come
// from the run's live session wherever it is, else the record.
func (s *server) gatherComments(projectID, slug string, keep func(input.Anchor) bool, place func(*commentVM, input.Anchor) bool) *commentsVM {
	md, err := run.Load(s.opts.Root, projectID, slug)
	if err != nil {
		return nil
	}
	vm := &commentsVM{Project: projectID, Slug: slug,
		Open: md.Status == run.StatusInProgress || md.Status == run.StatusPushed}
	f, err := input.Load(s.opts.Root, projectID, slug)
	if err != nil {
		s.logf("comments %s/%s: %v", projectID, slug, err)
		return vm
	}
	vm.Held = len(f.Held())
	var live map[int]string
	if s.opts.RunReplies != nil {
		if live, err = s.opts.RunReplies(projectID, slug); err != nil {
			s.logf("comment replies %s/%s: %v", projectID, slug, err)
		}
	}
	var at map[string]time.Time
	for _, e := range f.Notes {
		if e.Anchor == nil || !keep(*e.Anchor) {
			continue
		}
		if at == nil {
			if at, err = input.EntryTimes(s.opts.Root); err != nil {
				s.logf("comments %s/%s: %v", projectID, slug, err)
				at = map[string]time.Time{}
			}
		}
		a := e.Anchor
		c := commentVM{
			ID: e.ID, File: a.File, Path: a.Path, Side: a.Side, Start: a.Start, End: a.End, Quote: a.Quote,
			Text: e.Text, TextHTML: codeSpansHTML(e.Text), Version: a.Version(),
			State: commentState(e), Held: e.Held, Withdrawn: e.Withdrawn, Reply: e.Reply,
		}
		if r, ok := live[e.ID]; ok && r != e.Reply {
			c.Reply, c.ReplyLive = r, true
		}
		c.WhenText, c.WhenTitle = relTime(time.Now(), at[fmt.Sprintf("%s/%s#%d", projectID, slug, e.ID)])
		if place(&c, *a) {
			vm.Items = append(vm.Items, c)
		} else {
			vm.Away = append(vm.Away, c)
		}
	}
	vm.Total = len(vm.Items) + len(vm.Away)
	return vm
}

// canvasComments is the canvas page's rail: the comments on one canvas
// file of a stage, each marked changed when its quote no longer reads in
// the canvas as checkout holds it.
func (s *server) canvasComments(projectID, slug, stage, file, checkout string) *commentsVM {
	sources := map[string]string{}
	if files, err := run.ReadCanvasFiles(checkout, projectID, slug, stage); err == nil {
		for _, cf := range files {
			sources[cf.Name] = string(cf.Body)
		}
	}
	vm := s.gatherComments(projectID, slug,
		func(a input.Anchor) bool { return a.Stage == stage && a.File == file },
		func(c *commentVM, a input.Anchor) bool {
			if src, ok := sources[a.File]; !ok || !quoteIn(a.Quote, src) {
				c.Changed = true
			}
			return true
		})
	if vm != nil {
		vm.Stage = stage
	}
	return vm
}

// commentState is the rail's word for where a comment is: saved, sent,
// delivered to the stage that received it, or withdrawn.
func commentState(e input.Entry) string {
	switch {
	case e.Withdrawn:
		return "Withdrawn"
	case e.Held:
		return "Saved"
	case e.Delivered():
		return "Delivered to " + e.DeliveredTo
	default:
		return "Sent"
	}
}

// quoteIn reports whether quote still reads in src. A quote is either
// source lines or a selection of rendered text, so both sides are
// compared as plain words: markdown punctuation dropped, whitespace
// collapsed.
func quoteIn(quote, src string) bool {
	q := plainWords(quote)
	return q == "" || strings.Contains(plainWords(src), q)
}

func plainWords(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		switch {
		case strings.ContainsRune("*_`#|>[]", r):
			continue
		case unicode.IsSpace(r):
			space = b.Len() > 0
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// commentReply is the JSON a comment write answers with.
type commentReply struct {
	ID      int    `json:"id,omitempty"`
	State   string `json:"state,omitempty"`
	Sent    []int  `json:"sent,omitempty"`
	Held    int    `json:"held"`
	Error   string `json:"error,omitempty"`
	Refresh bool   `json:"refresh,omitempty"`
	// Warning reports a save that succeeded short of something: a code
	// comment whose diff could not be pinned.
	Warning string `json:"warning,omitempty"`
}

func (s *server) writeCommentJSON(w http.ResponseWriter, code int, v commentReply) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// commentFailure maps a writer error to a status and its reason. A
// refusal names what was wrong; nothing is accepted and dropped.
func (s *server) commentFailure(w http.ResponseWriter, ref string, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, run.ErrRunNotFound):
		code = http.StatusNotFound
	case errors.Is(err, input.ErrNotLive), errors.Is(err, input.ErrNotHeld), errors.Is(err, input.ErrStaleBase):
		code = http.StatusConflict
	case refusal.Is(err), errors.Is(err, input.ErrEmpty), errors.Is(err, input.ErrBadAnchor):
		code = http.StatusBadRequest
	default:
		s.logf("comment %s: %v", ref, err)
	}
	s.writeCommentJSON(w, code, commentReply{Error: err.Error(), Refresh: errors.Is(err, input.ErrStaleBase)})
}

func (s *server) heldCount(projectID, slug string) int {
	f, err := input.Load(s.opts.Root, projectID, slug)
	if err != nil {
		return 0
	}
	return len(f.Held())
}

// formText reads a prose field with the browser's CRLF folded to LF.
func formText(r *http.Request, name string) string {
	return strings.ReplaceAll(r.FormValue(name), "\r\n", "\n")
}

// handleCommentAdd saves one comment, held, through the input writer. The
// writer resolves the canvas, or the run's diff for a comment carrying
// path and side, through the same routing the pages read.
func (s *server) handleCommentAdd(w http.ResponseWriter, r *http.Request) {
	projectID, slug := r.PathValue("project"), r.PathValue("slug")
	ref := projectID + "/" + slug
	start, errStart := strconv.Atoi(r.FormValue("start"))
	end, errEnd := strconv.Atoi(r.FormValue("end"))
	if errStart != nil || errEnd != nil {
		s.writeCommentJSON(w, http.StatusBadRequest, commentReply{Error: "comment: start and end must be line numbers"})
		return
	}
	at := &input.At{
		Stage: r.FormValue("stage"), File: r.FormValue("file"),
		Path: r.FormValue("path"), Side: r.FormValue("side"),
		Start: start, End: end, Quote: formText(r, "quote"),
		ExpectedBase: r.FormValue("expect_base"), ExpectedBlob: r.FormValue("expect_blob"),
	}
	switch {
	case at.Path != "" && s.opts.RunSource == nil:
		s.writeCommentJSON(w, http.StatusInternalServerError, commentReply{Error: "diff not configured"})
		return
	case at.Path != "":
		at.Source = func() (rundiff.Source, error) { return s.opts.RunSource(projectID, slug) }
	case s.opts.CanvasCheckout == nil:
		s.writeCommentJSON(w, http.StatusInternalServerError, commentReply{Error: "canvas not configured"})
		return
	default:
		at.Locate = func(stage string) (string, error) {
			return s.opts.CanvasCheckout(projectID, slug, stage)
		}
	}
	e, err := input.AddWithOrigin(s.opts.Root, projectID, slug, formText(r, "text"), nil, at)
	if err != nil {
		s.commentFailure(w, ref, err)
		return
	}
	reply := commentReply{ID: e.ID, State: commentState(e), Held: s.heldCount(projectID, slug)}
	if at.PinErr != nil {
		s.logf("comment %s#%d: %v", ref, e.ID, at.PinErr)
		reply.Warning = "The diff this comment was made on is not pinned: " + at.PinErr.Error()
	}
	s.writeCommentJSON(w, http.StatusOK, reply)
}

// handleCommentSend releases every held comment on the run. Nothing held
// answers with an empty list, not an error: a second tab's Send is a no-op.
func (s *server) handleCommentSend(w http.ResponseWriter, r *http.Request) {
	projectID, slug := r.PathValue("project"), r.PathValue("slug")
	ids, err := input.Send(s.opts.Root, projectID, slug)
	if err != nil {
		s.commentFailure(w, projectID+"/"+slug, err)
		return
	}
	s.writeCommentJSON(w, http.StatusOK, commentReply{Sent: ids, State: "Sent", Held: 0})
}

func (s *server) handleCommentEdit(w http.ResponseWriter, r *http.Request) {
	s.changeComment(w, r, func(projectID, slug string, id int) (input.Entry, error) {
		return input.Edit(s.opts.Root, projectID, slug, id, formText(r, "text"))
	})
}

func (s *server) handleCommentWithdraw(w http.ResponseWriter, r *http.Request) {
	s.changeComment(w, r, func(projectID, slug string, id int) (input.Entry, error) {
		return input.Withdraw(s.opts.Root, projectID, slug, id)
	})
}

func (s *server) changeComment(w http.ResponseWriter, r *http.Request, change func(projectID, slug string, id int) (input.Entry, error)) {
	projectID, slug := r.PathValue("project"), r.PathValue("slug")
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id < 1 {
		s.writeCommentJSON(w, http.StatusBadRequest, commentReply{Error: "comment: no such entry"})
		return
	}
	e, err := change(projectID, slug, id)
	if err != nil {
		s.commentFailure(w, fmt.Sprintf("%s/%s#%d", projectID, slug, id), err)
		return
	}
	s.writeCommentJSON(w, http.StatusOK, commentReply{ID: e.ID, State: commentState(e), Held: s.heldCount(projectID, slug)})
}
