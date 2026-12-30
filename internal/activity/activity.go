// Package activity defines the read model shared by the project timeline
// and the command that looks up published source boundaries.
package activity

import (
	"time"

	"github.com/modulecollective/moe/internal/chore"
)

const (
	All     = "all"
	MoE     = "moe"
	Outside = "outside"
)

func ValidSource(s string) bool { return s == All || s == MoE || s == Outside }

type Range struct {
	From     string `json:"from"`
	To       string `json:"to"`
	FromDate string `json:"from_date"`
	ToDate   string `json:"to_date"`
}

type Entry struct {
	Run         string    `json:"run"`
	Slug        string    `json:"-"`
	Source      string    `json:"source"`
	Published   time.Time `json:"published"`
	Publication string    `json:"publication_revision"`
	Landing     string    `json:"landing,omitempty"`
	Range       *Range    `json:"range,omitempty"`
	Canvas      string    `json:"canvas"`
	Title       string    `json:"title,omitempty"`
	Body        string    `json:"-"`
	Quiet       bool      `json:"quiet,omitempty"`
}

type Query struct {
	Project, Source, Before string
	PageSize                int
}

type Result struct {
	Revision                string        `json:"revision"`
	Branch                  string        `json:"default_branch"`
	Remote                  string        `json:"-"`
	Entries                 []Entry       `json:"entries"`
	Problems                []string      `json:"problems,omitempty"`
	Chores                  []chore.State `json:"-"`
	ChoreSettingsIncomplete bool          `json:"-"`
	OpenRuns                []string      `json:"-"`
	OutsideIncomplete       bool          `json:"outside_history_incomplete,omitempty"`
	BoundaryUnclear         bool          `json:"-"`
	HasOutside              bool          `json:"-"`
	Next                    string        `json:"-"`
	Stale                   bool          `json:"-"`
}
