package claude

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"agentcli.local/ai/internal/provider"
)

func writeExtraTranscript(t *testing.T, dir, session string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, session+".jsonl")
	line := `{"type":"user","message":{"role":"user","content":"hello ` + session + `"}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExtraProjectsDirsAreListedAndRooted(t *testing.T) {
	home := t.TempDir()
	extraA := filepath.Join(t.TempDir(), "projects")
	extraB := filepath.Join(t.TempDir(), "projects")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv(EnvExtraProjects, extraA+string(os.PathListSeparator)+" "+string(os.PathListSeparator)+extraB)

	writeExtraTranscript(t, filepath.Join(home, ".claude/projects/-tmp"), "home-session")
	// The same workspace directory name in two roots must not hide either one.
	writeExtraTranscript(t, filepath.Join(extraA, "-tmp"), "extra-a-session")
	pathB := writeExtraTranscript(t, filepath.Join(extraB, "-work"), "extra-b-session")

	summaries, err := New().ListConversations(provider.HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range summaries {
		ids = append(ids, s.ID)
	}
	sort.Strings(ids)
	want := []string{"extra-a-session", "extra-b-session", "home-session"}
	if len(ids) != len(want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids = %v, want %v", ids, want)
		}
	}

	if got := findTranscript("extra-b-session"); got != pathB {
		t.Fatalf("findTranscript = %q, want %q", got, pathB)
	}

	roots := New().TranscriptRoots()
	for _, dir := range []string{filepath.Join(home, ".claude/projects"), extraA, extraB} {
		found := false
		for _, root := range roots {
			found = found || root == dir
		}
		if !found {
			t.Fatalf("TranscriptRoots %v lacks %s", roots, dir)
		}
	}

	// A second listing reuses the summary cache for every root: nothing is
	// pruned between directories.
	again, err := New().ListConversations(provider.HistoryOptions{})
	if err != nil || len(again) != len(want) {
		t.Fatalf("second listing: %d %v", len(again), err)
	}
}

func TestExtraProjectsUnsetIsHomeOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(EnvExtraProjects, "")
	dirs := projectsDirs(home)
	if len(dirs) != 1 || dirs[0] != filepath.Join(home, ".claude/projects") {
		t.Fatalf("projectsDirs = %v", dirs)
	}
}

func TestSiblingHomesAreReadAndTheNewestCopyWins(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	cpaProjects := filepath.Join(home, ".claude_cpa/projects")
	// Naming a discovered directory again must not list it twice.
	t.Setenv(EnvExtraProjects, cpaProjects)

	current := writeExtraTranscript(t, filepath.Join(home, ".claude/projects/-tmp"), "shared")
	stale := writeExtraTranscript(t, filepath.Join(cpaProjects, "-tmp"), "shared")
	writeExtraTranscript(t, filepath.Join(cpaProjects, "-tmp"), "only-cpa")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	if dirs := projectsDirs(home); len(dirs) != 2 || dirs[1] != cpaProjects {
		t.Fatalf("projectsDirs = %v", dirs)
	}
	summaries, err := New().ListConversations(provider.HistoryOptions{})
	if err != nil || len(summaries) != 2 {
		t.Fatalf("summaries = %+v, %v", summaries, err)
	}
	for _, s := range summaries {
		if s.ID == "shared" && s.TranscriptPath != current {
			t.Fatalf("shared listed from %s, want %s", s.TranscriptPath, current)
		}
	}
}
