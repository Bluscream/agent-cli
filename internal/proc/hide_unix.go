//go:build !windows

package proc

import "os/exec"

// Hide keeps a console program from opening a window; only Windows does that.
func Hide(*exec.Cmd) {}
