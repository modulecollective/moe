package cli

import "strings"

// htmlBetween returns body from the first start to the next end after it,
// or "" when start is absent: a web assertion scoped to one row or section.
func htmlBetween(body, start, end string) string {
	i := strings.Index(body, start)
	if i < 0 {
		return ""
	}
	rest := body[i:]
	if j := strings.Index(rest, end); j >= 0 {
		return rest[:j]
	}
	return rest
}
