package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/md"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
)

func (s *Server) prepareConversation() error {
	if s.opts.ConversationWorker == nil {
		return nil
	}
	c, err := conversation.NewCoordinator(s.opts.Root, conversation.CoordinatorOptions{
		Worker: s.opts.ConversationWorker, Actions: s.opts.ConversationActions, ReconcileActions: s.opts.ConversationReconcileActions, ReadTools: s.opts.ConversationReadTools,
		Serialize: s.journalWrite,
	})
	if err != nil {
		return err
	}
	endpoint, err := conversation.ListenEndpoint(c)
	if err != nil {
		c.Close()
		return err
	}

	s.conversationMu.Lock()
	s.conversation, s.conversationEndpoint = c, endpoint
	s.conversationMu.Unlock()
	return nil
}

func (s *Server) startPreparedConversation(ctx context.Context) error {
	c := s.conversationService()
	if c == nil {
		return nil
	}
	jobs := conversationJobs{server: s, active: map[string]bool{}, preSpawnFailures: map[string]string{}}
	if err := jobs.tick(ctx); err != nil {
		return err
	}
	if err := c.ReconcileBeforeStart(ctx); err != nil {
		return err
	}
	if err := c.Start(ctx); err != nil {
		return err
	}
	jobsCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.conversationMu.Lock()
	s.conversationJobsCancel, s.conversationJobsDone = cancel, done
	s.conversationMu.Unlock()
	go s.runConversationJobs(jobsCtx, done)
	return nil
}

func (s *Server) startConversation(ctx context.Context) error {
	if err := s.prepareConversation(); err != nil {
		return err
	}
	return s.startPreparedConversation(ctx)
}

func (s *Server) stopConversation() {
	s.conversationMu.Lock()
	endpoint := s.conversationEndpoint
	cancel, done := s.conversationJobsCancel, s.conversationJobsDone
	s.conversationEndpoint = nil
	s.conversationJobsCancel, s.conversationJobsDone = nil, nil
	s.conversationMu.Unlock()
	if cancel != nil {
		cancel()
		if h, ok := s.children.host.(*rexHost); ok {
			h.cancel()
		}
		<-done
	}
	if endpoint != nil {
		if err := endpoint.Close(); err != nil {
			s.logf("conversation: shutdown: %v", err)
		}
	}
}

func (s *Server) conversationService() *conversation.Coordinator {
	s.conversationMu.RLock()
	defer s.conversationMu.RUnlock()
	return s.conversation
}

func decodeConversationRequest(w http.ResponseWriter, r *http.Request, dst any) error {
	if ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); ct != "application/json" {
		return errors.New("Content-Type must be application/json")
	}
	r.Body = http.MaxBytesReader(w, r.Body, 512<<10)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if !utf8.Valid(body) {
		return errors.New("JSON must be UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("expected one JSON value")
	}
	return nil
}

func conversationHTTPError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, conversation.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, conversation.ErrInvalidInput):
		code = http.StatusBadRequest
	case errors.Is(err, conversation.ErrUnavailable):
		code = http.StatusServiceUnavailable
	case errors.Is(err, conversation.ErrConflict), errors.Is(err, conversation.ErrSealed), errors.Is(err, conversation.ErrExpired), errors.Is(err, conversation.ErrUnresolved):
		code = http.StatusConflict
	}
	http.Error(w, err.Error(), code)
}

func (s *Server) handleConversationAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	c := s.conversationService()
	if r.Method == http.MethodPost {
		if c == nil {
			conversationHTTPError(w, conversation.ErrUnavailable)
			return
		}
		switch r.URL.Path {
		case "/chat/api/messages":
			var req conversation.SubmitRequest
			if err := decodeConversationRequest(w, r, &req); err != nil {
				var large *http.MaxBytesError
				if errors.As(err, &large) {
					http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
				} else {
					http.Error(w, err.Error(), http.StatusBadRequest)
				}
				return
			}
			turn, err := c.Submit(req.RequestID, req.Text)
			if err != nil {
				conversationHTTPError(w, err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(turn.Reference)
		case "/chat/api/stop":
			var req conversation.TurnRequest
			if err := decodeConversationRequest(w, r, &req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := c.Cancel(req.TurnID); err != nil {
				conversationHTTPError(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var allowed []string
	switch r.URL.Path {
	case "/chat/api/status":
	case "/chat/api/history":
		allowed = []string{"before", "limit"}
	case "/chat/api/events", "/chat/api/view":
		allowed = []string{"turn", "after", "limit"}
	case "/chat/api/event":
		allowed = []string{"turn", "sequence", "offset", "limit"}
	default:
		http.NotFound(w, r)
		return
	}
	if err := validateConversationQuery(r, allowed); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var result any
	var err error
	switch r.URL.Path {
	case "/chat/api/status":
		if c == nil {
			result = conversation.CoordinatorStatus{State: "unavailable"}
		} else {
			result = c.Status()
		}
	case "/chat/api/history":
		before, parseErr := conversationQuery(r, "before", 0)
		if parseErr != nil {
			http.Error(w, parseErr.Error(), http.StatusBadRequest)
			return
		}
		limit, parseErr := conversationQuery(r, "limit", 20)
		if parseErr != nil || limit < 1 || limit > 100 {
			http.Error(w, "invalid history page size", http.StatusBadRequest)
			return
		}
		result, err = (&conversation.Store{Root: s.opts.Root}).Index(before, int(limit))
	case "/chat/api/events":
		after, parseErr := conversationQuery(r, "after", 0)
		if parseErr != nil {
			http.Error(w, parseErr.Error(), http.StatusBadRequest)
			return
		}
		limit, parseErr := conversationQuery(r, "limit", 24)
		if parseErr != nil || limit < 1 || limit > 100 {
			http.Error(w, "invalid event page size", http.StatusBadRequest)
			return
		}
		if c == nil {
			http.Error(w, "conversation execution is unavailable", http.StatusServiceUnavailable)
			return
		}
		result, err = c.Events(conversation.EventsRequest{TurnID: r.URL.Query().Get("turn"), After: after, Limit: int(limit)})
	case "/chat/api/view":
		after, parseErr := conversationQuery(r, "after", 0)
		limit, limitErr := conversationQuery(r, "limit", 24)
		if parseErr != nil || limitErr != nil || limit < 1 || limit > 100 {
			http.Error(w, "invalid view cursor/page size", http.StatusBadRequest)
			return
		}
		q := conversation.EventsRequest{TurnID: r.URL.Query().Get("turn"), After: after, Limit: int(limit)}
		var page conversation.ViewPage
		if c != nil {
			page, err = c.View(q)
		} else {
			page, err = (&conversation.Store{Root: s.opts.Root}).View(q)
		}
		if err == nil {
			html := map[uint64]string{}
			for _, e := range page.Events {
				if (e.Kind == conversation.Accepted || e.Kind == conversation.Assistant) && !e.Partial && !e.Excerpted {
					html[e.Sequence] = md.RenderWithReferences(e.Text, nil, func(ref md.Reference) string {
						p, r, ok := strings.Cut(ref.Text, "/")
						if ref.Kind == md.ReferenceRun && ok && project.ValidID(p) && run.ValidID(r) {
							return "/run/" + p + "/" + r
						}
						return ""
					})
				}
			}
			result = struct {
				conversation.ViewPage
				HTML map[uint64]string `json:"html"`
			}{page, html}
		}
	case "/chat/api/event":
		seq, seqErr := conversationQuery(r, "sequence", 0)
		offset, offsetErr := conversationQuery(r, "offset", 0)
		limit, limitErr := conversationQuery(r, "limit", 64<<10)
		if seqErr != nil || offsetErr != nil || limitErr != nil || offset > uint64(^uint(0)>>1) || limit > 64<<10 {
			http.Error(w, "invalid event chunk cursor", http.StatusBadRequest)
			return
		}
		q := conversation.EventRequest{TurnID: r.URL.Query().Get("turn"), Sequence: seq, Offset: int(offset), Limit: int(limit)}
		if c != nil {
			result, err = c.EventChunk(q)
		} else {
			result, err = (&conversation.Store{Root: s.opts.Root}).EventChunk(q)
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		conversationHTTPError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func conversationQuery(r *http.Request, key string, fallback uint64) (uint64, error) {
	values, ok := r.URL.Query()[key]
	if !ok {
		return fallback, nil
	}
	if len(values) != 1 || values[0] == "" {
		return 0, fmt.Errorf("invalid %s cursor", key)
	}
	value, err := strconv.ParseUint(values[0], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s cursor", key)
	}
	return value, nil
}

func validateConversationQuery(r *http.Request, allowed []string) error {
	for key, values := range r.URL.Query() {
		known := false
		for _, a := range allowed {
			if key == a {
				known = true
				break
			}
		}
		if !known || len(values) != 1 {
			return fmt.Errorf("unsupported or repeated conversation query %q", key)
		}
	}
	return nil
}
