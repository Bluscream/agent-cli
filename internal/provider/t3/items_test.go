package t3

import (
	"os/exec"
	"strings"
	"testing"

	"agentcli.local/ai/internal/provider"
)

// seed runs extra statements against the fixture database.
func seed(t *testing.T, statements string) {
	t.Helper()
	if out, err := exec.Command("sqlite3", dbPath(), statements).CombinedOutput(); err != nil {
		t.Fatalf("seed: %v %s", err, out)
	}
}

// itemsFixture adds a tool-using exchange to thread-aaaa: the user message
// (m1), reasoning, a failing command, a tool that returned an image, then the
// reply (m2). m3 is a server notification with no turn item of its own.
const itemsFixture = `
INSERT INTO orchestration_v2_projection_messages VALUES
 ('m3','thread-aaaa','user','2026-11-01T10:06:00.000Z','2026-11-01T10:06:00.000Z','{"text":"restarted"}');
INSERT INTO orchestration_v2_projection_turn_items VALUES
 ('i1','thread-aaaa',1000001,'user_message','completed','2026-11-01T10:00:01.000Z','{"messageId":"m1","text":"ignored"}'),
 ('i2','thread-aaaa',1000002,'reasoning','completed','2026-11-01T10:00:01.500Z','{"text":"think first","startedAt":"2026-11-01T10:00:01.500Z"}'),
 ('i3','thread-aaaa',1000003,'command_execution','failed','2026-11-01T10:00:01.600Z',
  '{"input":"ls /nope","output":"ls: cannot access","exitCode":2,"startedAt":"2026-11-01T10:00:01.600Z"}'),
 ('i4','thread-aaaa',1000004,'dynamic_tool','completed','2026-11-01T10:00:01.700Z',
  json_object('toolName','Read','input',json_object('file_path','/a.png','limit',9007199254740993),
              'output',json_array(json_object('type','image','source',json_object('type','base64','data',printf('%.*c',600,'A')))))),
 ('i5','thread-aaaa',1000005,'checkpoint','completed','2026-11-01T10:00:01.800Z','{"checkpointId":"c"}'),
 ('i6','thread-aaaa',1000006,'assistant_message','completed','2026-11-01T10:00:02.000Z','{"messageId":"m2"}'),
 ('i7','thread-aaaa',1000007,'file_change','completed','2026-11-01T10:00:03.000Z','{"fileName":"/x.go","diffStr":"+added"}');
`

func TestToolCallsAndReasoningJoinTheTimeline(t *testing.T) {
	fixture(t)
	seed(t, itemsFixture)

	turns, err := New().ReadTurns(provider.ConversationSummary{ID: "thread-aaaa"})
	if err != nil {
		t.Fatal(err)
	}
	type want struct {
		step           int
		role, tool     string
		content, think string
	}
	wants := []want{
		{0, "user", "", "héllo it's\nme", ""},
		{0, "assistant", "", "", "think first"},
		{0, "tool", "command_execution", "ls: cannot access\n[exit code 2]", ""},
		{0, "tool", "Read", `[{"type":"image","source":{"type":"base64","data":"[base64 omitted]"}}]`, ""},
		{1, "assistant", "", "done", ""},
		{1, "tool", "file_change", "+added", ""},
		{2, "user", "", "restarted", ""},
	}
	if len(turns) != len(wants) {
		t.Fatalf("got %d turns, want %d: %+v", len(turns), len(wants), turns)
	}
	for i, w := range wants {
		got := turns[i]
		if got.StepIndex != w.step || got.Role != w.role || got.ToolCall != w.tool || got.Content != w.content || got.Thinking != w.think {
			t.Errorf("turn %d = %+v, want %+v", i, got, w)
		}
	}

	// Arguments stay structured, and a JSON integer beyond float64 survives.
	if got := string(turns[2].ToolArguments); got != `{"command":"ls /nope"}` {
		t.Errorf("command arguments = %s", got)
	}
	if got := string(turns[3].ToolArguments); !strings.Contains(got, "9007199254740993") || !strings.Contains(got, `"/a.png"`) {
		t.Errorf("tool arguments = %s", got)
	}
	if turns[2].Timestamp.IsZero() {
		t.Error("tool turn has no timestamp")
	}
}

// The points already published for a thread are keyed by each message's step.
// Adding tool calls must not move any message to a different step.
func TestMessagesKeepTheirStepWhenToolsAreAdded(t *testing.T) {
	fixture(t)
	before, err := New().ReadTurns(provider.ConversationSummary{ID: "thread-aaaa"})
	if err != nil {
		t.Fatal(err)
	}
	seed(t, itemsFixture)
	after, err := New().ReadTurns(provider.ConversationSummary{ID: "thread-aaaa"})
	if err != nil {
		t.Fatal(err)
	}

	firstInStep := map[int]provider.TurnInfo{}
	for _, turn := range after {
		if _, seen := firstInStep[turn.StepIndex]; !seen {
			firstInStep[turn.StepIndex] = turn
		}
	}
	for _, message := range before {
		got := firstInStep[message.StepIndex]
		if got.Content != message.Content || got.Role != message.Role {
			t.Errorf("step %d now opens with %+v, was the message %+v", message.StepIndex, got, message)
		}
	}
}

func TestNewToolCallChangesTheSummary(t *testing.T) {
	fixture(t)
	before, err := New().ListConversations(provider.HistoryOptions{})
	if err != nil || len(before) != 1 {
		t.Fatalf("%+v %v", before, err)
	}
	seed(t, `INSERT INTO orchestration_v2_projection_turn_items VALUES
 ('i9','thread-aaaa',2000001,'command_execution','running','2026-11-01T10:00:00.000Z','{"input":"sleep 1"}');`)
	after, err := New().ListConversations(provider.HistoryOptions{})
	if err != nil || len(after) != 1 {
		t.Fatalf("%+v %v", after, err)
	}
	if after[0].TotalSizeBytes == before[0].TotalSizeBytes {
		t.Fatal("a new tool call left the change marker untouched, so it would never be ingested")
	}
}

func TestOwnedSessionsNameTheAgentTranscripts(t *testing.T) {
	fixture(t)
	seed(t, itemsFixture+`
INSERT INTO orchestration_v2_projection_threads VALUES
 ('thread:subagent:1','p1','Sub','2026-11-01T10:00:00.000Z','2026-11-01T10:00:00.000Z',NULL,
  '{"lineage":{"relationshipToParent":"subagent"},"forkedFrom":{"type":"node","nodeId":"node:provider:claudeAgent:native-item:task%3Aabc123"}}'),
 ('thread-empty','p1','Empty','2026-11-01T10:00:00.000Z','2026-11-01T10:00:00.000Z',NULL,'{}');
INSERT INTO orchestration_v2_projection_turn_items VALUES
 ('s1','thread:subagent:1',1,'reasoning','completed','2026-11-01T10:00:00.000Z','{"text":"x"}'),
 ('g1','thread-gone',1,'reasoning','completed','2026-11-01T10:00:00.000Z','{"text":"x"}');
INSERT INTO orchestration_v2_projection_provider_threads VALUES
 ('pt1','thread-aaaa','claudeAgent','{"nativeThreadRef":{"nativeId":"11111111-1111-4111-8111-111111111111"}}'),
 ('pt2','thread-aaaa','antigravity','{"nativeThreadRef":{"nativeId":"22222222-2222-4222-8222-222222222222"}}'),
 ('pt3','thread-aaaa','someNewAgent','{"nativeThreadRef":{"nativeId":"33333333"}}'),
 ('pt4','thread-aaaa','claudeAgent','{"nativeThreadRef":null}'),
 ('pt5','thread-gone','claudeAgent','{"nativeThreadRef":{"nativeId":"44444444-4444-4444-8444-444444444444"}}'),
 ('pt6','thread-empty','claudeAgent','{"nativeThreadRef":{"nativeId":"55555555-5555-4555-8555-555555555555"}}');
`)
	owned, err := New().OwnedSessions()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, o := range owned {
		got[o.Provider+"/"+o.SessionID] = o.OwnerID
	}
	want := map[string]string{
		"claude/11111111-1111-4111-8111-111111111111":      "thread-aaaa",
		"antigravity/22222222-2222-4222-8222-222222222222": "thread-aaaa",
		"claude/agent-abc123":                              "thread:subagent:1",
	}
	if len(got) != len(want) {
		t.Fatalf("owned = %v, want %v", got, want)
	}
	for key, ownerID := range want {
		if got[key] != ownerID {
			t.Errorf("%s owned by %q, want %q (all: %v)", key, got[key], ownerID, got)
		}
	}
}

func TestSubagentSessionRejectsOtherNodes(t *testing.T) {
	for _, node := range []string{
		"",
		"node:delegated-task:command%3Amcp%3A1d0a",
		"node:provider:antigravity:native-item:task%3Aabc",
		"node:provider:claudeAgent:native-item:toolu_01",
		"node:provider:claudeAgent:native-item:task%3A",
		"node:provider:claudeAgent:native-item:task%3Aabc%3Athread-root",
		"node:provider:claudeAgent:native-item:task%3A..%2Fescape",
	} {
		if _, session, ok := subagentSession(node); ok {
			t.Errorf("%q mapped to %q", node, session)
		}
	}
}

func TestWatchRootsNarrowToTheDatabase(t *testing.T) {
	fixture(t)
	roots := New().WatchRoots()
	if len(roots) != 1 || roots[0].Dir != dataDir() || roots[0].FilePrefix != "statev2.sqlite" {
		t.Fatalf("roots = %+v", roots)
	}
	t.Setenv("HOME", t.TempDir())
	if got := New().WatchRoots(); len(got) != 0 {
		t.Fatalf("roots without a data directory: %+v", got)
	}
}

func TestNewestActivityListsFirst(t *testing.T) {
	fixture(t)
	seed(t, `INSERT INTO orchestration_v2_projection_threads VALUES
 ('thread-bbbb','p1','Later row, older activity','2026-11-01T10:01:00.000Z','2026-11-01T10:01:00.000Z',NULL,'{}');`)
	// thread-aaaa's row is older, but its streamed reply (10:05) is the newest activity.
	last, err := New().ListConversations(provider.HistoryOptions{Last: true})
	if err != nil || len(last) != 1 || last[0].ID != "thread-aaaa" {
		t.Fatalf("last = %+v, %v", last, err)
	}
}
