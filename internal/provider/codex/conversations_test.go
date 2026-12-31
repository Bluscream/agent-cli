package codex

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentcli.local/ai/internal/provider"
)

func TestMultilineDatabaseRows(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 unavailable")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".codex")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, sql := range map[string]string{
		"state_5.sqlite":    "CREATE TABLE threads(id,title,created_at,updated_at,cwd,model,rollout_path); INSERT INTO threads VALUES('x','line1'||char(10)||'line2',1,2,'/tmp','model','');",
		"memories_1.sqlite": "CREATE TABLE stage1_outputs(thread_id,raw_memory,rollout_summary,rollout_slug,generated_at); INSERT INTO stage1_outputs VALUES('x','line1'||char(10)||'line2','summary','slug',1);",
	} {
		if out, err := exec.Command("sqlite3", filepath.Join(dir, name), sql).CombinedOutput(); err != nil {
			t.Fatalf("fixture: %v %s", err, out)
		}
	}
	conversations, err := New().ListConversations(provider.HistoryOptions{})
	if err != nil || len(conversations) != 1 || conversations[0].Title != "line1\nline2" {
		t.Fatalf("conversations: %+v, %v", conversations, err)
	}
	memories, err := New().ListMemories()
	if err != nil || len(memories) != 1 || memories[0].Content != "line1\nline2" {
		t.Fatalf("memories: %+v, %v", memories, err)
	}
}

func TestRolloutRetainsFullContent(t *testing.T) {
	content := strings.Repeat("long message 🐈\n", 100)
	line, err := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{"role": "user", "content": []map[string]string{{"type": "input_text", "text": content}}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, append(line, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	turns, _, err := readRolloutTurns(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 || turns[0].Content != strings.TrimSpace(content) {
		t.Fatal("message lost or truncated")
	}
}

// A Codex state database with no thread_artifacts table (releases that keep no
// artifacts) made every conversation unreadable: the artifact query failed and
// took the whole read with it.
func TestConversationReadableWithoutArtifactsTable(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 unavailable")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".codex")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(dir, "rollout.jsonl")
	line := `{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"hello there"}]}}` + "\n"
	if err := os.WriteFile(rollout, []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	sql := "CREATE TABLE threads(id,title,created_at,updated_at,cwd,model,rollout_path); INSERT INTO threads VALUES('thread-x','t',1,2,'','model','" + rollout + "');"
	if out, err := exec.Command("sqlite3", filepath.Join(dir, "state_5.sqlite"), sql).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}

	detail, err := New().GetConversation("thread-x")
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if len(detail.Turns) != 1 || detail.Turns[0].Content != "hello there" || len(detail.Artifacts) != 0 {
		t.Fatalf("detail = %+v", detail)
	}

	summaries, err := New().ListConversations(provider.HistoryOptions{})
	if err != nil || len(summaries) != 1 {
		t.Fatalf("%+v %v", summaries, err)
	}
	turns, err := New().ReadTurns(summaries[0])
	if err != nil || len(turns) != 1 || turns[0].Content != "hello there" {
		t.Fatalf("ReadTurns = %+v, %v", turns, err)
	}
}

// A line longer than 5 MB used to end the reading there without a word.
func TestRolloutWithAHugeLineIsReadToTheEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	line := func(text string) string {
		return `{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"` + text + `"}]}}` + "\n"
	}
	if err := os.WriteFile(path, []byte(line(strings.Repeat("x", 6<<20))+line("after")), 0o600); err != nil {
		t.Fatal(err)
	}
	turns, _, err := readRolloutTurns(path, 0)
	if err != nil || len(turns) != 2 || turns[1].Content != "after" {
		t.Fatalf("%d turns, %v", len(turns), err)
	}
	if turns, _, err := readRolloutTurns(path+".gone", 0); err != nil || len(turns) != 0 {
		t.Fatalf("missing rollout: %d turns, %v", len(turns), err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readRolloutTurns(path, 0); err == nil {
		t.Fatal("an unreadable rollout reported no error")
	}
}
