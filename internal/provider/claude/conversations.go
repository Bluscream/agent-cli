package claude

import (
	"agentcli.local/ai/internal/gitutil"
	"agentcli.local/ai/internal/idutil"
	"agentcli.local/ai/internal/provider"
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

func (p *ClaudeProvider) ListConversations(opts provider.HistoryOptions) ([]provider.ConversationSummary, error) {
	home, _ := os.UserHomeDir()
	sessionsDir := desktopSessionsDir(home)

	convos := make(map[string]*provider.ConversationSummary)

	scanTranscripts(projectsDirs(home), convos)
	mergeSessionIndex(sessionsDir, convos)

	var results []provider.ConversationSummary
	for _, c := range convos {
		if !opts.Since.IsZero() && c.UpdatedAt.Before(opts.Since) {
			continue
		}
		if opts.Search != "" && !strings.Contains(strings.ToLower(c.Title), strings.ToLower(opts.Search)) && !idutil.Match(opts.Search, c.ID) {
			continue
		}
		results = append(results, *c)
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].UpdatedAt.After(results[j].UpdatedAt)
	})

	if opts.Last && len(results) > 0 {
		results = results[:1]
	} else if opts.Limit > 0 && len(results) > opts.Limit {
		results = results[:opts.Limit]
	}

	return results, nil
}

// EnvExtraProjects names further Claude projects directories, separated like
// PATH, read alongside those of ~/.claude and its ~/.claude_<profile>
// siblings, which are found without it. It is for config dirs kept elsewhere,
// so that every transcript is listed by one process and T3's coverage check
// sees all of them.
const EnvExtraProjects = "AI_CLAUDE_EXTRA_PROJECTS"

// desktopSessionsDir is where Claude Desktop keeps its session index.
func desktopSessionsDir(home string) string {
	return filepath.Join(provider.AppConfigDir(home), "Claude", "claude-code-sessions")
}

// projectsDirs is the projects directory of every Claude home, followed by the
// EnvExtraProjects entries that are not among them.
func projectsDirs(home string) []string {
	var dirs []string
	for _, claudeHome := range provider.AgentHomes(home, ".claude") {
		dirs = append(dirs, filepath.Join(claudeHome, "projects"))
	}
	for _, dir := range filepath.SplitList(os.Getenv(EnvExtraProjects)) {
		if dir = strings.TrimSpace(dir); dir != "" && !slices.Contains(dirs, filepath.Clean(dir)) {
			dirs = append(dirs, filepath.Clean(dir))
		}
	}
	return dirs
}

// scanTranscripts adds one summary per transcript under each
// <projects dir>/**/*.jsonl. The summary cache spans every directory: one
// begin/finish pair, so entries of one directory are not pruned by another.
func scanTranscripts(projectsDirs []string, convos map[string]*provider.ConversationSummary) {
	cache := loadSummaryCache()
	cache.begin()
	for _, projectsDir := range projectsDirs {
		scanTranscriptDir(projectsDir, cache, convos)
	}
	cache.finish()
}

func scanTranscriptDir(projectsDir string, cache *summaryCache, convos map[string]*provider.ConversationSummary) {
	_ = filepath.Walk(provider.TreeRoot(projectsDir), func(path string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return nil
		}

		sessionID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		dirName := filepath.Base(filepath.Dir(path))
		wsDir := unescapeWorkspacePath(dirName)

		summary := cache.summary(path, sessionID, wsDir, fi)
		// A session copied between homes is listed once, from the copy that
		// was written last: point ids are per session.
		if other, ok := convos[sessionID]; !ok || !summary.UpdatedAt.Before(other.UpdatedAt) {
			convos[sessionID] = summary
		}
		return nil
	})
}

// mergeSessionIndex folds in ~/.config/Claude/claude-code-sessions/**/*.json:
// a title and model for a transcript already listed, or a conversation of its
// own for a session that has no transcript.
func mergeSessionIndex(sessionsDir string, convos map[string]*provider.ConversationSummary) {
	_ = filepath.Walk(provider.TreeRoot(sessionsDir), func(path string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || !strings.HasSuffix(path, ".json") {
			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		var doc struct {
			SessionID      string `json:"sessionId"`
			CLISessionID   string `json:"cliSessionId"`
			Title          string `json:"title"`
			CWD            string `json:"cwd"`
			OriginCWD      string `json:"originCwd"`
			CreatedAt      string `json:"createdAt"`
			LastActivityAt string `json:"lastActivityAt"`
			Model          string `json:"model"`
		}
		if err := json.Unmarshal(data, &doc); err == nil {
			id := doc.SessionID
			if id == "" {
				id = doc.CLISessionID
			}
			if id == "" {
				id = strings.TrimSuffix(filepath.Base(path), ".json")
			}

			c, exists := convos[id]
			if !exists {
				created := fi.ModTime()
				if doc.CreatedAt != "" {
					if t, err := time.Parse(time.RFC3339, doc.CreatedAt); err == nil {
						created = t
					}
				}
				updated := fi.ModTime()
				if doc.LastActivityAt != "" {
					if t, err := time.Parse(time.RFC3339, doc.LastActivityAt); err == nil {
						updated = t
					}
				}

				title := doc.Title
				if title == "" {
					title = fmt.Sprintf("Claude Session %.8s", id)
				}
				ws := doc.CWD
				if ws == "" {
					ws = doc.OriginCWD
				}

				convos[id] = &provider.ConversationSummary{
					Provider:       "claude",
					ID:             id,
					Title:          title,
					MessagesCount:  provider.CountUnknown,
					CreatedAt:      created,
					UpdatedAt:      updated,
					WorkspaceDir:   ws,
					Model:          doc.Model,
					TotalSizeBytes: fi.Size(),
				}
			} else {
				if doc.Title != "" {
					c.Title = doc.Title
				}
				if doc.Model != "" {
					c.Model = doc.Model
				}
			}
		}
		return nil
	})
}

func (p *ClaudeProvider) GetConversation(id string) (*provider.ConversationDetail, error) {
	matched, err := provider.Find(p, id)
	if err != nil {
		return nil, err
	}

	trPath := matched.TranscriptPath
	if trPath == "" {
		trPath = findTranscript(matched.ID)
	}

	turns, msgCount, err := readClaudeTurns(trPath, 0)
	if err != nil {
		return nil, err
	}
	matched.MessagesCount = msgCount
	initPrompt, lastResp := provider.Endpoints(turns)
	if initPrompt == "" {
		initPrompt = matched.Title
	}

	detail := &provider.ConversationDetail{
		Summary:        *matched,
		TranscriptPath: trPath,
		WorkspaceGit:   gitutil.Inspect(matched.WorkspaceDir),
		Turns:          turns,
		InitialPrompt:  initPrompt,
		LastResponse:   lastResp,
	}

	return detail, nil
}

// ReadTurns implements provider.TurnReader: the transcript is read straight
// from the path the listing already found.
func (p *ClaudeProvider) ReadTurns(summary provider.ConversationSummary) ([]provider.TurnInfo, error) {
	path := summary.TranscriptPath
	if path == "" {
		path = findTranscript(summary.ID)
	}
	turns, _, err := readClaudeTurns(path, 0)
	return turns, err
}

func (p *ClaudeProvider) AuditConversation(id string) (*provider.AuditDossier, error) {
	return provider.Audit(p, id)
}

func (p *ClaudeProvider) RecoverConversations(dryRun bool) (string, error) {
	patchStatus := CheckPatchStatus()
	nudgeStatus := CheckNudgeStatus()
	report := map[string]any{
		"provider":     p.Name(),
		"patch_status": patchStatus,
		"nudge_status": nudgeStatus,
		"note":         "Claude session indices are maintained directly via JSONL transcripts in ~/.claude/projects/",
	}
	b, _ := json.MarshalIndent(report, "", "  ")
	return string(b), nil
}

func unescapeWorkspacePath(escaped string) string {
	// e.g. "-run-media-system-Data-Projects" -> "/run/media/system/Data/Projects"
	trimmed := strings.TrimPrefix(escaped, "-")
	return "/" + strings.ReplaceAll(trimmed, "-", "/")
}

// firstText returns a record's text: its own content or text field, or
// otherwise the message's string content or first text block.
func firstText(content, text string, message any) string {
	if content != "" {
		return content
	}
	if text != "" {
		return text
	}
	switch v := message.(type) {
	case string:
		return v
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok && m["type"] == "text" {
				if txt, ok := m["text"].(string); ok {
					return txt
				}
			}
		}
	}
	return ""
}

// parseClaudeTranscript summarises a transcript. The error reports one that
// could not be opened; the summary then holds only what the file's name says.
func parseClaudeTranscript(path, sessionID, wsDir string, fi os.FileInfo) (*provider.ConversationSummary, error) {
	summary := &provider.ConversationSummary{
		Provider:       "claude",
		ID:             sessionID,
		Title:          fmt.Sprintf("Claude %.8s", sessionID),
		MessagesCount:  provider.CountUnknown,
		CreatedAt:      fi.ModTime(),
		UpdatedAt:      fi.ModTime(),
		WorkspaceDir:   wsDir,
		TotalSizeBytes: fi.Size(),
		TranscriptPath: path,
	}

	f, err := os.Open(path)
	if err != nil {
		return summary, err
	}
	defer f.Close()

	// The buffer starts small and grows to the 5 MB line limit only when a
	// record needs it. Starting at 1 MB read at least that much of every
	// transcript just to find a title that is usually in the first few KB.
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 5*1024*1024)

	stepCount := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		stepCount++

		var obj struct {
			Type      string `json:"type"`
			Role      string `json:"role"`
			Timestamp string `json:"timestamp"`
			CreatedAt string `json:"created_at"`
			Message   struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"message"`
			Content string `json:"content"`
			Text    string `json:"text"`
			CWD     string `json:"cwd"`
		}
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			continue
		}

		if obj.CWD != "" {
			summary.WorkspaceDir = obj.CWD
		}

		tsStr := obj.Timestamp
		if tsStr == "" {
			tsStr = obj.CreatedAt
		}
		if tsStr != "" {
			if t, err := time.Parse(time.RFC3339Nano, tsStr); err == nil {
				if summary.CreatedAt.IsZero() || t.Before(summary.CreatedAt) {
					summary.CreatedAt = t
				}
				if t.After(summary.UpdatedAt) {
					summary.UpdatedAt = t
				}
			}
		}

		isUser := (obj.Type == "user" || obj.Role == "user" || obj.Message.Role == "user")
		if isUser && summary.Title == fmt.Sprintf("Claude %.8s", sessionID) {
			contentStr := firstText(obj.Content, obj.Text, obj.Message.Content)
			title := provider.CleanTitle(contentStr)
			if title != "" {
				summary.Title = title
			}
		}

		if summary.Title != fmt.Sprintf("Claude %.8s", sessionID) && summary.WorkspaceDir != "" && stepCount >= 10 {
			return summary, nil
		}
		if stepCount > 40 {
			return summary, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return summary, nil
	}
	// Only a scan that ran to the end of the file has seen every record; the
	// early returns above leave the count unknown rather than reporting the
	// position the scan happened to stop at.
	summary.MessagesCount = stepCount
	return summary, nil
}

// TranscriptRoots implements provider.TranscriptRooter.
func (p *ClaudeProvider) TranscriptRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return provider.ExistingDirs(append(projectsDirs(home),
		desktopSessionsDir(home))...)
}

// findTranscript locates a session's JSONL under the projects directories. It is the
// fallback for a summary whose TranscriptPath was not set.
func findTranscript(sessionID string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	var found string
	for _, dir := range projectsDirs(home) {
		_ = filepath.Walk(provider.TreeRoot(dir), func(path string, _ os.FileInfo, err error) error {
			if err == nil && filepath.Base(path) == sessionID+".jsonl" {
				found = path
				return filepath.SkipAll
			}
			return nil
		})
		if found != "" {
			return found
		}
	}
	return ""
}
