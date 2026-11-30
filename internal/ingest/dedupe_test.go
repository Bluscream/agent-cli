package ingest

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentcli.local/ai/internal/provider"
	_ "agentcli.local/ai/internal/provider/t3"
)

// t3Fixture writes a T3 Code database under home holding one thread that ran
// the given Claude session: the user's message, one command, and the reply.
func t3Fixture(t *testing.T, home, threadID, claudeSession string) {
	t.Helper()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 unavailable")
	}
	dir := filepath.Join(home, ".t3", "userdata")
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	sql := `
CREATE TABLE projection_projects(project_id TEXT, title TEXT, workspace_root TEXT);
CREATE TABLE orchestration_v2_projection_threads(thread_id TEXT, project_id TEXT, title TEXT,
  created_at TEXT, updated_at TEXT, deleted_at TEXT, payload_json TEXT);
CREATE TABLE orchestration_v2_projection_messages(message_id TEXT, thread_id TEXT, role TEXT,
  created_at TEXT, updated_at TEXT, payload_json TEXT);
CREATE TABLE orchestration_v2_projection_turn_items(turn_item_id TEXT PRIMARY KEY, thread_id TEXT,
  ordinal INTEGER, type TEXT, status TEXT, updated_at TEXT, payload_json TEXT);
CREATE TABLE orchestration_v2_projection_provider_threads(provider_thread_id TEXT PRIMARY KEY,
  thread_id TEXT, driver TEXT, payload_json TEXT);
INSERT INTO projection_projects VALUES('p1','proj','/work/proj');
INSERT INTO orchestration_v2_projection_threads VALUES
 ('` + threadID + `','p1','The thread title','2026-11-01T10:00:00.000Z','2026-11-01T10:00:00.000Z',NULL,'{}');
INSERT INTO orchestration_v2_projection_messages VALUES
 ('m1','` + threadID + `','user','2026-11-01T10:00:01.000Z','2026-11-01T10:00:01.000Z','{"text":"first question"}'),
 ('m2','` + threadID + `','assistant','2026-11-01T10:00:05.000Z','2026-11-01T10:00:05.000Z','{"text":"first answer"}');
INSERT INTO orchestration_v2_projection_turn_items VALUES
 ('i1','` + threadID + `',1,'user_message','completed','2026-11-01T10:00:01.000Z','{"messageId":"m1"}'),
 ('i2','` + threadID + `',2,'command_execution','completed','2026-11-01T10:00:02.000Z','{"input":"make deploy-all","output":"deployed"}'),
 ('i3','` + threadID + `',3,'assistant_message','completed','2026-11-01T10:00:05.000Z','{"messageId":"m2"}');
INSERT INTO orchestration_v2_projection_provider_threads VALUES
 ('pt1','` + threadID + `','claudeAgent','{"nativeThreadRef":{"nativeId":"` + claudeSession + `"}}');`
	if out, err := exec.Command("sqlite3", filepath.Join(dir, "statev2.sqlite"), sql).CombinedOutput(); err != nil {
		t.Fatalf("t3 fixture: %v %s", err, out)
	}
}

func (f *fakeQdrant) pointsFor(providerName, session string) []Payload {
	f.mu.Lock()
	defer f.mu.Unlock()
	var found []Payload
	for _, p := range f.points {
		if p.Provider == providerName && p.SessionID == session {
			found = append(found, p)
		}
	}
	return found
}

const (
	dupSession = "aaaaaaaa-1111-4111-8111-111111111111"
	dupThread  = "bbbbbbbb-2222-4222-8222-222222222222"
	soloClaude = "cccccccc-3333-4333-8333-333333333333"
)

// A conversation T3 Code ran with the Claude agent exists in both providers'
// stores. Only T3's copy may be published.
func TestSessionHeldByAnotherProviderIsNotPublished(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, dupSession, "first question", "first answer")
	claudeFixture(t, home, soloClaude, "unrelated question", "unrelated answer")
	t3Fixture(t, home, dupThread, dupSession)
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)

	result, err := Run(context.Background(), cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Failed != 0 || result.Duplicates != 1 || result.Published != 2 {
		t.Fatalf("result = %+v", result)
	}
	if got := fake.pointsFor("claude", dupSession); len(got) != 0 {
		t.Errorf("the agent-side copy was published: %d points", len(got))
	}
	if got := fake.pointsFor("claude", soloClaude); len(got) != 2 {
		t.Errorf("an unrelated Claude conversation has %d points, want 2", len(got))
	}
	t3Points := fake.pointsFor("t3", dupThread)
	if len(t3Points) != 3 {
		t.Fatalf("T3 thread has %d points, want 3 (two messages and a command): %+v", len(t3Points), t3Points)
	}

	// Narrowing the pass to the agent's own provider must not bring it back.
	narrowed, err := Run(context.Background(), cfg, Options{Provider: "claude", Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if narrowed.Duplicates != 1 || len(fake.pointsFor("claude", dupSession)) != 0 {
		t.Errorf("--provider claude published the duplicate: %+v", narrowed)
	}
}

// The tool call reaches the collection with the command that was run, under
// the message's step so the message points keep their ids.
func TestToolExecutionIsStoredWithItsArguments(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t3Fixture(t, home, dupThread, dupSession)
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)

	if _, err := Run(context.Background(), cfg, Options{Provider: "t3"}); err != nil {
		t.Fatal(err)
	}
	var tool *Payload
	for _, p := range fake.pointsFor("t3", dupThread) {
		if p.ToolName != "" {
			tool = &p
		}
	}
	if tool == nil {
		t.Fatal("no tool point was stored")
	}
	if tool.ToolName != "command_execution" || tool.Role != "tool" || tool.StepIndex != 0 {
		t.Errorf("tool point = %+v", *tool)
	}
	if !strings.Contains(tool.Content, "make deploy-all") || !strings.Contains(tool.Content, "deployed") {
		t.Errorf("tool content lacks the command or its output: %q", tool.Content)
	}

	fake.mu.Lock()
	_, userStored := fake.points[pointID("t3", dupThread, 0, 0)]
	_, toolStored := fake.points[pointID("t3", dupThread, 0, 1)]
	_, replyStored := fake.points[pointID("t3", dupThread, 1, 0)]
	fake.mu.Unlock()
	if !userStored || !toolStored || !replyStored {
		t.Errorf("point ids moved: user=%v tool=%v reply=%v", userStored, toolStored, replyStored)
	}
}

// What an earlier pass published for a session that turns out to be a
// duplicate is removed — after a dry run has said so without touching it.
func TestAlreadyPublishedDuplicateIsRetired(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, dupSession, "first question", "first answer")
	claudeFixture(t, home, soloClaude, "unrelated question", "unrelated answer")
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)

	// Before T3 knows the session, it is an ordinary Claude conversation.
	if _, err := Run(context.Background(), cfg, Options{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.pointsFor("claude", dupSession)) != 2 {
		t.Fatal("fixture was not published")
	}
	t3Fixture(t, home, dupThread, dupSession)

	dry, err := Run(context.Background(), cfg, Options{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Retired != 1 || dry.RemovedPoints != 2 {
		t.Fatalf("dry run reported %d retired / %d points, want 1/2 (%+v)", dry.Retired, dry.RemovedPoints, dry)
	}
	var named bool
	for _, d := range dry.Details {
		if d.Provider == "claude" && d.ID == dupSession && d.DuplicateOf == "t3:"+dupThread && d.Removed == 2 {
			named = true
		}
	}
	if !named {
		t.Errorf("dry run did not name the duplicate and its owner: %+v", dry.Details)
	}
	if len(fake.pointsFor("claude", dupSession)) != 2 || len(fake.deleteFilters) != 0 {
		t.Fatal("a dry run deleted points")
	}

	real, err := Run(context.Background(), cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if real.Retired != 1 || real.RemovedPoints != 2 || real.Failed != 0 {
		t.Fatalf("result = %+v", real)
	}
	if got := fake.pointsFor("claude", dupSession); len(got) != 0 {
		t.Errorf("%d duplicate points remain", len(got))
	}
	if len(fake.pointsFor("claude", soloClaude)) != 2 {
		t.Error("an unrelated conversation's points were removed")
	}
	if len(fake.pointsFor("t3", dupThread)) != 3 {
		t.Error("the canonical copy is not stored")
	}
	if fake.unfilteredDeletes != 0 {
		t.Error("a delete was sent without a filter")
	}
	if store := loadOffsets(cfg.OffsetsFile); len(store.Records) != 2 {
		t.Errorf("offset store tracks %d conversations, want the T3 thread and the unrelated one", len(store.Records))
	}

	// Nothing left to retire: a further pass asks the collection nothing about it.
	counts := len(fake.countFilters)
	again, err := Run(context.Background(), cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if again.Retired != 0 || again.Duplicates != 1 || len(fake.countFilters) != counts {
		t.Errorf("steady state still retires or counts: %+v", again)
	}
}

// The duplicate must outlive a pass that did not manage to store its
// replacement, or the conversation would be in the collection zero times.
func TestDuplicateIsKeptUntilTheCanonicalCopyIsStored(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, dupSession, "first question", "first answer")
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)
	if _, err := Run(context.Background(), cfg, Options{}); err != nil {
		t.Fatal(err)
	}
	t3Fixture(t, home, dupThread, dupSession)

	// A pass that never reads T3's conversations cannot have stored the thread.
	result, err := Run(context.Background(), cfg, Options{Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Retired != 0 || len(fake.pointsFor("claude", dupSession)) != 2 {
		t.Fatalf("duplicate removed before its replacement existed: %+v", result)
	}

	if _, err := Run(context.Background(), cfg, Options{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.pointsFor("claude", dupSession)) != 0 || len(fake.pointsFor("t3", dupThread)) != 3 {
		t.Fatal("a full pass did not swap the duplicate for the canonical copy")
	}
}

func TestToolArgumentsJoinOnlyToolResults(t *testing.T) {
	args := json.RawMessage(`{"command":"ls"}`)
	cases := []struct {
		turn provider.TurnInfo
		want string
	}{
		{provider.TurnInfo{Role: "tool", Content: " out ", ToolArguments: args}, "{\"command\":\"ls\"}\nout"},
		{provider.TurnInfo{Role: "tool", ToolArguments: args}, `{"command":"ls"}`},
		{provider.TurnInfo{Role: "tool", Content: "out"}, "out"},
		// A call recorded apart from its result keeps its existing identity.
		{provider.TurnInfo{Role: "assistant", ToolCall: "x", ToolArguments: args}, ""},
		{provider.TurnInfo{Role: "user", Content: "hi"}, "hi"},
	}
	for _, c := range cases {
		if got := pointContent(c.turn); got != c.want {
			t.Errorf("pointContent(%+v) = %q, want %q", c.turn, got, c.want)
		}
	}
}

// T3 Code writes logs beside its database without pause. Those must not start
// a pass; a write to the database must.
func TestWatchIgnoresWritesBesideTheDatabase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t3Fixture(t, home, dupThread, dupSession)
	cfg := testConfig(t, newFakeQdrant(t))
	dir := filepath.Join(home, ".t3", "userdata")

	const debounce = 20 * time.Millisecond
	w, err := NewWatcher(cfg, Options{Provider: "t3", DryRun: true}, debounce)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	passes := make(chan struct{}, 16)
	w.OnPass = func(*Result, error) { passes <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = w.Run(ctx) }()
	<-passes // the initial pass

	for _, name := range []string{"logs/server.trace.ndjson", "settings.json", "newdir/file"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("noise"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-passes:
		t.Fatal("a write beside the database started a pass")
	case <-time.After(15 * debounce):
	}

	if err := os.WriteFile(filepath.Join(dir, "statev2.sqlite-wal"), []byte("frame"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-passes:
	case <-time.After(2 * time.Second):
		t.Fatal("a database write did not start a pass")
	}
}
