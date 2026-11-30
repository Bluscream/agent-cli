package t3

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"agentcli.local/ai/internal/provider"
	"agentcli.local/ai/internal/sqlite"
)

// itemRow is one turn item, already reduced by itemsQuery to what a turn
// needs: the tool's name, its input as JSON and its output as text.
type itemRow struct {
	Type      string `json:"type"`
	Thread    string `json:"provider_thread"`
	At        string `json:"at"`
	MessageID string `json:"message_id"`
	Tool      string `json:"tool"`
	Args      string `json:"args"`
	Content   string `json:"content"`
	ExitCode  *int   `json:"exit_code"`
}

// itemsQuery reads a thread's timeline in T3's own order. Message items carry
// only the id of their message, whose text is read separately. The remaining
// item types (checkpoints, notifications, approvals, handoffs) are T3's
// bookkeeping rather than conversation, and are left out.
//
// The shaping happens in SQL so that only the fields that become a turn leave
// sqlite3: a payload also carries ids and references several times the size
// of a short command.
const itemsQuery = `
SELECT type,
       COALESCE(provider_thread_id, '') AS provider_thread,
       COALESCE(json_extract(payload_json, '$.startedAt'), updated_at) AS at,
       COALESCE(json_extract(payload_json, '$.messageId'), '') AS message_id,
       CASE type WHEN 'dynamic_tool'
            THEN COALESCE(json_extract(payload_json, '$.toolName'), type)
            ELSE type END AS tool,
       COALESCE(CASE type
            WHEN 'command_execution' THEN json_object('command', json_extract(payload_json, '$.input'))
            WHEN 'dynamic_tool' THEN json_extract(payload_json, '$.input')
            WHEN 'file_change' THEN json_object('file', json_extract(payload_json, '$.fileName'))
            WHEN 'file_search' THEN json_object('pattern', json_extract(payload_json, '$.pattern'))
            WHEN 'web_search' THEN json_object('patterns', json(json_extract(payload_json, '$.patterns')))
            WHEN 'subagent' THEN json_object('title', json_extract(payload_json, '$.title'),
                                             'prompt', json_extract(payload_json, '$.prompt'))
            END, '') AS args,
       COALESCE(CAST(CASE type
            WHEN 'command_execution' THEN json_extract(payload_json, '$.output')
            WHEN 'dynamic_tool' THEN json_extract(payload_json, '$.output')
            WHEN 'file_change' THEN json_extract(payload_json, '$.diffStr')
            WHEN 'reasoning' THEN json_extract(payload_json, '$.text')
            WHEN 'subagent' THEN json_extract(payload_json, '$.result')
            WHEN 'file_search' THEN json_extract(payload_json, '$.results')
            WHEN 'web_search' THEN json_extract(payload_json, '$.results')
            END AS TEXT), '') AS content,
       json_extract(payload_json, '$.exitCode') AS exit_code
FROM orchestration_v2_projection_turn_items
WHERE thread_id = ?
  AND type IN ('user_message', 'assistant_message', 'reasoning', 'command_execution',
               'dynamic_tool', 'file_change', 'file_search', 'web_search', 'subagent')
ORDER BY ordinal, turn_item_id;`

// inlineImage matches the base64 body of an image a tool returned. A
// screenshot is hundreds of kilobytes of noise to a text search and to anyone
// reading the log; the surrounding JSON still says an image was there.
var inlineImage = regexp.MustCompile(`("data"\s*:\s*")[A-Za-z0-9+/=]{512,}"`)

func (r itemRow) isMessage() bool {
	return r.Type == "user_message" || r.Type == "assistant_message"
}

// turn converts a reasoning or tool item, reporting false when it holds
// nothing worth a turn.
func (r itemRow) turn(step int) (provider.TurnInfo, bool) {
	turn := provider.TurnInfo{StepIndex: step, Timestamp: provider.ParseTimestamp(r.At)}
	if r.Type == "reasoning" {
		turn.Role = "assistant"
		turn.Thinking = strings.TrimSpace(r.Content)
		return turn, turn.Thinking != ""
	}

	// Tool results use the role `ai log` already hides unless --tools is given.
	turn.Role = "tool"
	turn.ToolCall = r.Tool
	turn.Content = inlineImage.ReplaceAllString(r.Content, `${1}[base64 omitted]"`)
	if r.ExitCode != nil && *r.ExitCode != 0 {
		turn.Content = strings.TrimRight(turn.Content, "\n") + fmt.Sprintf("\n[exit code %d]", *r.ExitCode)
	}
	if args := []byte(r.Args); len(args) > 0 && json.Valid(args) {
		turn.ToolArguments = args
	}
	return turn, true
}

// timeline interleaves a thread's messages with its tool and reasoning items.
//
// A message keeps the step index it has always had — its position among the
// thread's messages — so the points already published for it are updated in
// place rather than duplicated. Every other item takes the step of the message
// it follows, the way Antigravity's tool calls share their planner step; the
// publisher tells turns within a step apart by their order.
type timeline struct {
	messages []messageRow
	index    map[string]int // message id → position in messages
	next     int            // first message not yet emitted
	step     int            // step that non-message items attach to
	covered  coverage       // what is published from the agents' own transcripts
	turns    []provider.TurnInfo
}

func newTimeline(messages []messageRow, covered coverage) *timeline {
	t := &timeline{messages: messages, index: make(map[string]int, len(messages)), step: -1, covered: covered}
	for i, m := range messages {
		t.index[m.ID] = i
	}
	return t
}

// emitThrough appends every message not yet emitted up to position k. A
// message with no item of its own (a server notification) is carried along
// here, ahead of the next message that has one.
//
// A covered message is passed over but still counted: steps are positions
// among all of the thread's messages, so what remains keeps the step, and the
// point id, it had before any of the thread was covered.
func (t *timeline) emitThrough(k int, skipLast bool) {
	for ; t.next <= k && t.next < len(t.messages); t.next++ {
		if (t.next == k && skipLast) || (t.next < k && t.covered.whole) {
			continue
		}
		m := t.messages[t.next]
		t.turns = append(t.turns, provider.TurnInfo{
			StepIndex: t.next,
			Role:      m.Role,
			Content:   m.Text,
			Timestamp: provider.ParseTimestamp(m.CreatedAt),
		})
	}
	if k > t.step {
		t.step = k
	}
}

func (t *timeline) add(row itemRow) {
	if row.isMessage() {
		if k, ok := t.index[row.MessageID]; ok {
			t.emitThrough(k, t.covered.covers(row.Thread))
		}
		return
	}
	if t.step < 0 {
		// An item ahead of every message still needs a step to belong to, and
		// the first message must stay first within it.
		t.emitThrough(0, t.covered.whole)
	}
	if t.covered.covers(row.Thread) {
		return
	}
	if turn, ok := row.turn(t.step); ok {
		t.turns = append(t.turns, turn)
	}
}

// readTurns returns a thread's messages, reasoning and tool executions in
// order, without whatever covered says is published elsewhere.
func readTurns(threadID string, covered coverage) ([]provider.TurnInfo, error) {
	var messages []messageRow
	if err := sqlite.Query(dbPath(), messagesQuery, &messages, threadID); err != nil {
		return nil, err
	}
	t := newTimeline(messages, covered)
	err := sqlite.Each(dbPath(), itemsQuery, func(row itemRow) error {
		t.add(row)
		return nil
	}, threadID)
	if err != nil {
		return nil, err
	}
	t.emitThrough(len(messages), false)
	return t.turns, nil
}

// ReadTurns implements provider.TurnReader.
func (p *Provider) ReadTurns(summary provider.ConversationSummary) ([]provider.TurnInfo, error) {
	return readTurns(summary.ID, coverage{})
}
