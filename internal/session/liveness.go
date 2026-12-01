package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/modulecollective/moe/internal/repolock"
)

// A session branch says "a stage is open here" and nothing else. That
// was enough while every session had a human behind it: the branch
// outliving its process meant "go look". Under a resident heartbeat it
// isn't, because the two cases the branch collapses need opposite
// answers — a robot session whose process died may be abandoned and
// retried, a human's may only ever be surfaced.
//
// The liveness record is the missing half. It sits beside the branch,
// records who claimed the session and whether that claimant is still
// running, and is deleted by every clean ending (Close, Abandon). So a
// record that survives its process is exactly an orphan, and its
// Machine bit says whose orphan it is.
//
// Two rules make it safe to act on:
//
//   - **Absence is unknown, never operator.** No record — a session
//     opened by an older binary, a claim that failed to write — reads
//     as unreapable, same as a human's. The mark semantics the journal
//     already uses, applied to a file.
//   - **Dead means provably dead.** Same host, pid gone *and* heartbeat
//     stale. A machine walk the operator typed into a tmux pane is
//     someone else's child but very much alive, and reaping it would
//     pull the worktree out from under a running agent.
//
// The staleness shape is repolock's, deliberately: same owner string,
// same probe, same ambiguity-reads-as-alive rule.

// StaleAfter is the heartbeat age past which a claim stops vouching for
// its process. Generous next to repolock's twenty seconds because the
// cost profile is inverted: a lock takeover that guesses wrong wastes a
// wait, while a reap that guesses wrong destroys a live session's
// worktree. Ten minutes is far past any beat interval and far short of
// the sessions this exists to recover, which have been dead since the
// last box reboot.
const StaleAfter = 10 * time.Minute

// beatInterval is how often a claimed session rewrites heartbeat_at.
const beatInterval = 30 * time.Second

// Claim is the on-disk record of who is inside a session right now.
type Claim struct {
	Branch string `json:"branch"`
	// Machine reports that a machine walk opened this session — a bang
	// cascade, a heartbeat sweep. False means an operator
	// typed a bare stage verb; absent (no record at all) means unknown.
	// Only a true here makes a dead session reapable.
	Machine bool `json:"machine"`
	// Owner is "<host>/<pid>", repolock's shape.
	Owner string `json:"owner"`
	// PidNS is the pid namespace the claimant wrote Owner's pid from.
	// Empty reads as "the pid probe is authoritative" — see
	// repolock.SamePidNS.
	PidNS       string    `json:"pid_ns,omitempty"`
	StartedAt   time.Time `json:"started_at"`
	HeartbeatAt time.Time `json:"heartbeat_at"`
	ReleasedAt  time.Time `json:"released_at,omitzero"`
}

// ClaimPath is where a session's record lives. Under <root>/.moe, which
// carries a `*` .gitignore (repolock drops it on first acquire, and
// every session open runs under the lock), so records never dirty the
// tree.
//
// Exported because the record is machine-readable state a test — or a
// future dash surface — has legitimate reason to stage or inspect;
// writing one is deliberately not exported, since Hold is the only
// honest way to claim a session.
func ClaimPath(root, projectID, runID, docID string) string {
	return filepath.Join(root, ".moe", "claims", projectID, runID, docID+".json")
}

// Hold claims s for this process: writes the record and starts the
// heartbeat. The returned release stops the heartbeat; it does *not*
// delete the record, because a turn that ends without Close or Abandon
// is precisely the orphan the reap looks for. Close and Abandon delete.
//
// machine is the caller's own knowledge of who is driving. Reserve requires
// this initial write to succeed; later heartbeat failures only age the record.
func Hold(s *Session, machine bool) (release func(), err error) {
	host, hostErr := os.Hostname()
	if hostErr != nil {
		// An unidentifiable host is not fatal — it just makes the record
		// unreapable, since Dead requires a same-host owner.
		host = ""
	}
	now := time.Now().UTC()
	c := Claim{
		Branch:      s.Branch,
		Machine:     machine,
		Owner:       repolock.OwnerString(host),
		PidNS:       repolock.PidNamespace(),
		StartedAt:   now,
		HeartbeatAt: now,
	}
	path := ClaimPath(s.Root, s.Project, s.Run, s.Doc)
	if err := writeClaim(path, c); err != nil {
		return func() {}, err
	}
	s.claim = &c
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(beatInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				// A failed beat only ages the record; a live PID still holds it.
				_ = beatClaim(s, c)
			}
		}
	}()
	var once bool
	stopBeat := func() {
		if once {
			return
		}
		once = true
		close(stop)
		<-done
	}
	s.stopHeartbeat = stopBeat
	return stopBeat, nil
}

func beatClaim(s *Session, owner Claim) error {
	return repolock.With(s.Root, repolock.Options{Purpose: "session-beat", Budget: time.Second}, func() error {
		current, ok := ReadClaim(s.Root, s.Project, s.Run, s.Doc)
		if !ok || !sameOwner(current, owner) || !current.ReleasedAt.IsZero() {
			return nil
		}
		current.HeartbeatAt = time.Now().UTC()
		return writeClaim(ClaimPath(s.Root, s.Project, s.Run, s.Doc), current)
	})
}

// StopHeartbeat joins the heartbeat before final mutation or release.
func (s *Session) StopHeartbeat() {
	if s.stopHeartbeat != nil {
		s.stopHeartbeat()
	}
}

func sameOwner(a, b Claim) bool {
	return a.Branch == b.Branch && a.Owner == b.Owner && a.PidNS == b.PidNS && a.StartedAt.Equal(b.StartedAt)
}

// ReleaseOwnership publishes graceful relinquishment after all session mutation.
// Caller has stopped the agent and heartbeat and holds repolock. Never recreates
// a deleted claim or overwrites a replacement generation.
func ReleaseOwnership(s *Session) error {
	if s.claim == nil {
		return nil
	}
	path := ClaimPath(s.Root, s.Project, s.Run, s.Doc)
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var c Claim
	if err := json.Unmarshal(body, &c); err != nil {
		return err
	}
	if !sameOwner(c, *s.claim) {
		return fmt.Errorf("session: claim owner changed before release of %s", s.Branch)
	}
	c.ReleasedAt = time.Now().UTC()
	return writeClaim(path, c)
}

// releasedClaim is admission permission for this document, never reap authority.
func releasedClaim(c Claim) bool {
	host, err := os.Hostname()
	owner, _, ok := repolock.ParseOwner(c.Owner)
	return err == nil && ok && owner == host && repolock.SamePidNS(c.PidNS) &&
		!c.StartedAt.IsZero() && !c.HeartbeatAt.IsZero() && !c.ReleasedAt.IsZero() &&
		!c.ReleasedAt.Before(c.StartedAt) && !c.ReleasedAt.Before(c.HeartbeatAt)
}

// ReadClaim returns the decoded record, or ok=false for absent, unreadable
// or malformed claims. False means unknown ownership, not proven absence.
func ReadClaim(root, projectID, runID, docID string) (Claim, bool) {
	claim, err := readClaim(ClaimPath(root, projectID, runID, docID))
	return claim, err == nil
}

func readClaim(path string) (Claim, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return Claim{}, err
	}
	var c Claim
	if err := json.Unmarshal(body, &c); err != nil {
		return Claim{}, fmt.Errorf("session: parse claim %s: %w", path, err)
	}
	return c, nil
}

// GCClaimHeld protects rules 1–4 of run-based session GC. Only genuine
// absence or a matching, provably dead claim lifts the hold; neither alone
// authorizes deletion. Uncertain ownership must preserve the session's work.
func GCClaimHeld(root, projectID, runID, docID string, now time.Time) bool {
	info, err := os.Lstat(ClaimPath(root, projectID, runID, docID))
	if os.IsNotExist(err) {
		return false
	}
	if err != nil || !info.Mode().IsRegular() {
		return true
	}
	c, ok := ReadClaim(root, projectID, runID, docID)
	if !ok || c.Branch != BranchName(projectID, runID, docID) {
		return true
	}
	return !claimDead(c, now)
}

// clearClaim removes a session's record. Called by the clean endings;
// a missing file is success.
func clearClaim(s *Session) error {
	return removeIfPresent(ClaimPath(s.Root, s.Project, s.Run, s.Doc))
}

// Reapable reports whether s is an orphan a machine may abandon: a
// machine-marked claim for this branch whose process is provably gone.
// Every other shape — no matching claim, an operator claim, another host,
// a live pid, a fresh heartbeat — returns false. Those sessions are
// surfaced rather than touched.
func Reapable(s *Session, now time.Time) bool {
	c, ok := ReadClaim(s.Root, s.Project, s.Run, s.Doc)
	if !ok || c.Branch != s.Branch || !c.Machine {
		return false
	}
	return claimDead(c, now)
}

// Dead reports whether a session's claimant is provably gone, whoever it
// was. It tests claim death without authorizing teardown: a dead operator
// session is not claim-reapable, but it has stopped meaning "somebody is
// inside this project", which is all the heartbeat's stand-down asks.
//
// Without that split, a Ctrl-C'd `moe pulse new` — or any operator stage
// pane lost to a box reboot — leaves a branch nothing ever clears, and
// every subsequent tick reads the project occupied and stands down
// forever. Ambiguity still reads as alive here, same as everywhere else
// in this file: no matching claim, another host, an unparsable owner,
// a live pid or a fresh beat all report false and keep the project held.
//
// Takes path parts rather than a *Session because its caller holds
// branch names, not sessions: the tick enumerates refs, deliberately,
// so that an orphan branch with no worktree is still seen.
func Dead(root, projectID, runID, docID string, now time.Time) bool {
	c, ok := ReadClaim(root, projectID, runID, docID)
	if !ok || c.Branch != BranchName(projectID, runID, docID) {
		return false
	}
	return claimDead(c, now)
}

// claimDead is the shared "provably dead" core: same
// host, same pid namespace, pid gone *and* heartbeat stale.
//
// Both dead signals are required, not either. The pid probe alone
// misfires on pid reuse; the heartbeat alone misfires on a process
// stopped at a debugger or starved off the scheduler. Together they are
// the "provably dead" the operator's rule asks for.
func claimDead(c Claim, now time.Time) bool {
	host, err := os.Hostname()
	if err != nil {
		return false
	}
	owner, pid, ok := repolock.ParseOwner(c.Owner)
	if !ok || owner != host {
		// Another box's claim, or one we can't parse. We cannot probe its
		// pid, so we cannot prove it dead.
		return false
	}
	if !repolock.SamePidNS(c.PidNS) {
		// Same hostname, different pid namespace — an agent sandbox
		// reading a host claim, or the reverse. The pid number means
		// nothing here, and reaping demands proof. The claim stays
		// visible and reapable to a same-namespace reader, which is
		// where the sweep runs anyway.
		return false
	}
	if repolock.ProcessAlive(pid) {
		return false
	}
	if c.HeartbeatAt.IsZero() || now.Sub(c.HeartbeatAt) <= StaleAfter {
		return false
	}
	return true
}

func writeClaim(path string, c Claim) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("session: mkdir claim dir: %w", err)
	}
	body, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("session: marshal claim: %w", err)
	}
	// Atomic swap, so a concurrent reader never sees a half-written
	// record — the same tmp+rename discipline repolock's writer uses.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(body, '\n'), 0o644); err != nil {
		return fmt.Errorf("session: write claim: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("session: rename claim: %w", err)
	}
	return nil
}
