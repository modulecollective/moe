// Package trailers renders the canonical MoE-* commit-trailer block.
//
// The bureaucracy is branchless: per-run scoping is reconstructed by
// grepping commit trailers (MoE-Run, MoE-Document, MoE-Session, …)
// out of git history. Every harness commit that wants to be findable
// carries a block of these. Block centralises the names, the order,
// and the rendering, so a new emit site cannot silently drift on
// capitalisation or sequence.
//
// Field declaration order matches render order — readers see the
// canonical sequence in one place, callers fill what applies and
// leave the rest zero. Empty fields elide.
package trailers

import (
	"regexp"
	"strings"
)

// GrepPattern returns an anchored `git log --grep` pattern matching
// exactly `<key>: <value>` as a full commit-message line — `^`/`$`
// bracket the line so a run slug can't match as a prefix of a longer
// slug (run `auth` no longer satisfies run `auth-2`) or as a substring
// of another trailer.
//
// Caveat, load-bearing: `git log --grep` is POSIX basic regular
// expressions (BRE); regexp.QuoteMeta escapes for Go's RE2. For today's
// `[a-z0-9-]` slugs and IDs the two agree (nothing in that class is a
// BRE metacharacter, so QuoteMeta is a no-op), but QuoteMeta is *not* a
// correct BRE escaper for arbitrary values — e.g. GNU BRE reads `\+` as
// one-or-more. Slug/ID validation upstream remains the real guard; the
// escape here is belt-and-suspenders against a future looser validator.
func GrepPattern(key, value string) string {
	return "^" + key + ": " + regexp.QuoteMeta(value) + "$"
}

// MoE-Kind values.
const (
	KindOpen       = "open"
	KindTurn       = "turn"
	KindAdvance    = "advance"
	KindDiagnostic = "diagnostic"
	KindChoreAdopt = "chore-adopt"
	// KindBookkeeping marks a commit moe lands as the consequence of a
	// turn or a request rather than as anyone's decision: harvest and
	// its progress commits, input delivery and carry, conversation
	// launch receipts, run-control settlements. The journal index does
	// not count it as an operator touch, so it never releases a gate
	// park or a reap hold.
	KindBookkeeping = "bookkeeping"
	// KindHeld marks the operator's own act that is deliberately inert
	// until a later one releases it: saving, editing or withdrawing a
	// held canvas comment. Like bookkeeping it is not an operator touch,
	// so a saved comment releases no gate park; the send that releases
	// the hold is an ordinary operator commit and does.
	KindHeld = "held"
)

// Docket membership trailers repeat once per qualified entry that joined or left.
const (
	DocketAdded   = "MoE-Docket-Added"
	DocketRemoved = "MoE-Docket-Removed"
)

// Block is the typed shape of the MoE-* trailer block. Each field
// maps to one trailer; zero-value fields elide. String() renders the
// non-empty fields in canonical order, one per line, each terminated
// with '\n', so `subject + "\n\n" + block.String()` yields a commit
// message ending in '\n'.
type Block struct {
	// Conversation marks original chat checkpoints without implying a stage turn.
	Conversation           string
	ConversationTurn       string
	ConversationAction     string
	ConversationMessage    string
	ConversationArguments  string
	ConversationTarget     string
	ConversationCheckpoint string
	ConversationRecovery   string
	ConversationLaunch     string
	Run                    string
	Project                string
	Workflow               string
	Document               string
	// Kind distinguishes journal events that the other trailers cannot.
	// Readers classify by the Kind* constants. Other commits leave it
	// empty until a reader needs their kind. A run-scoped commit with
	// no Kind and no Consent reads as the operator's touch; a new emit
	// site that writes bookkeeping rather than an operator's act owes
	// KindBookkeeping (see Consent for the matching duty).
	Kind    string
	Session string
	// TimedOut carries the headless cap that fired (e.g. "3h0m0s") on
	// the turn commit of a stage killed by headlessTurnTimeout. Set
	// only on that rare commit; absence means the turn ended some other
	// way, not that it finished cleanly. The value is the cap rather
	// than a bare "true" because the question it answers is "which cap
	// was in force when this got cut?" — the input to the next resize.
	//
	// A timed-out turn's transcript stops mid-thought and the next
	// drive of the stage overwrites the on-disk copy, so this trailer
	// is the only durable marker that the ending was a kill.
	TimedOut string
	PR       string
	// PRHead is the branch tip a PR-route push shipped. The first push
	// carries it beside PR; a later push that moved the head writes it
	// alone. The heartbeat merges only this commit.
	PRHead string
	// CIRepair is the JSON claim for a bounded same-PR CI repair.
	CIRepair     string
	CIRepairPark string
	QuotaRetry   string
	Merged       string
	Closed       string
	PromotedTo   string
	FromRun      string
	// FollowupKey identifies a tagged extraction across retries.
	FollowupKey   string
	Idea          string
	IdeaMovedFrom string
	ReopenOf      string
	// SpawnedBy carries the qualified "<project>/<slug>" of the run that
	// machine-opened this run. Qualified so the edge can name a foreign spawner for
	// cross-project coordination. The general run-lineage edge, mirrored
	// into Metadata.SpawnedBy / the journal index's SpawnedBy map.
	SpawnedBy string
	// Consent records that a *machine* turn made this commit, and the
	// ride-mode consent level it ran under: "none", "static" or
	// "dynamic". Presence is the machine marker; the value is the
	// consent. "none" therefore means "a machine turn with no ride in
	// flight" — a `!` single step — *not*
	// "no consent given". An absent trailer means either an operator
	// action or a commit written before the trailer landed; readers
	// must not read absence as "operator" for history.
	//
	// "Presence is the machine marker" is a claim about coverage, and
	// the emit sites are what make it true: every journal commit package
	// cli writes while a machine walk is in flight stamps this, through
	// the one walkConsent() call each site shares. The heartbeat's
	// sweep-exit walk reads that coverage directly — a machine commit
	// that lands unstamped reads as the operator's and costs a
	// redundant sweep — so a new emit site owes the stamp. Consent
	// alone does not cover an operator-typed turn's bookkeeping; that
	// duty is Kind's (KindBookkeeping).
	Consent string
	Chore   string
	// InputAdded, InputAsked, InputAnswered, InputEdited and
	// InputWithdrawn name "<project>/<run>#<id>". InputDelivered names
	// "<project>/<run>#<ids> <doc>", with comma-joined IDs for entries
	// consumed by the same turn; InputSent and InputReplied name
	// "<project>/<run>#<ids>" the same way. Each operation has its own
	// commit.
	InputAdded     string
	InputAsked     string
	InputAnswered  string
	InputEdited    string
	InputWithdrawn string
	InputSent      string
	InputReplied   string
	InputCarried   string
	InputDelivered string
	// ChoreSkipped carries "<project>/<chore>" on the empty commit
	// written by `moe chore skip`. Its commit time records that the
	// chore is satisfied as of the skip, folding into the value the
	// due reasons compare against exactly as a completed run would.
	ChoreSkipped string
	// ChoreTouched repeats once per chore whose trigger matched the
	// target-repo change landed by this terminal transition. Values are
	// "<project>/<chore>".
	ChoreTouched               []string
	DocketAdded, DocketRemoved []string
}

// String renders the block. Empty fields are skipped; field
// declaration order is the canonical wire order.
func (b Block) String() string {
	var sb strings.Builder
	write(&sb, "MoE-Conversation", b.Conversation)
	write(&sb, "MoE-Conversation-Turn", b.ConversationTurn)
	write(&sb, "MoE-Conversation-Action", b.ConversationAction)
	write(&sb, "MoE-Conversation-Message", b.ConversationMessage)
	write(&sb, "MoE-Conversation-Arguments", b.ConversationArguments)
	write(&sb, "MoE-Conversation-Target", b.ConversationTarget)
	write(&sb, "MoE-Conversation-Checkpoint", b.ConversationCheckpoint)
	write(&sb, "MoE-Conversation-Recovery", b.ConversationRecovery)
	write(&sb, "MoE-Conversation-Launch", b.ConversationLaunch)
	write(&sb, "MoE-Run", b.Run)
	write(&sb, "MoE-Project", b.Project)
	write(&sb, "MoE-Workflow", b.Workflow)
	write(&sb, "MoE-Document", b.Document)
	write(&sb, "MoE-Kind", b.Kind)
	write(&sb, "MoE-Session", b.Session)
	write(&sb, "MoE-Timed-Out", b.TimedOut)
	write(&sb, "MoE-PR", b.PR)
	write(&sb, "MoE-PR-Head", b.PRHead)
	write(&sb, "MoE-CI-Repair", b.CIRepair)
	write(&sb, "MoE-CI-Repair-Park", b.CIRepairPark)
	write(&sb, "MoE-Quota-Retry", b.QuotaRetry)
	write(&sb, "MoE-Merged", b.Merged)
	write(&sb, "MoE-Closed", b.Closed)
	write(&sb, "MoE-Promoted-To", b.PromotedTo)
	write(&sb, "MoE-From-Run", b.FromRun)
	write(&sb, "MoE-Followup-Key", b.FollowupKey)
	write(&sb, "MoE-Idea", b.Idea)
	write(&sb, "MoE-Idea-Moved-From", b.IdeaMovedFrom)
	write(&sb, "MoE-Reopen-Of", b.ReopenOf)
	write(&sb, "MoE-Spawned-By", b.SpawnedBy)
	write(&sb, "MoE-Consent", b.Consent)
	write(&sb, "MoE-Chore", b.Chore)
	write(&sb, "MoE-Chore-Skipped", b.ChoreSkipped)
	write(&sb, "MoE-Input-Added", b.InputAdded)
	write(&sb, "MoE-Input-Asked", b.InputAsked)
	write(&sb, "MoE-Input-Answered", b.InputAnswered)
	write(&sb, "MoE-Input-Edited", b.InputEdited)
	write(&sb, "MoE-Input-Withdrawn", b.InputWithdrawn)
	write(&sb, "MoE-Input-Sent", b.InputSent)
	write(&sb, "MoE-Input-Replied", b.InputReplied)
	write(&sb, "MoE-Input-Carried", b.InputCarried)
	write(&sb, "MoE-Input-Delivered", b.InputDelivered)
	for _, v := range b.ChoreTouched {
		write(&sb, "MoE-Chore-Touched", v)
	}
	for _, v := range b.DocketAdded {
		write(&sb, DocketAdded, v)
	}
	for _, v := range b.DocketRemoved {
		write(&sb, DocketRemoved, v)
	}
	return sb.String()
}

func write(sb *strings.Builder, key, val string) {
	if val == "" {
		return
	}
	sb.WriteString(key)
	sb.WriteString(": ")
	sb.WriteString(val)
	sb.WriteByte('\n')
}
