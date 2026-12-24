package lsp

import (
	"io/fs"
	"syscall"
)

// changeNanoseconds is when the file system last recorded a change to the
// file. Programs can set the modification time back, but not this.
func changeNanoseconds(info fs.FileInfo) int64 {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return stat.Ctimespec.Nano()
	}
	return 0
}
