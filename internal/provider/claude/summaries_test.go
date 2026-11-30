package claude

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentcli.local/ai/internal/provider"
)

func writeTranscript(t *testing.T, path, title string) {
	t.Helper()
	line := `{"type":"user","cwd":"/tmp/p","timestamp":"2026-09-27T04:00:00Z","message":{"role":"user","content":"` + title + `"}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
}

func listTitles(t *testing.T) map[string]string {
	t.Helper()
	summaries, err := New().ListConversations(provider.HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	titles := make(map[string]string, len(summaries))
	for _, s := range summaries {
		titles[s.ID] = s.Title
	}
	return titles
}

// Listing used to read into every transcript on every call. An unchanged file
// must be answered from the remembered summary; the proof is a file whose
// bytes change while its size and modification time do not, which only a
// re-read could notice.
func TestUnchangedTranscriptIsNotReadAgain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	dir := filepath.Join(home, ".claude/projects/-tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "aaaa.jsonl")
	writeTranscript(t, path, "first title")
	stamp := time.Date(2026, 9, 27, 5, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if got := listTitles(t)["aaaa"]; got != "first title" {
		t.Fatalf("title = %q", got)
	}
	if _, err := os.Stat(filepath.Join(home, "cache", "agent-cli", "claude-summaries.json")); err != nil {
		t.Fatalf("summaries were not remembered: %v", err)
	}

	writeTranscript(t, path, "other title") // same length
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if got := listTitles(t)["aaaa"]; got != "first title" {
		t.Fatalf("an unchanged file was read again: title = %q", got)
	}

	// A new process has no memory but the file on disk.
	summariesMu.Lock()
	summaries = nil
	summariesMu.Unlock()
	if got := listTitles(t)["aaaa"]; got != "first title" {
		t.Fatalf("the remembered summary did not survive a restart: title = %q", got)
	}
}

func TestChangedTranscriptIsReadAgain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	dir := filepath.Join(home, ".claude/projects/-tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "bbbb.jsonl")
	writeTranscript(t, path, "first title")
	old := time.Date(2026, 9, 27, 5, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if got := listTitles(t)["bbbb"]; got != "first title" {
		t.Fatalf("title = %q", got)
	}

	// Same size, newer modification time.
	writeTranscript(t, path, "other title")
	if got := listTitles(t)["bbbb"]; got != "other title" {
		t.Fatalf("a rewritten file kept its old summary: title = %q", got)
	}
	// Different size, same modification time.
	writeTranscript(t, path, "a third, longer title")
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if got := listTitles(t)["bbbb"]; got != "a third, longer title" {
		t.Fatalf("a resized file kept its old summary: title = %q", got)
	}
}

// A caller may edit the summary it was given (the session index overrides the
// title); that must not leak into what the next listing is handed.
func TestRememberedSummaryIsNotSharedWithCallers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	dir := filepath.Join(home, ".claude/projects/-tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "cccc.jsonl")
	writeTranscript(t, path, "kept title")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	cache := loadSummaryCache()
	cache.begin()
	first := cache.summary(path, "cccc", "/tmp", fi)
	first.Title = "scribbled"
	second := cache.summary(path, "cccc", "/tmp", fi)
	second.Title = "scribbled again"
	third := cache.summary(path, "cccc", "/tmp", fi)
	cache.finish()
	if third.Title != "kept title" {
		t.Fatalf("a caller's edit reached the cache: %q", third.Title)
	}
}

func TestVanishedTranscriptIsForgotten(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	dir := filepath.Join(home, ".claude/projects/-tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "dddd.jsonl")
	writeTranscript(t, path, "short lived")
	if len(listTitles(t)) != 1 {
		t.Fatal("fixture not listed")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := listTitles(t); len(got) != 0 {
		t.Fatalf("a deleted transcript is still listed: %v", got)
	}
	cache := loadSummaryCache()
	cache.mu.Lock()
	_, remembered := cache.entries[path]
	cache.mu.Unlock()
	if remembered {
		t.Fatal("a deleted transcript's summary was kept")
	}
}

func TestReadTurnsUsesTheListedPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	dir := filepath.Join(home, ".claude/projects/-tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTranscript(t, filepath.Join(dir, "eeee.jsonl"), "the only turn")
	summaries, err := New().ListConversations(provider.HistoryOptions{})
	if err != nil || len(summaries) != 1 {
		t.Fatalf("%+v %v", summaries, err)
	}
	turns, err := New().ReadTurns(summaries[0])
	if err != nil || len(turns) != 1 || turns[0].Content != "the only turn" || turns[0].Role != "user" {
		t.Fatalf("turns = %+v, %v", turns, err)
	}
}
