//go:build unix

package worktree

import "syscall"

func directoryWritable(path string) bool {
	return syscall.Access(path, 0x2) == nil
}
