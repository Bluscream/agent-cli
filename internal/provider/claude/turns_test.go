package claude

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// toolTranscript is the shape the Claude Agent SDK writes: one content block
// per record, a tool_use answered by a tool_result in a later user record.
var toolTranscript = strings.Join([]string{
	/* 1 */ `{"type":"user","timestamp":"2026-11-01T10:00:00Z","message":{"role":"user","content":[{"type":"text","text":"look at this"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + strings.Repeat("A", 2000) + `"}}]}}`,
	/* 2 */ `{"type":"assistant","timestamp":"2026-11-01T10:00:01Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"needs a listing"}]}}`,
	/* 3 */ `{"type":"assistant","timestamp":"2026-11-01T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Checking."},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls","big":9007199254740993}},{"type":"tool_use","id":"toolu_2","name":"Read","input":{"file_path":"/a.png"}}]}}`,
	/* 4 */ `{"type":"queue-operation","timestamp":"2026-11-01T10:00:03Z"}`,
	/* 5 */ `{"type":"user","timestamp":"2026-11-01T10:00:04Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"a.txt\nb.txt"}]}}`,
	/* 6 */ `{"type":"user","timestamp":"2026-11-01T10:00:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":[{"type":"text","text":"a picture"},{"type":"image","source":{"type":"base64","data":"` + strings.Repeat("B", 2000) + `"}}]}]}}`,
	/* 7 */ `{"type":"assistant","timestamp":"2026-11-01T10:00:06Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_3","name":"Edit","input":{}}]}}`,
	/* 8 */ `{"type":"user","timestamp":"2026-11-01T10:00:07Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_gone","content":"from before a resume"}]}}`,
	/* 9 */ `{"type":"assistant","timestamp":"2026-11-01T10:00:08Z","message":{"role":"assistant","content":[{"type":"text","text":"Done."}]}}`,
}, "\n") + "\n"

func writeToolTranscript(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(toolTranscript), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestToolCallsCarryArgumentsAndTheirResults(t *testing.T) {
	turns, records, err := readClaudeTurns(writeToolTranscript(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	if records != 9 {
		t.Fatalf("records = %d, want 9", records)
	}
	type want struct {
		step                         int
		role, tool, content, thought string
		args                         string
	}
	wants := []want{
		{1, "user", "", "look at this\n[image omitted]", "", ""},
		{2, "assistant", "", "", "needs a listing", ""},
		{3, "assistant", "", "Checking.", "", ""},
		{3, "tool", "Bash", "a.txt\nb.txt", "", `{"command":"ls","big":9007199254740993}`},
		{3, "tool", "Read", "a picture\n[image omitted]", "", `{"file_path":"/a.png"}`},
		{7, "tool", "Edit", "", "", `{}`},
		{8, "tool", "tool_result", "from before a resume", "", ""},
		{9, "assistant", "", "Done.", "", ""},
	}
	if len(turns) != len(wants) {
		t.Fatalf("got %d turns, want %d: %+v", len(turns), len(wants), turns)
	}
	for i, w := range wants {
		got := turns[i]
		if got.StepIndex != w.step || got.Role != w.role || got.ToolCall != w.tool ||
			got.Content != w.content || got.Thinking != w.thought || string(got.ToolArguments) != w.args {
			t.Errorf("turn %d = %+v (args %s), want %+v", i, got, got.ToolArguments, w)
		}
	}
	for _, turn := range turns {
		if strings.Contains(turn.Content, "AAAA") || strings.Contains(turn.Content, "BBBB") {
			t.Errorf("base64 image data kept in a turn: %.60q", turn.Content)
		}
		if strings.Contains(turn.Content, "[Tool Call:") {
			t.Errorf("the old inline marker is still written: %q", turn.Content)
		}
	}
	if turns[3].Timestamp.IsZero() {
		t.Error("tool turn has no timestamp")
	}
}

// Points already published are keyed by (step, position within the step), and
// the old reader produced at most one turn per record: its text and thinking,
// or just a "[Tool Call: X]" marker. Every record that had a turn must still
// open its step with one, so each stored point is overwritten rather than
// orphaned; and no record that had none may be numbered ahead of one that did.
func TestEveryStepTheOldReaderFilledStillOpensWithATurn(t *testing.T) {
	turns, _, err := readClaudeTurns(writeToolTranscript(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	first := map[int]string{}
	for _, turn := range turns {
		if _, seen := first[turn.StepIndex]; !seen {
			first[turn.StepIndex] = turn.Role
		}
	}
	// Records 1, 2, 3, 7 and 9 produced a turn before (7 as a bare marker).
	for step, role := range map[int]string{1: "user", 2: "assistant", 3: "assistant", 7: "tool", 9: "assistant"} {
		if first[step] != role {
			t.Errorf("step %d opens with %q, want %q", step, first[step], role)
		}
	}
	// A result is folded into its call; it adds no turn at its own step.
	for _, step := range []int{4, 5, 6} {
		if _, ok := first[step]; ok {
			t.Errorf("step %d gained a turn of its own", step)
		}
	}
}

func TestLimitKeepsTheFirstUserTurnAndTheTail(t *testing.T) {
	turns, _, err := readClaudeTurns(writeToolTranscript(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 3 || turns[0].StepIndex != 1 || turns[1].StepIndex != 8 || turns[2].StepIndex != 9 {
		t.Fatalf("limited turns = %+v", turns)
	}
}

func TestPlainStringMessagesAreUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	lines := `{"type":"user","message":{"role":"user","content":"hello"}}
{"type":"user","message":{"role":"user","content":"<command-name>/clear</command-name>"}}
{"type":"system","subtype":"api_error","error":{"status":529}}
`
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	turns, _, err := readClaudeTurns(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 3 || turns[0].Content != "hello" || turns[0].Role != "user" ||
		turns[1].Role != "system" || !turns[2].IsHarnessError || turns[2].Content != `[Harness Error: {"status":529}]` {
		t.Fatalf("turns = %+v", turns)
	}
}
