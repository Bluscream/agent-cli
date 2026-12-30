package provider

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestAgentHomesFindsEveryProfileOnce(t *testing.T) {
	home := t.TempDir()
	for _, dir := range []string{".codex", ".codex_cpa", ".codex_alt", ".codex_cpa.bak", ".codex_", ".codexother", ".claude_cpa"} {
		if err := os.Mkdir(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, ".codex_file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// A second name for a home already listed must not list it again.
	if err := os.Symlink(filepath.Join(home, ".codex"), filepath.Join(home, ".codex_link")); err != nil {
		t.Fatal(err)
	}

	want := []string{filepath.Join(home, ".codex"), filepath.Join(home, ".codex_alt"), filepath.Join(home, ".codex_cpa")}
	if got := AgentHomes(home, ".codex"); !slices.Equal(got, want) {
		t.Fatalf("AgentHomes = %v, want %v", got, want)
	}
}

func TestAgentHomesWithoutAny(t *testing.T) {
	home := t.TempDir()
	want := []string{filepath.Join(home, ".claude")}
	if got := AgentHomes(home, ".claude"); !slices.Equal(got, want) {
		t.Fatalf("AgentHomes = %v, want %v", got, want)
	}
}
