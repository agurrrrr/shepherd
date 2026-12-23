//go:build !unix

package worktree

import "os"

func directoryWritable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
