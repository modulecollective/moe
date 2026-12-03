package project

// ValidID reports whether id can name a project. Registered ids derive from
// repository URLs under idPattern, which cannot start with an underscore,
// so a leftover root directory (projects/_cabinet, retired) never reads as
// a project.
func ValidID(id string) bool {
	return idPattern.MatchString(id)
}
