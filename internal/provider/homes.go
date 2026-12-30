package provider

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// AgentHomes returns an agent's config directories under home: base itself
// (".claude", ".codex"), present or not, followed by every sibling named
// base_<profile>. Several logins of one agent live side by side that way
// (CLAUDE_CONFIG_DIR=~/.claude_work, CODEX_HOME=~/.codex_work), each with
// transcripts of its own.
//
// A name with a further dot (".claude_work.bak") is a copy, not a home. Two
// names for one directory are returned once, so no transcript is read twice.
func AgentHomes(home, base string) []string {
	homes := []string{filepath.Join(home, base)}
	entries, err := os.ReadDir(home)
	if err != nil {
		return homes
	}
	seen := map[string]bool{resolved(homes[0]): true}
	for _, entry := range entries {
		profile, ok := strings.CutPrefix(entry.Name(), base+"_")
		if !ok || profile == "" || strings.Contains(profile, ".") {
			continue
		}
		dir := filepath.Join(home, entry.Name())
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() || seen[resolved(dir)] {
			continue
		}
		seen[resolved(dir)] = true
		homes = append(homes, dir)
	}
	return homes
}

// resolved follows links, or returns the path as it is when it cannot.
func resolved(path string) string {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		return target
	}
	return path
}

// AppConfigDir is where desktop applications keep their data: %APPDATA% on
// Windows, ~/.config elsewhere.
func AppConfigDir(home string) string {
	if runtime.GOOS == "windows" {
		if dir := os.Getenv("APPDATA"); dir != "" {
			return dir
		}
		return filepath.Join(home, "AppData", "Roaming")
	}
	return filepath.Join(home, ".config")
}
