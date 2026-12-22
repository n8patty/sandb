//go:build !(darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd || windows)

package storage

import "os"

// lockFile does nothing: this platform has no whole-file lock in the standard library.
func lockFile(*os.File) error { return nil }
