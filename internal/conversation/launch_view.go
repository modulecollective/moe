package conversation

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/modulecollective/moe/internal/git"
)

const launchDirectory = Directory + "/launches"

// LaunchView is one monitor's process-local view of committed launch
// evidence. Each poll pins HEAD once. At an unchanged HEAD it reuses the last
// successful result; after HEAD moves it compares the state blob and the
// launches tree, then rereads only the indexed records whose blobs changed,
// through the validated launch reader at that revision. Every cached entry is
// keyed by its content, so reuse never hides newer evidence, and a failed
// poll leaves the previous view in place for a retry from fresh evidence.
//
// A LaunchView is not safe for concurrent use.
type LaunchView struct {
	Root string

	ready     bool
	head      string
	stateBlob string
	tree      string
	state     State
	blobs     map[string]string // launch file name -> blob at tree
	records   map[string]LaunchRecord
}

// LaunchRecord is one indexed launch at the polled revision. Blob names its
// committed content: a different blob is different evidence.
type LaunchRecord struct {
	Launch Launch
	Blob   string
}

// LaunchPoll is every indexed launch at Head, in index order.
type LaunchPoll struct {
	Head    string
	Records []LaunchRecord
}

// Poll returns the committed launches at the current HEAD. The index may only
// grow and the conversation identity may only be assigned once while the view
// lives; either change is refused as an error.
func (v *LaunchView) Poll() (LaunchPoll, error) {
	head, err := git.HEAD(v.Root)
	if err != nil {
		unborn, unbornErr := git.UnbornHEAD(v.Root)
		if unbornErr != nil || !unborn {
			return LaunchPoll{}, err
		}
		head = ""
	}
	if v.ready && head == v.head {
		return v.result(), nil
	}
	stateBlob, tree := "", ""
	if head != "" {
		out, err := git.Output(v.Root, "ls-tree", "-z", head, "--", statePath, launchDirectory)
		if err != nil {
			return LaunchPoll{}, err
		}
		entries, err := treeEntries(out)
		if err != nil {
			return LaunchPoll{}, err
		}
		for _, e := range entries {
			switch {
			case e.path == statePath && e.kind == "blob":
				stateBlob = e.oid
			case e.path == launchDirectory && e.kind == "tree":
				tree = e.oid
			default:
				return LaunchPoll{}, fmt.Errorf("%w: %s is a %s", errMalformed, e.path, e.kind)
			}
		}
	}
	state := State{Version: Version, NextAcceptance: 1}
	switch {
	case stateBlob == "":
	case v.ready && stateBlob == v.stateBlob:
		state = v.state
	default:
		body, err := git.Output(v.Root, "cat-file", "blob", stateBlob)
		if err != nil {
			return LaunchPoll{}, err
		}
		if err := decode([]byte(body), &state); err != nil {
			return LaunchPoll{}, fmt.Errorf("%w: state: %v", errMalformed, err)
		}
		if err := state.validate(); err != nil {
			return LaunchPoll{}, err
		}
	}
	if v.ready {
		if len(state.Launches) < len(v.state.Launches) {
			return LaunchPoll{}, errors.New("conversation: launch index shrank during service lifetime")
		}
		if v.state.ID != "" && state.ID != v.state.ID {
			return LaunchPoll{}, fmt.Errorf("%w: conversation identity changed during service lifetime", ErrConflict)
		}
	}
	blobs := v.blobs
	if !v.ready || tree != v.tree {
		blobs = map[string]string{}
		if tree != "" {
			out, err := git.Output(v.Root, "ls-tree", "-z", tree)
			if err != nil {
				return LaunchPoll{}, err
			}
			entries, err := treeEntries(out)
			if err != nil {
				return LaunchPoll{}, err
			}
			for _, e := range entries {
				if e.kind == "blob" {
					blobs[e.path] = e.oid
				}
			}
		}
	}
	records := make(map[string]LaunchRecord, len(state.Launches))
	for _, id := range state.Launches {
		blob := blobs[id+".json"]
		if blob == "" {
			return LaunchPoll{}, fmt.Errorf("%w: indexed launch %s has no record", ErrNotFound, id)
		}
		record, cached := v.records[id]
		if !cached || record.Blob != blob {
			l, err := readLaunch(v.Root, head, id)
			if err != nil {
				return LaunchPoll{}, err
			}
			record = LaunchRecord{Launch: l, Blob: blob}
		}
		if record.Launch.Origin.Conversation != state.ID {
			return LaunchPoll{}, ErrConflict
		}
		records[id] = record
	}
	v.ready, v.head, v.stateBlob, v.tree = true, head, stateBlob, tree
	v.state, v.blobs, v.records = state, blobs, records
	return v.result(), nil
}

func (v *LaunchView) result() LaunchPoll {
	poll := LaunchPoll{Head: v.head, Records: make([]LaunchRecord, 0, len(v.state.Launches))}
	for _, id := range v.state.Launches {
		poll.Records = append(poll.Records, v.records[id])
	}
	return poll
}

type treeEntry struct{ kind, oid, path string }

// treeEntries parses `git ls-tree -z`: "<mode> <type> <oid>\t<path>\0".
func treeEntries(out string) ([]treeEntry, error) {
	var entries []treeEntry
	for line := range strings.SplitSeq(out, "\x00") {
		if line == "" {
			continue
		}
		meta, path, ok := strings.Cut(line, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || path == "" {
			return nil, fmt.Errorf("conversation: unreadable tree entry %q", line)
		}
		entries = append(entries, treeEntry{kind: fields[1], oid: fields[2], path: path})
	}
	return slices.Clip(entries), nil
}
