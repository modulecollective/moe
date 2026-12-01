// Package refusal marks errors from guards that declined a requested effect.
package refusal

type rejection struct{ cause error }

func (e *rejection) Error() string { return e.cause.Error() }
func (e *rejection) Unwrap() error { return e.cause }

// Mark records that a guard declined the requested effect.
func Mark(err error) error {
	return &rejection{cause: err}
}

// Is reports whether every independent cause was marked as a refusal.
// Contextual wrapping and joins preserve that decision.
func Is(err error) bool {
	switch e := err.(type) {
	case *rejection:
		return true
	case interface{ Unwrap() []error }:
		causes := e.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !Is(cause) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return Is(e.Unwrap())
	default:
		return false
	}
}
