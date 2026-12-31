//go:build windows

package proc

import (
	"os/exec"
	"syscall"
)

// createNoWindow is CREATE_NO_WINDOW (winbase.h).
const createNoWindow = 0x08000000

// Hide keeps a console program from opening a window when this process has no
// console to share, as in a background task.
func Hide(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
}
