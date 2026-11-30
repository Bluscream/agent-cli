// Package proc stops and starts the desktop applications whose state this tool
// edits. Both providers need the same escalation and the same detached launch,
// and when it was written twice only one copy got scoped to the current user.
package proc

import (
	"fmt"
	"os"
	"os/exec"
)

// Launch starts the first of candidates that exists, falling back to the given
// names on PATH, detached from this process so it outlives the CLI. env entries
// are added to the inherited environment.
func Launch(what string, candidates, pathNames []string, env ...string) error {
	path := Find(candidates, pathNames)
	if path == "" {
		return fmt.Errorf("%s executable not found", what)
	}
	cmd := exec.Command(path)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	Detach(cmd)
	return cmd.Start()
}

// Find resolves an executable: explicit paths first so a locally installed
// build wins, then PATH.
func Find(candidates, pathNames []string) string {
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	for _, n := range pathNames {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}
