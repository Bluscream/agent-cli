package claude

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"

	"agentcli.local/ai/internal/provider"
)

// transcriptRecord is one line of a Claude Code transcript.
type transcriptRecord struct {
	Type      string `json:"type"`
	Role      string `json:"role"`
	Timestamp string `json:"timestamp"`
	CreatedAt string `json:"created_at"`
	Message   struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	Content string `json:"content"`
	Text    string `json:"text"`
	Subtype string `json:"subtype"`
	Level   string `json:"level"`
	Error   any    `json:"error"`
}

// contentBlock is one element of a message's content array. Which fields are
// set depends on Type: text, thinking, tool_use, tool_result or image.
type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
}

// imageMarker stands in for an inline image. The base64 body is megabytes of
// noise to a reader and to a text index; that an image was there is not.
const imageMarker = "[image omitted]"

// inlineImage matches a base64 body left inside content that is kept as JSON.
var inlineImage = regexp.MustCompile(`("data"\s*:\s*")[A-Za-z0-9+/=]{512,}"`)

// messageParts is a message's content sorted by kind.
type messageParts struct {
	text     string
	thinking string
	calls    []contentBlock
	results  []contentBlock
}

// splitMessage reads a message's content, which is either a plain string or
// an array of blocks.
func splitMessage(raw json.RawMessage) messageParts {
	var parts messageParts
	var plain string
	if json.Unmarshal(raw, &plain) == nil {
		parts.text = plain
		return parts
	}
	var blocks []contentBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return parts
	}
	var text, thinking strings.Builder
	for _, block := range blocks {
		switch block.Type {
		case "text":
			text.WriteString(block.Text + "\n")
		case "image":
			text.WriteString(imageMarker + "\n")
		case "thinking":
			thinking.WriteString(block.Thinking + "\n")
		case "tool_use":
			parts.calls = append(parts.calls, block)
		case "tool_result":
			parts.results = append(parts.results, block)
		}
	}
	parts.text = text.String()
	parts.thinking = strings.TrimSpace(thinking.String())
	return parts
}

// resultText is a tool result as text: the string it is, or its text blocks
// with any image replaced by a marker.
func resultText(raw json.RawMessage) string {
	var plain string
	if json.Unmarshal(raw, &plain) == nil {
		return strings.TrimSpace(plain)
	}
	var blocks []contentBlock
	if json.Unmarshal(raw, &blocks) != nil {
		// An unknown shape is kept as it is rather than dropped.
		return inlineImage.ReplaceAllString(strings.TrimSpace(string(raw)), `${1}[base64 omitted]"`)
	}
	lines := make([]string, 0, len(blocks))
	for _, block := range blocks {
		switch block.Type {
		case "text":
			lines = append(lines, block.Text)
		case "image":
			lines = append(lines, imageMarker)
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// turnBuilder accumulates a transcript's turns.
//
// A record's step index is its line number, and its text and thinking stay the
// first turn of that step, as they always were. Each tool call in the record
// follows as a turn of its own under the same step, and the result — which
// arrives in a later record — is filled into the call it answers, so a tool
// execution reads as one turn: name, arguments, output.
type turnBuilder struct {
	turns     []provider.TurnInfo
	calls     map[string]int // tool_use id → index of its turn
	firstUser int            // index of the first user turn, or -1
	step      int
}

func (b *turnBuilder) add(line []byte) {
	b.step++
	var rec transcriptRecord
	if json.Unmarshal(line, &rec) != nil {
		return
	}

	harnessError := rec.Type == "system" && (rec.Subtype == "api_error" || rec.Level == "error")
	role := "assistant"
	switch {
	case rec.Type == "user" || rec.Role == "user" || rec.Message.Role == "user":
		role = "user"
	case harnessError:
		role = "system"
	case rec.Type != "assistant" && rec.Type != "model" && rec.Role != "assistant" && rec.Message.Role != "assistant":
		return
	}

	parts := splitMessage(rec.Message.Content)
	content := firstNonEmpty(rec.Content, rec.Text, parts.text)
	content = strings.TrimSpace(content)
	if role == "user" && isLocalCommand(content) {
		role = "system"
	}
	if harnessError && content == "" {
		content = harnessErrorText(rec.Error)
	}

	// Left as the zero time when the record carries none: reporting now()
	// would sort an undated turn ahead of everything real.
	stamp := provider.ParseTimestamp(rec.Timestamp, rec.CreatedAt)

	if content != "" || parts.thinking != "" {
		if role == "user" && b.firstUser < 0 {
			b.firstUser = len(b.turns)
		}
		b.turns = append(b.turns, provider.TurnInfo{
			StepIndex:      b.step,
			Role:           role,
			Content:        content,
			Timestamp:      stamp,
			Thinking:       parts.thinking,
			IsHarnessError: harnessError,
		})
	}
	for _, call := range parts.calls {
		b.calls[call.ID] = len(b.turns)
		turn := provider.TurnInfo{StepIndex: b.step, Role: "tool", ToolCall: call.Name, Timestamp: stamp}
		if json.Valid(call.Input) {
			turn.ToolArguments = call.Input
		}
		b.turns = append(b.turns, turn)
	}
	for _, result := range parts.results {
		text := resultText(result.Content)
		if index, ok := b.calls[result.ToolUseID]; ok {
			b.turns[index].Content = text
			continue
		}
		// A result whose call is not in this file (a resumed or compacted
		// session) still happened; keep it where it was recorded.
		if text != "" {
			b.turns = append(b.turns, provider.TurnInfo{
				StepIndex: b.step, Role: "tool", ToolCall: "tool_result", Content: text, Timestamp: stamp,
			})
		}
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// isLocalCommand reports a user record that is really the CLI's own output
// for a slash command, which is system context rather than something said.
func isLocalCommand(content string) bool {
	return strings.HasPrefix(content, "<local-command-caveat>") ||
		strings.HasPrefix(content, "<command-name>") ||
		strings.HasPrefix(content, "<local-command-stdout>")
}

func harnessErrorText(detail any) string {
	if encoded, err := json.Marshal(detail); err == nil {
		return fmt.Sprintf("[Harness Error: %s]", encoded)
	}
	return fmt.Sprintf("[Harness Error: %v]", detail)
}

// readClaudeTurns returns the parsed turns and the total number of non-empty
// transcript records seen, which is the exact message count for the summary.
func readClaudeTurns(path string, limit int) ([]provider.TurnInfo, int) {
	if path == "" {
		return nil, 0
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0
	}
	defer f.Close()

	builder := &turnBuilder{calls: map[string]int{}, firstUser: -1}
	r := bufio.NewReaderSize(f, 64*1024)
	var lineBuf bytes.Buffer
	for {
		part, isPrefix, err := r.ReadLine()
		lineBuf.Write(part)
		if err != nil {
			break
		}
		if isPrefix {
			continue
		}
		line := bytes.TrimSpace(lineBuf.Bytes())
		if len(line) > 0 {
			builder.add(line)
		}
		lineBuf.Reset()
	}

	all := builder.turns
	if limit <= 0 || len(all) <= limit {
		return all, builder.step
	}
	turns := all[len(all)-limit:]
	if first := builder.firstUser; first >= 0 && first < len(all)-limit {
		turns = append([]provider.TurnInfo{all[first]}, turns...)
	}
	return turns, builder.step
}
