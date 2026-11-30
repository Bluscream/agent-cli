//go:build windows

package proc

import (
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	pollInterval = 500 * time.Millisecond
	pollAttempts = 6

	// Process creation flags (winbase.h): no console, own process group.
	createNewProcessGroup = 0x00000200
	detachedProcess       = 0x00000008
)

// matchScript lists the PIDs of the current user's processes whose command
// line matches the regular expression in $env:AI_PROC_PATTERN, the Windows
// counterpart of `pgrep -u $UID -f`. The pattern travels in the environment
// so it is never spliced into the script text.
const matchScript = `$me = [Security.Principal.WindowsIdentity]::GetCurrent().Name
Get-CimInstance Win32_Process | Where-Object {
  $_.CommandLine -and $_.CommandLine -match $env:AI_PROC_PATTERN -and $_.ProcessId -ne $PID -and
  ((Invoke-CimMethod -InputObject $_ -MethodName GetOwner -ErrorAction SilentlyContinue) |
    ForEach-Object { "$($_.Domain)\$($_.User)" }) -eq $me
} | ForEach-Object { $_.ProcessId }`

func matching(pattern string) []string {
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", matchScript)
	cmd.Env = append(cmd.Environ(), "AI_PROC_PATTERN="+pattern)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}

// Running reports whether the current user has a process whose command line
// matches pattern.
func Running(pattern string) bool { return len(matching(pattern)) > 0 }

// Stop asks matching processes to close (taskkill without /F sends WM_CLOSE),
// then forces them, and reports whether they are gone.
func Stop(pattern string) bool {
	for _, force := range []bool{false, true} {
		for _, pid := range matching(pattern) {
			args := []string{"/PID", pid, "/T"}
			if force {
				args = append(args, "/F")
			}
			// Exit status is not useful: the process may already be gone.
			_ = exec.Command("taskkill", args...).Run()
		}
		for range pollAttempts {
			time.Sleep(pollInterval)
			if !Running(pattern) {
				return true
			}
		}
	}
	return !Running(pattern)
}

// Detach starts cmd without a console in its own process group so it
// outlives the CLI.
func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup | detachedProcess}
}
