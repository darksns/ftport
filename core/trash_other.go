//go:build !darwin

package core

import "os"

// MoveToTrash deletes p: outside macOS there is no Trash to use.
func MoveToTrash(p string) error { return os.RemoveAll(p) }
