package claude

import (
	"agentcli.local/ai/internal/gitutil"
	"agentcli.local/ai/internal/idutil"
	"agentcli.local/ai/internal/provider"
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func (p *ClaudeProvider) ListConversations(opts provider.HistoryOptions) ([]provider.ConversationSummary, error) {
	home, _ := os.UserHomeDir()
	projectsDir := filepath.Join(home, ".claude/projects")
	sessionsDir := filepath.Join(home, ".config/Claude/claude-code-sessions")

	convos := make(map[string]*provider.ConversationSummary)

	scanTranscripts(projectsDir, convos)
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

// scanTranscripts adds one summary per transcript under
// ~/.claude/projects/**/*.jsonl.
func scanTranscripts(projectsDir string, convos map[string]*provider.ConversationSummary) {
	cache := loadSummaryCache()
	cache.begin()
	_ = filepath.Walk(projectsDir, func(path string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return nil
		}

		sessionID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		dirName := filepath.Base(filepath.Dir(path))
		wsDir := unescapeWorkspacePath(dirName)

		convos[sessionID] = cache.summary(path, sessionID, wsDir, fi)
		return nil
	})
	cache.finish()
}

// mergeSessionIndex folds in ~/.config/Claude/claude-code-sessions/**/*.json:
// a title and model for a transcript already listed, or a conversation of its
// own for a session that has no transcript.
func mergeSessionIndex(sessionsDir string, convos map[string]*provider.ConversationSummary) {
	_ = filepath.Walk(sessionsDir, func(path string, fi os.FileInfo, err error) error {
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

	turns, msgCount := readClaudeTurns(trPath, 0)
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
	turns, _ := readClaudeTurns(path, 0)
	return turns, nil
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

func parseClaudeTranscript(path, sessionID, wsDir string, fi os.FileInfo) *provider.ConversationSummary {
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
		return summary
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
			return summary
		}
		if stepCount > 40 {
			return summary
		}
	}
	if err := scanner.Err(); err != nil {
		return summary
	}
	// Only a scan that ran to the end of the file has seen every record; the
	// early returns above leave the count unknown rather than reporting the
	// position the scan happened to stop at.
	summary.MessagesCount = stepCount
	return summary
}

// readClaudeTurns returns the parsed turns and the total number of non-empty
// transcript records seen, which is the exact message count for the summary.
func readClaudeTurns(path string, limit int) ([]provider.TurnInfo, int) {
	var turns []provider.TurnInfo
	if path == "" {
		return turns, 0
	}
	f, err := os.Open(path)
	if err != nil {
		return turns, 0
	}
	defer f.Close()

	var all []provider.TurnInfo
	var firstUserTurn *provider.TurnInfo
	r := bufio.NewReaderSize(f, 64*1024)
	var lineBuf bytes.Buffer
	step := 0

	for {
		part, isPrefix, err := r.ReadLine()
		if len(part) > 0 {
			lineBuf.Write(part)
		}
		if err != nil {
			break
		}
		if isPrefix {
			continue
		}

		line := bytes.TrimSpace(lineBuf.Bytes())
		lineBuf.Reset()
		if len(line) == 0 {
			continue
		}
		step++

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
			Subtype string `json:"subtype"`
			Level   string `json:"level"`
			Error   any    `json:"error"`
		}
		if err := json.Unmarshal(line, &obj); err != nil {
			continue
		}

		isHarnessError := false
		if obj.Type == "system" && (obj.Subtype == "api_error" || obj.Level == "error") {
			isHarnessError = true
		}

		role := "assistant"
		if obj.Type == "user" || obj.Role == "user" || obj.Message.Role == "user" {
			role = "user"
		} else if isHarnessError {
			role = "system"
		} else if obj.Type != "assistant" && obj.Type != "model" && obj.Role != "assistant" && obj.Message.Role != "assistant" {
			continue
		}

		contentStr := obj.Content
		if contentStr == "" {
			contentStr = obj.Text
		}
		thinkingStr := ""
		if contentStr == "" {
			switch v := obj.Message.Content.(type) {
			case string:
				contentStr = v
			case []any:
				var sb strings.Builder
				var tb strings.Builder
				for _, item := range v {
					if m, ok := item.(map[string]any); ok {
						switch m["type"] {
						case "text":
							sb.WriteString(fmt.Sprintf("%v\n", m["text"]))
						case "tool_use":
							sb.WriteString(fmt.Sprintf("[Tool Call: %v]\n", m["name"]))
						case "thinking":
							if th, ok := m["thinking"].(string); ok {
								tb.WriteString(th)
								tb.WriteString("\n")
							}
						}
					}
				}
				contentStr = sb.String()
				thinkingStr = strings.TrimSpace(tb.String())
			}
		}

		contentStr = strings.TrimSpace(contentStr)

		if role == "user" && (strings.HasPrefix(contentStr, "<local-command-caveat>") || strings.HasPrefix(contentStr, "<command-name>") || strings.HasPrefix(contentStr, "<local-command-stdout>")) {
			role = "system"
		}

		if isHarnessError && contentStr == "" {
			if b, err := json.Marshal(obj.Error); err == nil {
				contentStr = fmt.Sprintf("[Harness Error: %s]", string(b))
			} else {
				contentStr = fmt.Sprintf("[Harness Error: %v]", obj.Error)
			}
		}

		contentStr = strings.TrimSpace(contentStr)
		if contentStr == "" && thinkingStr == "" {
			continue
		}

		// Left as the zero time when the record carries none: reporting now()
		// would sort an undated turn ahead of everything real.
		ts := provider.ParseTimestamp(obj.Timestamp, obj.CreatedAt)

		turn := provider.TurnInfo{
			StepIndex:      step,
			Role:           role,
			Content:        contentStr,
			Timestamp:      ts,
			Thinking:       thinkingStr,
			IsHarnessError: isHarnessError,
		}
		if role == "user" && firstUserTurn == nil {
			firstUserTurn = &turn
		}
		all = append(all, turn)
	}

	if limit > 0 && len(all) > limit {
		turns = all[len(all)-limit:]
		if firstUserTurn != nil && (len(turns) == 0 || turns[0].StepIndex != firstUserTurn.StepIndex) {
			turns = append([]provider.TurnInfo{*firstUserTurn}, turns...)
		}
	} else {
		turns = all
	}

	return turns, step
}

// TranscriptRoots implements provider.TranscriptRooter.
func (p *ClaudeProvider) TranscriptRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return provider.ExistingDirs(
		filepath.Join(home, ".claude/projects"),
		filepath.Join(home, ".config/Claude/claude-code-sessions"),
	)
}

// findTranscript locates a session's JSONL under ~/.claude/projects. It is the
// fallback for a summary whose TranscriptPath was not set.
func findTranscript(sessionID string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	var found string
	_ = filepath.Walk(filepath.Join(home, ".claude/projects"), func(path string, _ os.FileInfo, err error) error {
		if err == nil && filepath.Base(path) == sessionID+".jsonl" {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	return found
}
