//go:build windows

package desktop

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// passDebugPipe hands the pipe ends to the browser. Windows has no numbered
// fds, so Chromium takes the inherited handle values as a flag.
func passDebugPipe(cmd *exec.Cmd, in, out *os.File) error {
	handles := []syscall.Handle{syscall.Handle(in.Fd()), syscall.Handle(out.Fd())}
	for _, h := range handles {
		if err := syscall.SetHandleInformation(h, syscall.HANDLE_FLAG_INHERIT, syscall.HANDLE_FLAG_INHERIT); err != nil {
			return err
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{AdditionalInheritedHandles: handles}
	// Before the URL: Chromium ignores flags it finds after one on some builds.
	flag := fmt.Sprintf("--remote-debugging-io-pipes=%d,%d", handles[0], handles[1])
	cmd.Args = append(cmd.Args[:1:1], append([]string{flag}, cmd.Args[1:]...)...)
	return nil
}
