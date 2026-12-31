package claude

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"agentcli.local/ai/internal/provider"
)

// A transcript's summary — title, workspace, first timestamp — comes from
// reading into the file, and Claude Code's records are large: listing a
// thousand transcripts read several hundred megabytes, on every listing. In
// `ai ingest --watch` that was once a pass, forever, and all of it was charged
// to the service as page cache.
//
// The summary depends only on the file, so it is remembered against the file's
// size and modification time and re-read only when either changes. The cache
// is a derived copy, never a source: a missing, unreadable or stale file costs
// one re-read and nothing else.

// cachedSummary is one transcript's summary and the file state it was read at.
type cachedSummary struct {
	ModTime time.Time                    `json:"mtime"`
	Size    int64                        `json:"size"`
	Summary provider.ConversationSummary `json:"summary"`
}

// summaryCache is the set of remembered summaries, keyed by transcript path.
type summaryCache struct {
	mu      sync.Mutex
	path    string
	entries map[string]cachedSummary
	seen    map[string]bool
	dirty   bool
}

var (
	summariesMu sync.Mutex
	summaries   *summaryCache
)

// summaryCachePath is where summaries are remembered between runs, or "" when
// no cache directory can be determined, in which case nothing is persisted.
func summaryCachePath() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "agent-cli", "claude-summaries.json")
}

// loadSummaryCache returns the process-wide cache, reading it from disk the
// first time and again whenever the cache location changed (tests move HOME).
func loadSummaryCache() *summaryCache {
	summariesMu.Lock()
	defer summariesMu.Unlock()

	path := summaryCachePath()
	if summaries != nil && summaries.path == path {
		return summaries
	}
	cache := &summaryCache{path: path, entries: map[string]cachedSummary{}}
	if data, err := os.ReadFile(path); err == nil {
		var onDisk map[string]cachedSummary
		// A corrupt cache is dropped, not reported: it only costs re-reads.
		if json.Unmarshal(data, &onDisk) == nil && onDisk != nil {
			cache.entries = onDisk
		}
	}
	summaries = cache
	return cache
}

// begin starts a listing: entries not looked up before finish are for
// transcripts that no longer exist, and are dropped.
func (c *summaryCache) begin() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen = make(map[string]bool, len(c.entries))
}

// summary returns the transcript's summary, parsing the file only when it has
// changed since it was last read. The result is the caller's own copy.
func (c *summaryCache) summary(path, sessionID, wsDir string, fi os.FileInfo) *provider.ConversationSummary {
	c.mu.Lock()
	entry, ok := c.entries[path]
	c.seen[path] = true
	c.mu.Unlock()

	if ok && entry.Size == fi.Size() && entry.ModTime.Equal(fi.ModTime()) {
		summary := entry.Summary
		return &summary
	}

	summary, err := parseClaudeTranscript(path, sessionID, wsDir, fi)
	if err != nil {
		// Locked for a moment, perhaps: remembering this would keep the title lost.
		return summary
	}
	c.mu.Lock()
	c.entries[path] = cachedSummary{ModTime: fi.ModTime(), Size: fi.Size(), Summary: *summary}
	c.dirty = true
	c.mu.Unlock()
	return summary
}

// finish drops entries for vanished transcripts and writes the cache back
// when anything changed. A failed write is not an error for the listing.
func (c *summaryCache) finish() {
	c.mu.Lock()
	defer c.mu.Unlock()

	for path := range c.entries {
		if !c.seen[path] {
			delete(c.entries, path)
			c.dirty = true
		}
	}
	if !c.dirty || c.path == "" {
		return
	}
	encoded, err := json.Marshal(c.entries)
	if err != nil {
		return
	}
	if writeFileAtomic(c.path, encoded) == nil {
		c.dirty = false
	}
}

// writeFileAtomic replaces path with data via a temporary file, so a reader
// never sees a half-written cache.
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".claude-summaries-*")
	if err != nil {
		return err
	}
	defer func() {
		// Already renamed on success; removing the leftover matters only on failure.
		_ = os.Remove(temp.Name())
	}()
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}
