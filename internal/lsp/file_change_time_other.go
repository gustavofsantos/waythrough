//go:build !linux && !darwin

package lsp

import "io/fs"

// changeNanoseconds is always 0 where no release is built, which leaves the
// size and the modification time to tell a change.
func changeNanoseconds(fs.FileInfo) int64 { return 0 }
