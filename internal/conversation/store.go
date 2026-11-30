package conversation

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/conversation/checkpoint"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/trailers"
)

const Directory = checkpoint.Directory
const statePath = Directory + "/state.json"

// Reference is the acceptance index. Dates name storage locations; Sequence
// orders turns even when the system clock moves backwards.
type Reference struct {
	ID        string `json:"id"`
	Day       string `json:"day"`
	Sequence  uint64 `json:"sequence"`
	RequestID string `json:"request_id"`
	Digest    string `json:"digest"`
	Kind      string `json:"kind,omitempty"` // empty is an accepted operator message
}

func (r Reference) Path() string { return Directory + "/" + r.Day + "/" + r.ID + ".jsonl" }

// NativeCheckpoint is resumable only after a completed terminal checkpoint.
// Fingerprint covers bootstrap, permissions and stable cwd, not stylesheet text.
type NativeCheckpoint struct {
	Backend     string `json:"backend"`
	Model       string `json:"model"`
	SessionID   string `json:"session_id"`
	Fingerprint string `json:"fingerprint"`
	TurnID      string `json:"turn_id"`
}

type State struct {
	Version        int               `json:"version"`
	ID             string            `json:"id"`
	NextAcceptance uint64            `json:"next_acceptance"`
	Turns          []Reference       `json:"turns"`
	Native         *NativeCheckpoint `json:"native,omitempty"`
	Launches       []string          `json:"launches,omitempty"`
}

type Turn struct {
	Reference Reference `json:"reference"`
	Events    []Event   `json:"events"`
}

func (t Turn) Sealed() bool { return len(t.Events) > 0 && t.Events[len(t.Events)-1].Kind == Terminal }

// The serve coordinator owns exchange writes; launch children append their own
// admission receipts under the repository lock. The mutex orders same-process
// callers before that non-reentrant lock. Readers pin a committed revision.
type Store struct {
	Root string
	mu   sync.Mutex
}

func randomID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *Store) snapshot() (string, State, error) {
	head, err := git.HEAD(s.Root)
	if err != nil {
		if unborn, unbornErr := git.UnbornHEAD(s.Root); unbornErr == nil && unborn {
			return "", State{Version: Version, NextAcceptance: 1}, nil
		}
		return "", State{}, err
	}
	out, err := git.Output(s.Root, "ls-tree", "--name-only", head, "--", statePath)
	if err != nil {
		return "", State{}, err
	}
	if strings.TrimSpace(out) == "" {
		return head, State{Version: Version, NextAcceptance: 1}, nil
	}
	body, err := git.Output(s.Root, "show", head+":"+statePath)
	if err != nil {
		return "", State{}, err
	}
	var state State
	if err := decode([]byte(body), &state); err != nil {
		return "", State{}, fmt.Errorf("%w: state: %v", ErrMalformed, err)
	}
	if err := state.validate(); err != nil {
		return "", State{}, err
	}
	return head, state, nil
}

func (s State) validate() error {
	if s.Version != Version || !idPattern.MatchString(s.ID) || s.NextAcceptance != uint64(len(s.Turns))+1 {
		return fmt.Errorf("%w: state envelope", ErrMalformed)
	}
	launches := map[string]bool{}
	for _, id := range s.Launches {
		if !idPattern.MatchString(id) || launches[id] {
			return fmt.Errorf("%w: launch index", ErrMalformed)
		}
		launches[id] = true
	}
	ids, requests := map[string]bool{}, map[string]bool{}
	for i, r := range s.Turns {
		_, dayErr := time.Parse("2006-01-02", r.Day)
		digest, digestErr := hex.DecodeString(r.Digest)
		requestKey := r.Kind + "/" + r.RequestID
		if !idPattern.MatchString(r.ID) || !idPattern.MatchString(r.RequestID) || ids[r.ID] || requests[requestKey] || r.Sequence != uint64(i+1) || dayErr != nil || digestErr != nil || len(digest) != sha256.Size {
			return fmt.Errorf("%w: acceptance index", ErrMalformed)
		}
		if r.Kind != "" && r.Kind != Recovery {
			return fmt.Errorf("%w: indexed turn kind", ErrMalformed)
		}
		if s.Native != nil && s.Native.TurnID == r.ID && r.Kind == Recovery {
			return fmt.Errorf("%w: a recovery turn has no native continuation", ErrMalformed)
		}
		ids[r.ID], requests[requestKey] = true, true
	}
	if n := s.Native; n != nil && (n.Backend == "" || n.Model == "" || n.SessionID == "" || n.Fingerprint == "" || !ids[n.TurnID]) {
		return fmt.Errorf("%w: native checkpoint", ErrMalformed)
	}
	return nil
}

// Snapshot returns the committed acceptance index and native association. No
// runtime spool is overlaid here; only the coordinator may publish live events.
func (s *Store) Snapshot() (State, error) {
	_, state, err := s.snapshot()
	return state, err
}

func readTurn(root, revision string, ref Reference) (Turn, error) {
	body, err := git.Output(root, "show", revision+":"+ref.Path())
	if err != nil {
		return Turn{}, err
	}
	events, err := parseEvents([]byte(body), false)
	if err != nil {
		return Turn{}, err
	}
	var p OperatorMessage
	_ = json.Unmarshal(events[0].Payload, &p)
	kind := ref.Kind
	if kind == "" {
		kind = Accepted
	}
	if events[0].Kind != kind || events[0].TurnID != ref.ID || events[0].At.Format("2006-01-02") != ref.Day || p.RequestID != ref.RequestID || p.Acceptance != ref.Sequence || textDigest(p.Text) != ref.Digest {
		return Turn{}, fmt.Errorf("%w: turn does not match acceptance index", ErrMalformed)
	}
	return Turn{Reference: ref, Events: events}, nil
}

// Read returns an original turn by stable ID from a single committed snapshot.
// Git reads also work when a stage checkout has omitted the chunk on disk.
func (s *Store) Read(id string) (Turn, error) {
	if !idPattern.MatchString(id) {
		return Turn{}, fmt.Errorf("%w: turn ID", ErrInvalidInput)
	}
	head, state, err := s.snapshot()
	if err != nil {
		return Turn{}, err
	}
	for _, ref := range state.Turns {
		if ref.ID == id {
			return readTurn(s.Root, head, ref)
		}
	}
	return Turn{}, fmt.Errorf("%w: turn %q", ErrNotFound, id)
}

// Index pages the committed acceptance index without reading event bodies.
func (s *Store) Index(before uint64, limit int) ([]Reference, error) {
	if limit < 1 || limit > 100 {
		return nil, errors.New("conversation: page size must be 1..100")
	}
	_, state, err := s.snapshot()
	if err != nil {
		return nil, err
	}
	end := len(state.Turns)
	if before != 0 && before <= uint64(end) {
		end = int(before - 1)
	}
	return append([]Reference(nil), state.Turns[max(0, end-limit):end]...), nil
}

// Page reads earlier turns in acceptance order. before=0 means the newest page;
// otherwise before is the exclusive acceptance cursor from the first shown turn.
func (s *Store) Page(before uint64, limit int) ([]Turn, error) {
	if limit < 1 || limit > 100 {
		return nil, errors.New("conversation: page size must be 1..100")
	}
	head, state, err := s.snapshot()
	if err != nil {
		return nil, err
	}
	end := len(state.Turns)
	if before != 0 && before <= uint64(end) {
		end = int(before - 1)
	}
	start := max(0, end-limit)
	out := make([]Turn, 0, end-start)
	for _, ref := range state.Turns[start:end] {
		turn, err := readTurn(s.Root, head, ref)
		if err != nil {
			return nil, err
		}
		out = append(out, turn)
	}
	return out, nil
}

func textDigest(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }

// Accept commits the original user message and ordering before acknowledging it.
// A retry returns the same turn; changing text under an existing request refuses.
func (s *Store) Accept(requestID, text string, at time.Time) (Turn, error) {
	if !idPattern.MatchString(requestID) {
		return Turn{}, fmt.Errorf("%w: request ID", ErrInvalidInput)
	}
	if err := validateText(text); err != nil {
		return Turn{}, err
	}
	if at.IsZero() {
		return Turn{}, errors.New("conversation: missing acceptance time")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := project.EnsureRoot(s.Root, ""); err != nil {
		return Turn{}, err
	}
	var result Turn
	err := repolock.With(s.Root, repolock.Options{Purpose: "conversation-accept"}, func() error {
		head, state, err := s.snapshot()
		if err != nil {
			return err
		}
		for _, ref := range state.Turns {
			if ref.Kind == "" && ref.RequestID == requestID {
				if ref.Digest != textDigest(text) {
					return ErrConflict
				}
				result, err = readTurn(s.Root, head, ref)
				return err
			}
		}
		if state.ID == "" {
			state.ID = randomID()
		}
		ref := Reference{ID: randomID(), Day: at.UTC().Format("2006-01-02"), Sequence: state.NextAcceptance, RequestID: requestID, Digest: textDigest(text)}
		event, err := NewEvent(ref.ID, 1, at, Accepted, OperatorMessage{RequestID: requestID, MessageID: randomID(), Acceptance: ref.Sequence, Text: text})
		if err != nil {
			return err
		}
		result = Turn{Reference: ref, Events: []Event{event}}
		state.Turns = append(state.Turns, ref)
		state.NextAcceptance++
		chunk, err := encodeEvents(result.Events)
		if err != nil {
			return err
		}
		body, err := json.MarshalIndent(state, "", "  ")
		if err != nil {
			return err
		}
		msg := "Accept message for MoE conversation\n\n" + (trailers.Block{Conversation: state.ID, ConversationTurn: ref.ID}).String()
		return commitFiles(s.Root, msg, []fileUpdate{{statePath, append(body, '\n')}, {ref.Path(), chunk}})
	})
	if err != nil {
		return Turn{}, err
	}
	return result, nil
}

// Checkpoint commits only a validated new suffix. Old events must match exactly,
// and sealed turns cannot be changed. Repeated identical checkpoints are no-ops.
// Native is admitted only with a completed terminal event; other terminal states
// invalidate continuation, including a crash with uncertain tool effects.
func (s *Store) Checkpoint(id string, events []Event, native *NativeCheckpoint) error {
	return s.checkpoint(id, events, native, 0)
}

func (s *Store) checkpoint(id string, events []Event, native *NativeCheckpoint, firstUnseen uint64) error {
	if err := validateEvents(events); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return repolock.With(s.Root, repolock.Options{Purpose: "conversation-checkpoint"}, func() error {
		head, state, err := s.snapshot()
		if err != nil {
			return err
		}
		// Recovery can land while execution is in flight. A native checkpoint
		// from that worker cannot prove it saw the newly linked outcome.
		if native != nil && firstUnseen != 0 {
			for _, r := range state.Turns {
				if r.Sequence >= firstUnseen && r.Kind == Recovery {
					native = nil
					break
				}
			}
		}
		var ref Reference
		for _, r := range state.Turns {
			if r.ID == id {
				ref = r
				break
			}
		}
		if ref.ID == "" {
			return errors.New("conversation: cannot checkpoint an unaccepted turn")
		}
		previous, err := readTurn(s.Root, head, ref)
		if err != nil {
			return err
		}
		if len(events) < len(previous.Events) || !sameJSON(previous.Events, events[:len(previous.Events)]) {
			return ErrConflict
		}
		if len(events) == len(previous.Events) {
			if native != nil && !sameJSON(state.Native, native) {
				return ErrConflict
			}
			return nil
		}
		if previous.Sealed() {
			return ErrSealed
		}
		if events[0].TurnID != id {
			return ErrConflict
		}
		terminal := events[len(events)-1].Kind == Terminal
		if native != nil {
			var status TurnStatus
			_ = json.Unmarshal(events[len(events)-1].Payload, &status)
			if !terminal || status.State != "completed" || native.TurnID != id {
				return errors.New("conversation: native checkpoint requires completed turn")
			}
		}
		chunk, err := encodeEvents(events)
		if err != nil {
			return err
		}
		updates := []fileUpdate{{ref.Path(), chunk}}
		// Invalidate the previous resumable session as soon as this turn starts.
		// A process dying before terminal recording must never resume it implicitly.
		if native != nil || (state.Native != nil && (terminal || executionStarted(events))) {
			state.Native = native
			if err := state.validate(); err != nil {
				return err
			}
			body, err := json.MarshalIndent(state, "", "  ")
			if err != nil {
				return err
			}
			updates = append(updates, fileUpdate{statePath, append(body, '\n')})
		}
		msg := "Checkpoint MoE conversation\n\n" + (trailers.Block{Conversation: state.ID, ConversationTurn: id}).String()
		return commitFiles(s.Root, msg, updates)
	})
}

func encodeEvents(events []Event) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, e := range events {
		if err := enc.Encode(e); err != nil {
			return nil, err
		}
	}
	return b.Bytes(), nil
}

// A partial trailing line is recoverable only in the ignored live spool. A
// tracked chunk is always complete; corruption there refuses rather than skips.
func parseEvents(body []byte, partialTail bool) ([]Event, error) {
	if len(body) > 0 && body[len(body)-1] != '\n' {
		if !partialTail {
			return nil, fmt.Errorf("%w: incomplete JSONL", ErrMalformed)
		}
		if i := bytes.LastIndexByte(body, '\n'); i >= 0 {
			body = body[:i+1]
		} else {
			body = nil
		}
	}
	var events []Event
	for line := range bytes.SplitSeq(body, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var e Event
		if err := decode(line, &e); err != nil {
			return nil, fmt.Errorf("%w: event: %v", ErrMalformed, err)
		}
		events = append(events, e)
	}
	return events, validateEvents(events)
}

// commitFiles is used only while holding repolock. It stages exact paths and
// restores working bytes and independent index entries if any write/commit
// fails. It never resets another writer's files or an operator's staged work.
type fileUpdate struct {
	path string
	body []byte
}

var removeCheckpoint = checkpoint.Remove

func commitFiles(root, msg string, updates []fileUpdate) error {
	if err := checkpoint.Guard(root); err != nil {
		return err
	}
	snapshots := make([]checkpoint.File, 0, len(updates))
	paths := make([]string, 0, len(updates))
	for _, u := range updates {
		b, err := os.ReadFile(filepath.Join(root, u.path))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		index, err := git.Output(root, "ls-files", "-s", "--", u.path)
		if err != nil {
			return err
		}
		fields := strings.Fields(index)
		if len(fields) != 0 && (len(fields) != 4 || fields[2] != "0") {
			return errors.New("conversation: unmerged checkpoint path")
		}
		if len(fields) == 0 && b != nil {
			return fmt.Errorf("conversation: untracked checkpoint path %s", u.path)
		}
		dirty, err := git.Output(root, "diff", "HEAD", "--name-only", "--", u.path)
		if err != nil {
			return err
		}
		if strings.TrimSpace(dirty) != "" {
			return fmt.Errorf("conversation: modified checkpoint path %s", u.path)
		}
		staged, err := git.Output(root, "diff", "--cached", "HEAD", "--name-only", "--", u.path)
		if err != nil {
			return err
		}
		if strings.TrimSpace(staged) != "" {
			return fmt.Errorf("conversation: staged checkpoint path %s", u.path)
		}
		snapshots = append(snapshots, checkpoint.File{Path: u.path, Before: b, Existed: b != nil, Index: index, After: u.body})
		paths = append(paths, u.path)
	}

	pending := checkpoint.Receipt{Version: checkpoint.Version, ID: randomID(), Files: snapshots}
	var err error
	pending.Before, err = git.HEAD(root)
	if err != nil {
		return err
	}
	if err := checkpoint.Begin(root, pending); err != nil {
		return err
	}
	restore := func(cause error) error {
		var rollback []error
		for _, s := range snapshots {
			rollback = append(rollback, s.Restore(root))
		}
		if err := errors.Join(rollback...); err != nil {
			return fmt.Errorf("conversation: checkpoint failed, rollback also failed: %w", errors.Join(cause, err))
		}
		return fmt.Errorf("conversation: checkpoint failed: %w", errors.Join(cause, removeCheckpoint(root)))
	}
	msg += (trailers.Block{ConversationCheckpoint: pending.ID}).String()

	for _, u := range updates {
		if err := atomicfile.Write(filepath.Join(root, u.path), u.body, 0o600); err != nil {
			return restore(err)
		}
	}
	if err := git.Run(root, append([]string{"add", "--"}, paths...)...); err != nil {
		return restore(err)
	}
	if err := commitCheckpoint(root, msg, paths...); err != nil {
		// Git can die after advancing HEAD. Never roll a committed checkpoint's
		// files/index back merely because the process failed to acknowledge it.
		receipt, probeErr := git.Output(root, "log", "-1", "--format=%H", "--grep", trailers.GrepPattern("MoE-Conversation-Checkpoint", pending.ID), "--")
		if probeErr != nil {
			return fmt.Errorf("conversation: checkpoint outcome unknown; reconcile pending receipt: %w", errors.Join(err, probeErr))
		}
		if strings.TrimSpace(receipt) != "" {
			return fmt.Errorf("conversation: checkpoint committed; reconciliation required: %w", err)
		}
		return restore(err)
	}
	if err := removeCheckpoint(root); err != nil {
		return fmt.Errorf("conversation: checkpoint committed; recovery receipt still pending: %w", err)
	}
	return nil
}

// The private seam lets a test lose Git's acknowledgment after the real commit.
var commitCheckpoint = func(root, msg string, paths ...string) error {
	return git.Run(root, append([]string{"commit", "--only", "-m", msg, "--"}, paths...)...)
}
