//go:build !darwin

package core

// caseInsensitive reports whether names in dir are compared regardless of
// case; other systems are assumed case-sensitive.
func caseInsensitive(dir string) bool { return false }
