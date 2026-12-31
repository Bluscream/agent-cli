package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"agentcli.local/ai/internal/gitutil"
	"agentcli.local/ai/internal/idutil"
	"agentcli.local/ai/internal/provider"
	"agentcli.local/ai/internal/sqlite"
)

func (p *CodexProvider) ListConversations(opts provider.HistoryOptions) ([]provider.ConversationSummary, error) {
	byID := map[string]provider.ConversationSummary{}
	for _, dbPath := range stateDBs() {
		rows, err := p.listThreads(dbPath, opts)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			// A thread copied between homes is one conversation; the copy that
			// moved last is the current one.
			if other, ok := byID[row.ID]; !ok || row.UpdatedAt.After(other.UpdatedAt) {
				byID[row.ID] = row
			}
		}
	}

	results := slices.Collect(maps.Values(byID))
	sort.Slice(results, func(i, j int) bool {
		if !results[i].UpdatedAt.Equal(results[j].UpdatedAt) {
			return results[i].UpdatedAt.After(results[j].UpdatedAt)
		}
		return results[i].ID < results[j].ID
	})
	if opts.Last && len(results) > 0 {
		results = results[:1]
	} else if opts.Limit > 0 && len(results) > opts.Limit {
		results = results[:opts.Limit]
	}
	return results, nil
}

// stateDBs returns the state database of every Codex home that has one.
func stateDBs() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var paths []string
	for _, codexHome := range provider.AgentHomes(home, ".codex") {
		path := filepath.Join(codexHome, "state_5.sqlite")
		if _, err := os.Stat(path); err == nil {
			paths = append(paths, path)
		}
	}
	return paths
}

// listThreads reads the matching threads of one state database.
func (p *CodexProvider) listThreads(dbPath string, opts provider.HistoryOptions) ([]provider.ConversationSummary, error) {
	// A Codex home that never held a conversation can have a state database
	// without the threads table; it must not hide the other homes.
	if found, err := hasTable(dbPath, "threads"); err != nil || !found {
		return nil, err
	}

	// Query threads from state_5.sqlite
	// columns: id, title, created_at, updated_at, cwd, model, rollout_path
	query := "SELECT id, title, created_at, updated_at, cwd, model, rollout_path FROM threads ORDER BY updated_at DESC;"
	var rows []struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		CreatedAt   int64  `json:"created_at"`
		UpdatedAt   int64  `json:"updated_at"`
		CWD         string `json:"cwd"`
		Model       string `json:"model"`
		RolloutPath string `json:"rollout_path"`
	}
	if err := sqlite.Query(dbPath, query, &rows); err != nil {
		return nil, err
	}
	results := []provider.ConversationSummary{}
	for _, row := range rows {
		id, title, cwd, model, rolloutPath := row.ID, row.Title, row.CWD, row.Model, row.RolloutPath
		createdSec, updatedSec := row.CreatedAt, row.UpdatedAt

		createdAt := time.Unix(createdSec, 0)
		updatedAt := time.Unix(updatedSec, 0)

		if !opts.Since.IsZero() && updatedAt.Before(opts.Since) {
			continue
		}
		if opts.Search != "" && !strings.Contains(strings.ToLower(title), strings.ToLower(opts.Search)) && !idutil.Match(opts.Search, id) {
			continue
		}

		var sizeBytes int64
		// The rollout file is only parsed by GetConversation, so the listing
		// cannot know the real figure.
		msgCount := provider.CountUnknown
		if fi, err := os.Stat(rolloutPath); err == nil {
			sizeBytes = fi.Size()
		}

		if title == "" {
			title = fmt.Sprintf("Codex %.8s", id)
		}

		results = append(results, provider.ConversationSummary{
			Provider:       p.Name(),
			ID:             id,
			Title:          title,
			MessagesCount:  msgCount,
			TotalSizeBytes: sizeBytes,
			CreatedAt:      createdAt,
			UpdatedAt:      updatedAt,
			WorkspaceDir:   cwd,
			Model:          model,
			TranscriptPath: rolloutPath,
		})
	}

	return results, nil
}

func (p *CodexProvider) GetConversation(id string) (*provider.ConversationDetail, error) {
	matched, err := provider.Find(p, id)
	if err != nil {
		return nil, err
	}

	// ListConversations already read rollout_path from this same table, so the
	// path is in hand; re-querying it discarded the error and turned a failed
	// query into a conversation that reported zero turns.
	rolloutPath := matched.TranscriptPath

	// Read turns from rollout JSONL
	turns, msgCount, err := readRolloutTurns(rolloutPath, 0)
	if err != nil {
		return nil, err
	}
	matched.MessagesCount = msgCount

	initPrompt, lastResp := provider.Endpoints(turns)
	if initPrompt == "" {
		initPrompt = matched.Title
	}

	var artifacts []provider.ArtifactInfo
	for _, dbPath := range stateDBs() {
		found, err := threadArtifacts(dbPath, matched.ID)
		if err != nil {
			return nil, err
		}
		artifacts = append(artifacts, found...)
	}
	matched.ArtifactsCount = len(artifacts)

	detail := &provider.ConversationDetail{
		Summary:        *matched,
		TranscriptPath: rolloutPath,
		WorkspaceGit:   gitutil.Inspect(matched.WorkspaceDir),
		Artifacts:      artifacts,
		Turns:          turns,
		InitialPrompt:  initPrompt,
		LastResponse:   lastResp,
	}

	return detail, nil
}

// ReadTurns implements provider.TurnReader: the rollout path came with the
// listing, so nothing else needs to be looked up.
func (p *CodexProvider) ReadTurns(summary provider.ConversationSummary) ([]provider.TurnInfo, error) {
	turns, _, err := readRolloutTurns(summary.TranscriptPath, 0)
	return turns, err
}

func hasTable(dbPath, name string) (bool, error) {
	tables, err := sqlite.Scalar(dbPath, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?;`, name)
	return len(tables) > 0, err
}

// threadArtifacts reads a thread's artifact rows as typed values rather than
// splitting a separator-delimited dump, which is the parsing internal/sqlite
// exists to replace.
//
// Codex releases that keep no artifacts have no thread_artifacts table at all.
// That is "no artifacts", not a failure: treating it as one made every
// conversation unreadable, and so un-ingestable, on such a release.
func threadArtifacts(dbPath, threadID string) ([]provider.ArtifactInfo, error) {
	found, err := hasTable(dbPath, "thread_artifacts")
	if err != nil {
		return nil, fmt.Errorf("read artifacts for thread %s: %w", threadID, err)
	}
	if !found {
		return nil, nil
	}

	var rows []struct {
		Type        string `json:"artifact_type"`
		IdentityKey string `json:"identity_key"`
		SizeBytes   int64  `json:"size_bytes"`
		CreatedAt   int64  `json:"created_at"`
	}
	const q = `SELECT artifact_type, identity_key, length(payload) AS size_bytes, created_at
FROM thread_artifacts WHERE thread_id = ?;`
	if err := sqlite.Query(dbPath, q, &rows, threadID); err != nil {
		return nil, fmt.Errorf("read artifacts for thread %s: %w", threadID, err)
	}
	artifacts := make([]provider.ArtifactInfo, 0, len(rows))
	for _, r := range rows {
		artifacts = append(artifacts, provider.ArtifactInfo{
			Name:       r.IdentityKey,
			Type:       r.Type,
			SizeBytes:  r.SizeBytes,
			ModifiedAt: time.Unix(r.CreatedAt, 0),
		})
	}
	return artifacts, nil
}

func (p *CodexProvider) AuditConversation(id string) (*provider.AuditDossier, error) {
	return provider.Audit(p, id)
}

func (p *CodexProvider) RecoverConversations(dryRun bool) (string, error) {
	report := map[string]any{
		"provider": p.Name(),
		"note":     "Codex Desktop stores conversations in state_5.sqlite and rollout JSONLs under ~/.codex/sessions/",
		"status":   "healthy",
	}
	data, _ := json.MarshalIndent(report, "", "  ")
	return string(data), nil
}

// rolloutRecord is one line of a rollout.
type rolloutRecord struct {
	Timestamp string `json:"timestamp"`
	Ordinal   int    `json:"ordinal"`
	Type      string `json:"type"`
	Payload   struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Summary []struct {
			Text string `json:"text"`
		} `json:"summary"`
		Error any `json:"error"`
	} `json:"payload"`
}

// harnessErrorText describes a record's error, and is empty without one.
func harnessErrorText(detail any) string {
	if detail == nil {
		return ""
	}
	if fields, ok := detail.(map[string]any); ok {
		if message, ok := fields["message"].(string); ok {
			return fmt.Sprintf("[Harness Error: %s]", message)
		}
	}
	encoded, _ := json.Marshal(detail)
	return fmt.Sprintf("[Harness Error: %s]", encoded)
}

// readRolloutTurns returns a rollout's turns and its number of records. Codex
// deletes old rollouts but keeps their threads: a missing file has no turns.
func readRolloutTurns(path string, limit int) ([]provider.TurnInfo, int, error) {
	var turns []provider.TurnInfo
	if path == "" {
		return turns, 0, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return turns, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()

	var all []provider.TurnInfo
	step := 0
	err = provider.EachLine(f, func(line []byte) {
		step++

		var obj rolloutRecord
		if err := json.Unmarshal(line, &obj); err != nil {
			return
		}

		isHarnessError := obj.Payload.Error != nil
		harnessErrStr := harnessErrorText(obj.Payload.Error)

		thinkingStr := ""
		if obj.Payload.Type == "reasoning" {
			var sb strings.Builder
			for _, s := range obj.Payload.Summary {
				if s.Text != "" {
					sb.WriteString(s.Text)
					sb.WriteString("\n")
				}
			}
			thinkingStr = strings.TrimSpace(sb.String())
		}

		if obj.Payload.Role == "" && len(obj.Payload.Content) == 0 && !isHarnessError && thinkingStr == "" {
			return
		}

		role := obj.Payload.Role
		if obj.Payload.Type == "reasoning" {
			role = "assistant"
		}
		if role == "developer" {
			role = "system"
		}
		if isHarnessError && role == "" {
			role = "system"
		}

		var sb strings.Builder
		for _, c := range obj.Payload.Content {
			if c.Text != "" {
				if c.Type == "thought" {
					thinkingStr = c.Text
				} else {
					sb.WriteString(c.Text)
				}
			}
		}
		contentStr := strings.TrimSpace(sb.String())
		if role == "user" && (strings.HasPrefix(contentStr, "<recommended_plugins>") || strings.HasPrefix(contentStr, "<environment_context>")) {
			role = "system"
		}

		if isHarnessError && contentStr == "" {
			contentStr = harnessErrStr
		}
		if contentStr == "" && thinkingStr == "" {
			return
		}

		// If this is pure reasoning without text content, attach it to the most recent assistant turn if available
		if contentStr == "" && thinkingStr != "" && len(all) > 0 && all[len(all)-1].Role == "assistant" {
			if all[len(all)-1].Thinking != "" {
				all[len(all)-1].Thinking += "\n" + thinkingStr
			} else {
				all[len(all)-1].Thinking = thinkingStr
			}
			return
		}

		// Left as the zero time when the record carries none: reporting now()
		// would sort an undated turn ahead of everything real.
		ts := provider.ParseTimestamp(obj.Timestamp)

		all = append(all, provider.TurnInfo{
			StepIndex:      step,
			Role:           role,
			Content:        contentStr,
			Timestamp:      ts,
			Thinking:       thinkingStr,
			IsHarnessError: isHarnessError,
		})
	})
	if err != nil {
		return nil, 0, err
	}

	if limit > 0 && len(all) > limit {
		turns = all[len(all)-limit:]
	} else {
		turns = all
	}

	return turns, step, nil
}

// TranscriptRoots implements provider.TranscriptRooter.
func (p *CodexProvider) TranscriptRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var dirs []string
	for _, codexHome := range provider.AgentHomes(home, ".codex") {
		dirs = append(dirs, filepath.Join(codexHome, "sessions"))
	}
	return provider.ExistingDirs(dirs...)
}
