package t3

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentcli.local/ai/internal/provider"
)

// fixtureSchema mirrors the columns of T3 Code's statev2.sqlite that are read.
const fixtureSchema = `
CREATE TABLE projection_projects(project_id TEXT, title TEXT, workspace_root TEXT);
CREATE TABLE orchestration_v2_projection_threads(thread_id TEXT, project_id TEXT, title TEXT,
  created_at TEXT, updated_at TEXT, deleted_at TEXT, payload_json TEXT);
CREATE TABLE orchestration_v2_projection_messages(message_id TEXT, thread_id TEXT, role TEXT,
  created_at TEXT, updated_at TEXT, payload_json TEXT);
CREATE TABLE orchestration_v2_projection_turn_items(turn_item_id TEXT PRIMARY KEY, thread_id TEXT,
  ordinal INTEGER, type TEXT, status TEXT, updated_at TEXT, payload_json TEXT, provider_thread_id TEXT);
CREATE TABLE orchestration_v2_projection_provider_threads(provider_thread_id TEXT PRIMARY KEY,
  thread_id TEXT, driver TEXT, payload_json TEXT);
INSERT INTO projection_projects VALUES('p1','proj','/work/proj');
INSERT INTO orchestration_v2_projection_threads VALUES
 ('thread-aaaa','p1','Fix the line','2026-11-01T10:00:00.000Z','2026-11-01T10:00:00.000Z',NULL,
  '{"modelSelection":{"model":"claude-opus-5-5"},"worktreePath":null}'),
 ('thread-gone','p1','Deleted','2026-11-01T10:00:00.000Z','2026-11-01T10:00:00.000Z','2026-11-02T00:00:00.000Z','{}');
INSERT INTO orchestration_v2_projection_messages VALUES
 ('m1','thread-aaaa','user','2026-11-01T10:00:01.000Z','2026-11-01T10:00:01.000Z','{"text":"héllo it''s'||char(10)||'me"}'),
 ('m2','thread-aaaa','assistant','2026-11-01T10:00:02.000Z','2026-11-01T10:05:00.000Z','{"text":"done"}');
`

func fixture(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 unavailable")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".t3", "userdata")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sqlite3", filepath.Join(dir, "statev2.sqlite"), fixtureSchema).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
}

func TestListConversations(t *testing.T) {
	fixture(t)
	got, err := New().ListConversations(provider.HistoryOptions{})
	if err != nil || len(got) != 1 {
		t.Fatalf("conversations: %+v, %v", got, err)
	}
	s := got[0]
	if s.ID != "thread-aaaa" || s.Model != "claude-opus-5-5" || s.WorkspaceDir != "/work/proj" || s.MessagesCount != 2 {
		t.Fatalf("summary: %+v", s)
	}
	// Byte length, not characters: "é" is two bytes.
	if s.TotalSizeBytes != int64(len("héllo it's\nme")+len("done")) {
		t.Fatalf("size %d", s.TotalSizeBytes)
	}
	// The newest message edit is newer than the thread row.
	if s.UpdatedAt.Format("15:04") != "10:05" {
		t.Fatalf("updated %v", s.UpdatedAt)
	}
	none, _ := New().ListConversations(provider.HistoryOptions{Search: "no such title"})
	if len(none) != 0 {
		t.Fatalf("search should not match: %+v", none)
	}
}

func TestGetConversationKeepsFullText(t *testing.T) {
	fixture(t)
	d, err := New().GetConversation("thread-aaaa")
	if err != nil || d == nil || len(d.Turns) != 2 {
		t.Fatalf("detail: %+v, %v", d, err)
	}
	if d.Turns[0].Role != "user" || d.Turns[0].Content != "héllo it's\nme" || d.Turns[1].StepIndex != 1 {
		t.Fatalf("turns: %+v", d.Turns)
	}
	if !strings.Contains(d.InitialPrompt, "héllo") || d.LastResponse != "done" {
		t.Fatalf("endpoints: %q %q", d.InitialPrompt, d.LastResponse)
	}
}

func TestMissingDatabaseIsEmpty(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	got, err := New().ListConversations(provider.HistoryOptions{})
	if err != nil || len(got) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}
