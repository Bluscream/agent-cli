package t3

import (
	"os"
	"sort"
	"strings"

	"agentcli.local/ai/internal/idutil"
	"agentcli.local/ai/internal/provider"
	"agentcli.local/ai/internal/sqlite"
)

// threadRow is one T3 thread with the aggregates ingestion needs to decide
// whether it changed: the newest message time, the total message text size and
// the number of turn items (tool calls, reasoning).
type threadRow struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Model     string `json:"model"`
	Workspace string `json:"workspace"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	LastMsgAt string `json:"last_msg_at"`
	Messages  int    `json:"messages"`
	TextBytes int64  `json:"text_bytes"`
	Items     int64  `json:"items"`
}

// threadsQuery lists live threads. The workspace is the thread's worktree when
// it has one, otherwise its project's root. Deleted threads are left out.
//
// Items are counted rather than measured: the count comes straight from an
// index, while any aggregate over the item payloads reads the bulk of a
// database that reaches a gigabyte.
const threadsQuery = `
SELECT t.thread_id AS id,
       t.title AS title,
       COALESCE(json_extract(t.payload_json, '$.modelSelection.model'), '') AS model,
       COALESCE(json_extract(t.payload_json, '$.worktreePath'), p.workspace_root, '') AS workspace,
       t.created_at AS created_at,
       t.updated_at AS updated_at,
       COALESCE(MAX(m.updated_at), '') AS last_msg_at,
       COUNT(m.message_id) AS messages,
       COALESCE(SUM(length(CAST(json_extract(m.payload_json, '$.text') AS BLOB))), 0) AS text_bytes,
       (SELECT COUNT(*) FROM orchestration_v2_projection_turn_items i
         WHERE i.thread_id = t.thread_id) AS items
FROM orchestration_v2_projection_threads t
LEFT JOIN projection_projects p ON p.project_id = t.project_id
LEFT JOIN orchestration_v2_projection_messages m ON m.thread_id = t.thread_id
WHERE t.deleted_at IS NULL
GROUP BY t.thread_id
ORDER BY t.updated_at DESC;`

type messageRow struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	Text      string `json:"text"`
	CreatedAt string `json:"created_at"`
}

const messagesQuery = `
SELECT message_id AS id, role, COALESCE(json_extract(payload_json, '$.text'), '') AS text, created_at
FROM orchestration_v2_projection_messages
WHERE thread_id = ?
ORDER BY created_at, rowid;`

func (r threadRow) summary() provider.ConversationSummary {
	updated := provider.ParseTimestamp(r.UpdatedAt)
	// Streaming appends update the message, not always the thread row.
	if last := provider.ParseTimestamp(r.LastMsgAt); last.After(updated) {
		updated = last
	}
	return provider.ConversationSummary{
		Provider:      "t3",
		ID:            r.ID,
		Title:         r.Title,
		MessagesCount: r.Messages,
		// Not a byte count once items are added, but it is only ever compared
		// for change: a new tool call must re-ingest the thread even when no
		// message text moved.
		TotalSizeBytes: r.TextBytes + r.Items,
		CreatedAt:      provider.ParseTimestamp(r.CreatedAt),
		UpdatedAt:      updated,
		WorkspaceDir:   r.Workspace,
		Model:          r.Model,
		TranscriptPath: dbPath(),
	}
}

func listThreads() ([]threadRow, error) {
	if _, err := os.Stat(dbPath()); err != nil {
		return nil, nil
	}
	var rows []threadRow
	if err := sqlite.Query(dbPath(), threadsQuery, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// ListConversations returns one conversation per T3 thread.
func (p *Provider) ListConversations(opts provider.HistoryOptions) ([]provider.ConversationSummary, error) {
	rows, err := listThreads()
	if err != nil {
		return nil, err
	}
	search := strings.ToLower(opts.Search)
	results := []provider.ConversationSummary{}
	for _, row := range rows {
		s := row.summary()
		if !opts.Since.IsZero() && s.UpdatedAt.Before(opts.Since) {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(s.Title), search) && !idutil.Match(opts.Search, s.ID) {
			continue
		}
		results = append(results, s)
	}
	// The query orders by the thread row, but a streamed reply moves only the
	// message's timestamp, so the newest activity is known only after merging.
	sort.SliceStable(results, func(i, j int) bool { return results[i].UpdatedAt.After(results[j].UpdatedAt) })
	if opts.Last && len(results) > 1 {
		results = results[:1]
	} else if opts.Limit > 0 && len(results) > opts.Limit {
		results = results[:opts.Limit]
	}
	return results, nil
}

// GetConversation reads one thread's messages, reasoning and tool executions,
// resolving short IDs.
func (p *Provider) GetConversation(id string) (*provider.ConversationDetail, error) {
	summary, err := provider.Find(p, id)
	if err != nil {
		return nil, err
	}
	turns, err := readTurns(summary.ID, coverage{})
	if err != nil {
		return nil, err
	}
	initial, last := provider.Endpoints(turns)
	return &provider.ConversationDetail{
		Summary:        *summary,
		Turns:          turns,
		InitialPrompt:  initial,
		LastResponse:   last,
		TranscriptPath: summary.TranscriptPath,
	}, nil
}
