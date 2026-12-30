package run

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/trailers"
)

// trailer is one unfolded trailer line of a journal commit, key and value
// trimmed.
type trailer struct {
	Key, Value string
}

// JournalCommit is one commit reachable from HEAD as the commit log holds
// it: SHA, committer time and every trailer in message order.
type JournalCommit struct {
	SHA      string
	When     time.Time
	Trailers []trailer

	// parsed is the commit as the journal index folds it, nil when the
	// commit carries none of the trailers the index reads. parseErr is a
	// malformed trailer on such a commit; it fails the fold, not the log.
	parsed   *journalCommit
	parseErr error
}

// Has reports whether any trailer line is exactly key: value — the
// commit-side equivalent of a `git log --grep` on trailers.GrepPattern.
func (c *JournalCommit) Has(key, value string) bool {
	for _, t := range c.Trailers {
		if t.Key == key && t.Value == value {
			return true
		}
	}
	return false
}

// Values returns every value of key, in message order.
func (c *JournalCommit) Values(key string) []string {
	var out []string
	for _, t := range c.Trailers {
		if t.Key == key {
			out = append(out, t.Value)
		}
	}
	return out
}

// JournalCommits returns every commit reachable from the root's HEAD,
// newest first in topological order, so each commit precedes its
// ancestors. An unborn branch is an empty journal.
//
// The list is held per root and advanced when HEAD moves: a new HEAD that
// descends from the recorded one costs a read of old..new, anything else
// (a rebase, a reset) costs one full walk. **The returned slice is shared
// between callers and must be treated as read-only.**
func JournalCommits(root string) ([]JournalCommit, error) {
	l, err := currentLog(root)
	if err != nil {
		return nil, err
	}
	return l.commits, nil
}

// JournalSnapshot returns the log and index from the same committed revision.
// An index error can accompany the facts read from the remaining receipts.
func JournalSnapshot(root string) (string, []JournalCommit, *JournalIndex, error) {
	l, err := currentLog(root)
	if err != nil {
		return "", nil, nil, err
	}
	idx, err := l.index()
	return l.head, l.commits, idx, err
}

// commitLog is one root's commit list at head, with the journal index
// folded from it on first request. A log is never modified once built:
// an advance builds a new one, so a holder of the old list keeps a
// consistent snapshot.
type commitLog struct {
	head    string
	commits []JournalCommit

	once   sync.Once
	idx    *JournalIndex
	idxErr error
}

func (l *commitLog) index() (*JournalIndex, error) {
	l.once.Do(func() { l.idx, l.idxErr = foldJournalIndex(l.commits) })
	return l.idx, l.idxErr
}

// logMemo holds the latest commit log per bureaucracy root. Keyed by root
// with HEAD inside the value, so an advance replaces the entry and a
// process holds one live list per root.
//
// The lock is held across an advance or a walk, so concurrent requests
// after a commit cost one read; the loser waits it out rather than
// repeating it.
var logMemo struct {
	sync.Mutex
	entries map[string]*commitLog
}

// currentLog returns the root's commit log at its current HEAD. A HEAD
// that can't be read is not recorded: an unborn branch answers an empty
// log, and any other failure walks "HEAD" uncached so its error surfaces
// as the walk's.
func currentLog(root string) (*commitLog, error) {
	head, err := git.HEAD(root)
	if err != nil {
		unborn, err := git.UnbornHEAD(root)
		if err != nil {
			return nil, err
		}
		if unborn {
			return &commitLog{}, nil
		}
		commits, err := readCommits(root, "HEAD")
		if err != nil {
			return nil, err
		}
		l := &commitLog{commits: commits}
		if len(commits) > 0 {
			l.head = commits[0].SHA
		}
		return l, nil
	}
	logMemo.Lock()
	defer logMemo.Unlock()
	prev := logMemo.entries[root]
	if prev != nil && prev.head == head {
		return prev, nil
	}
	var commits []JournalCommit
	if prev != nil && git.Probe(root, "merge-base", "--is-ancestor", prev.head, head) {
		// No commit in old..new is an ancestor of one already recorded,
		// so the range, in its own topological order, goes in front.
		fresh, err := readCommits(root, prev.head+".."+head)
		if err != nil {
			return nil, err
		}
		commits = make([]JournalCommit, 0, len(fresh)+len(prev.commits))
		commits = append(append(commits, fresh...), prev.commits...)
	} else {
		if commits, err = readCommits(root, head); err != nil {
			return nil, err
		}
	}
	l := &commitLog{head: head, commits: commits}
	if logMemo.entries == nil {
		logMemo.entries = make(map[string]*commitLog, 1)
	}
	logMemo.entries[root] = l
	return l, nil
}

// readCommits reads every commit in rev (a head or an old..new range),
// newest first in topological order.
func readCommits(root, rev string) ([]JournalCommit, error) {
	out, err := git.OutputLocal(root,
		"log", "--topo-order",
		"--format=%H%x00%ct%x00%(trailers:only,unfold)%x1e", rev,
	)
	if err != nil {
		return nil, fmt.Errorf("run: git log: %w", err)
	}
	var commits []JournalCommit
	for record := range strings.SplitSeq(out, "\x1e") {
		record = strings.TrimLeft(record, "\n")
		if record == "" {
			continue
		}
		rev, rest, _ := strings.Cut(record, "\x00")
		stamp, body, ok := strings.Cut(rest, "\x00")
		if !ok {
			continue
		}
		epoch, err := strconv.ParseInt(stamp, 10, 64)
		if err != nil {
			continue
		}
		c := JournalCommit{SHA: rev, When: time.Unix(epoch, 0).UTC()}
		for line := range strings.SplitSeq(body, "\n") {
			// No trailer key contains a colon, so the text before a
			// line's first colon is exactly its key.
			key, v, ok := strings.Cut(strings.TrimSpace(line), ":")
			if !ok {
				continue
			}
			c.Trailers = append(c.Trailers, trailer{Key: key, Value: strings.TrimSpace(v)})
		}
		if indexedCommit(c.Trailers) {
			parsed, err := parseJournalCommit(c.SHA, c.When, c.Trailers)
			if err != nil {
				c.parseErr = err
			} else {
				c.parsed = &parsed
			}
		}
		commits = append(commits, c)
	}
	return commits, nil
}

// indexedCommit reports whether the journal index reads the commit: it
// names a run, a chore, a quota retry or a docket change.
func indexedCommit(ts []trailer) bool {
	for _, t := range ts {
		switch {
		case t.Key == "MoE-Run", t.Key == "MoE-Quota-Retry",
			t.Key == trailers.DocketAdded, t.Key == trailers.DocketRemoved,
			strings.HasPrefix(t.Key, "MoE-Chore"):
			return true
		}
	}
	return false
}
