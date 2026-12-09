package core

import "golang.org/x/sys/unix"

// caseInsensitive reports whether names in dir are compared regardless of
// case, as on a default macOS volume (APFS, HFS+): there "Logo.PNG" and
// "logo.png" are the same file.
func caseInsensitive(dir string) bool {
	const pcCaseSensitive = 11 // _PC_CASE_SENSITIVE in <sys/unistd.h>
	v, err := unix.Pathconf(dir, pcCaseSensitive)
	return err == nil && v == 0
}
