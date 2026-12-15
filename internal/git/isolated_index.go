package git

import "errors"

// indexSettlementError means a discovery command could not establish or
// settle exclusive ownership of the live worktree index. A caller must
// stop before retrying the pull or trying to abort a rebase.
type indexSettlementError struct{ error }

func (e *indexSettlementError) Unwrap() error { return e.error }

// IsIndexSettlementError reports whether the index needs manual inspection.
func IsIndexSettlementError(err error) bool {
	_, ok := errors.AsType[*indexSettlementError](err)
	return ok
}
