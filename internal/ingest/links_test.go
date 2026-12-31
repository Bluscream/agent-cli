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
// Extra statements can add to it.
func t3Fixture(t *testing.T, home, threadID, claudeSession string, extra ...string) {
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
  ordinal INTEGER, type TEXT, status TEXT, updated_at TEXT, payload_json TEXT, provider_thread_id TEXT);
CREATE TABLE orchestration_v2_projection_provider_threads(provider_thread_id TEXT PRIMARY KEY,
  thread_id TEXT, driver TEXT, payload_json TEXT);
INSERT INTO projection_projects VALUES('p1','proj','/work/proj');
INSERT INTO orchestration_v2_projection_threads VALUES
 ('` + threadID + `','p1','The thread title','2026-11-01T10:00:00.000Z','2026-11-01T10:00:00.000Z',NULL,'{}');
INSERT INTO orchestration_v2_projection_messages VALUES
 ('m1','` + threadID + `','user','2026-11-01T10:00:01.000Z','2026-11-01T10:00:01.000Z','{"text":"first question"}'),
 ('m2','` + threadID + `','assistant','2026-11-01T10:00:05.000Z','2026-11-01T10:00:05.000Z','{"text":"first answer"}');
INSERT INTO orchestration_v2_projection_turn_items VALUES
 ('i1','` + threadID + `',1,'user_message','completed','2026-11-01T10:00:01.000Z','{"messageId":"m1"}','pt1'),
 ('i2','` + threadID + `',2,'command_execution','completed','2026-11-01T10:00:02.000Z','{"input":"make deploy-all","output":"deployed"}','pt1'),
 ('i3','` + threadID + `',3,'assistant_message','completed','2026-11-01T10:00:05.000Z','{"messageId":"m2"}','pt1');
INSERT INTO orchestration_v2_projection_provider_threads VALUES
 ('pt1','` + threadID + `','claudeAgent','{"nativeThreadRef":{"nativeId":"` + claudeSession + `"}}');
` + strings.Join(extra, "\n")
	if out, err := exec.Command("sqlite3", filepath.Join(dir, "statev2.sqlite"), sql).CombinedOutput(); err != nil {
		t.Fatalf("t3 fixture: %v %s", err, out)
	}
}

// secondAgent continues the thread with an agent whose own transcript is not
// on this machine: a question, a command and an answer under provider thread pt2.
func secondAgent(threadID string) string {
	return `
INSERT INTO orchestration_v2_projection_messages VALUES
 ('m3','` + threadID + `','user','2026-11-01T11:00:01.000Z','2026-11-01T11:00:01.000Z','{"text":"second question"}'),
 ('m4','` + threadID + `','assistant','2026-11-01T11:00:05.000Z','2026-11-01T11:00:05.000Z','{"text":"second answer"}');
INSERT INTO orchestration_v2_projection_turn_items VALUES
 ('i4','` + threadID + `',4,'user_message','completed','2026-11-01T11:00:01.000Z','{"messageId":"m3"}','pt2'),
 ('i5','` + threadID + `',5,'command_execution','completed','2026-11-01T11:00:02.000Z','{"input":"other-agent-cmd","output":"ok"}','pt2'),
 ('i6','` + threadID + `',6,'assistant_message','completed','2026-11-01T11:00:05.000Z','{"messageId":"m4"}','pt2');
INSERT INTO orchestration_v2_projection_provider_threads VALUES
 ('pt2','` + threadID + `','antigravity','{"nativeThreadRef":{"nativeId":"dddddddd-4444-4444-8444-444444444444"}}');`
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

func (f *fakeQdrant) pointsInThread(threadID string) map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	perProvider := map[string]int{}
	for _, p := range f.points {
		if p.T3ThreadID == threadID {
			perProvider[p.Provider]++
		}
	}
	return perProvider
}

const (
	dupSession = "aaaaaaaa-1111-4111-8111-111111111111"
	dupThread  = "bbbbbbbb-2222-4222-8222-222222222222"
	soloClaude = "cccccccc-3333-4333-8333-333333333333"
)

// A thread T3 Code ran with the Claude agent exists in both stores. The
// agent's own transcript is published, tagged with the thread; T3 adds nothing.
func TestAgentTranscriptIsCanonicalAndTaggedWithItsThread(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, dupSession, "first question", "first answer")
	claudeFixture(t, home, soloClaude, "unrelated question", "unrelated answer")
	t3Fixture(t, home, dupThread, dupSession)
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)

	result, err := Run(context.Background(), cfg, Options{})
	if err != nil || result.Failed != 0 {
		t.Fatalf("result = %+v, %v", result, err)
	}
	native := fake.pointsFor("claude", dupSession)
	if len(native) != 2 {
		t.Fatalf("agent transcript has %d points, want 2", len(native))
	}
	for _, p := range native {
		if p.T3ThreadID != dupThread || p.T3Title != "The thread title" {
			t.Errorf("point not tagged with its thread: %+v", p)
		}
	}
	if got := fake.pointsFor("t3", dupThread); len(got) != 0 {
		t.Errorf("T3 published %d points of a thread its agent's transcript covers", len(got))
	}
	for _, p := range fake.pointsFor("claude", soloClaude) {
		if p.T3ThreadID != "" || p.T3Title != "" {
			t.Errorf("a conversation T3 never ran is tagged: %+v", p)
		}
	}

	// Nothing changed: the covered thread must not be re-read into a report.
	again, err := Run(context.Background(), cfg, Options{})
	if err != nil || again.Published != 0 || again.Skipped != 3 {
		t.Errorf("second pass = %+v, %v", again, err)
	}
}

// A session continued outside T3 has turns T3 never saw. They are published
// like the rest, under the same thread tag.
func TestSessionContinuedOutsideItsThreadIsPublishedWhole(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, dupSession, "first question", "first answer", "asked later in the terminal", "answered there")
	t3Fixture(t, home, dupThread, dupSession)
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)

	if _, err := Run(context.Background(), cfg, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := fake.pointsInThread(dupThread); got["claude"] != 4 || got["t3"] != 0 {
		t.Fatalf("thread holds %v, want all four of the agent's turns and none of T3's", got)
	}
}

// One thread, two agents: the Claude part comes from Claude's transcript, the
// other agent's part — its transcript is not on this machine — from T3. One
// filter on the thread id finds both, and no turn is stored twice.
func TestThreadPartWithNoAgentTranscriptComesFromT3(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, dupSession, "first question", "first answer")
	t3Fixture(t, home, dupThread, dupSession, secondAgent(dupThread))
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)

	if _, err := Run(context.Background(), cfg, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := fake.pointsInThread(dupThread); got["claude"] != 2 || got["t3"] != 3 {
		t.Fatalf("thread holds %v, want 2 from claude and 3 from t3", got)
	}
	seen := map[string]string{}
	for _, p := range fake.pointsFor("t3", dupThread) {
		if strings.Contains(p.Content, "first") || strings.Contains(p.Content, "make deploy-all") {
			t.Errorf("T3 published a turn the Claude transcript covers: %q", p.Content)
		}
		seen[p.Content] = p.Provider
	}
	if _, ok := seen["second question"]; !ok {
		t.Errorf("the other agent's turns are missing: %v", seen)
	}
	// The other agent's messages keep the step they have in the whole thread.
	fake.mu.Lock()
	_, kept := fake.points[pointID("t3", dupThread, 2, 0)]
	fake.mu.Unlock()
	if !kept {
		t.Error("the uncovered message moved to a different point id")
	}

	detail, err := RemoteConversation(context.Background(), cfg, dupThread)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, turn := range detail.Turns {
		if turn.Role == "user" || turn.Role == "assistant" {
			order = append(order, turn.Content)
		}
	}
	if strings.Join(order, "|") != "first question|first answer|second question|second answer" {
		t.Errorf("remote read of the thread = %v", order)
	}
}

// What T3 published before the agent's transcript was is removed — after a
// dry run has named it without touching it, and never another machine's points.
func TestSupersededThreadPointsAreRemovedAfterADryRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t3Fixture(t, home, dupThread, dupSession, secondAgent(dupThread))
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)

	// With no agent transcript on the machine, T3's record is all there is.
	if _, err := Run(context.Background(), cfg, Options{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.pointsFor("t3", dupThread)) != 6 {
		t.Fatalf("fixture published %d points, want 6", len(fake.pointsFor("t3", dupThread)))
	}
	fake.mu.Lock()
	fake.points["00000000-0000-8000-8000-00000000cafe"] = Payload{
		Provider: "t3", SessionID: dupThread, Hostname: "another-machine", Content: "theirs",
	}
	fake.mu.Unlock()
	claudeFixture(t, home, dupSession, "first question", "first answer")

	dry, err := Run(context.Background(), cfg, Options{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Replaced != 1 || dry.RemovedPoints != 6 {
		t.Fatalf("dry run reported %d threads / %d points, want 1/6 (%+v)", dry.Replaced, dry.RemovedPoints, dry)
	}
	var named bool
	for _, d := range dry.Details {
		if d.Provider == "t3" && d.ID == dupThread && d.Removed == 6 && d.Points == 3 {
			named = true
		}
	}
	if !named {
		t.Errorf("dry run did not name the thread, what goes and what stays: %+v", dry.Details)
	}
	if len(fake.deleteFilters) != 0 || len(fake.pointsFor("t3", dupThread)) != 7 {
		t.Fatal("a dry run deleted points")
	}

	real, err := Run(context.Background(), cfg, Options{})
	if err != nil || real.Failed != 0 {
		t.Fatalf("%+v %v", real, err)
	}
	if real.Replaced != 1 || real.RemovedPoints != 6 {
		t.Errorf("result = %+v", real)
	}
	var ours, theirs int
	for _, p := range fake.pointsFor("t3", dupThread) {
		if p.Hostname == "another-machine" {
			theirs++
			continue
		}
		ours++
		if strings.Contains(p.Content, "first") || strings.Contains(p.Content, "make deploy-all") {
			t.Errorf("a covered turn is still stored under T3: %q", p.Content)
		}
	}
	if ours != 3 || theirs != 1 {
		t.Errorf("T3 points: %d ours, %d another machine's; want 3 and 1", ours, theirs)
	}
	if len(fake.pointsFor("claude", dupSession)) != 2 || fake.unfilteredDeletes != 0 {
		t.Error("the agent transcript is not stored, or a delete had no filter")
	}

	deletes := len(fake.deleteFilters)
	again, err := Run(context.Background(), cfg, Options{})
	if err != nil || again.Replaced != 0 || len(fake.deleteFilters) != deletes {
		t.Errorf("steady state still removes: %+v %v", again, err)
	}
}

// T3's copy must outlive a pass that did not store the agent's transcript.
func TestThreadIsPublishedWholeUntilItsAgentTranscriptIsStored(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, dupSession, "first question", "first answer")
	t3Fixture(t, home, dupThread, dupSession)
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)

	// A pass that never reads Claude's transcripts has not stored the session.
	if _, err := Run(context.Background(), cfg, Options{Provider: "t3"}); err != nil {
		t.Fatal(err)
	}
	if got := fake.pointsFor("t3", dupThread); len(got) != 3 {
		t.Fatalf("T3 published %d points, want the whole thread (3)", len(got))
	}
	if _, err := Run(context.Background(), cfg, Options{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.pointsFor("t3", dupThread)) != 0 || len(fake.pointsFor("claude", dupSession)) != 2 {
		t.Fatal("a full pass did not hand the thread over to the agent transcript")
	}
}

// Renaming the thread must reach points whose transcript did not change.
func TestThreadRenameRetagsTheAgentTranscript(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, dupSession, "first question", "first answer")
	t3Fixture(t, home, dupThread, dupSession)
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)
	if _, err := Run(context.Background(), cfg, Options{}); err != nil {
		t.Fatal(err)
	}

	db := filepath.Join(home, ".t3", "userdata", "statev2.sqlite")
	if out, err := exec.Command("sqlite3", db, `UPDATE orchestration_v2_projection_threads SET title = 'Renamed';`).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if _, err := Run(context.Background(), cfg, Options{}); err != nil {
		t.Fatal(err)
	}
	for _, p := range fake.pointsFor("claude", dupSession) {
		if p.T3Title != "Renamed" {
			t.Errorf("t3_title = %q after the rename", p.T3Title)
		}
	}
}

// A record written before the reader learned tool calls must not count as
// up to date, or existing collections would never gain them.
func TestOlderReaderVersionIsRepublished(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, soloClaude, "a question", "an answer")
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)
	if _, err := Run(context.Background(), cfg, Options{Provider: "claude"}); err != nil {
		t.Fatal(err)
	}

	store := loadOffsets(cfg.OffsetsFile)
	key := offsetKey("claude", soloClaude)
	record := store.Records[key]
	if record.Variant == "" {
		t.Fatal("no reader version was recorded")
	}
	record.Variant = ""
	store.Records[key] = record
	if err := store.save(); err != nil {
		t.Fatal(err)
	}

	again, err := Run(context.Background(), cfg, Options{Provider: "claude"})
	if err != nil || again.Published != 1 {
		t.Fatalf("a pre-upgrade record was treated as current: %+v %v", again, err)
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
	if tool.ToolName != "command_execution" || tool.Role != "tool" || tool.StepIndex != 0 || tool.T3ThreadID != dupThread {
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
		if got := pointContent(c.turn, nil); got != c.want {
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

// The Codex reader leaves out tool calls, so letting its transcript cover a
// thread removed the commands from the collection.
func TestCodexSessionDoesNotReplaceTheThread(t *testing.T) {
	links := &sessionLinks{byHost: map[string][]provider.LinkedSession{
		offsetKey("t3", dupThread): {
			{Provider: "codex", SessionID: "codex-session", HostID: dupThread},
			{Provider: "claude", SessionID: dupSession, HostID: dupThread},
		},
	}}
	host, err := provider.Get("t3")
	if err != nil {
		t.Fatal(err)
	}
	item := workItem{provider: host, summary: provider.ConversationSummary{Provider: "t3", ID: dupThread}}
	how := links.planFor(item, func(string) bool { return true })
	if len(how.covered) != 1 || how.covered[0].Provider != "claude" {
		t.Fatalf("covered = %+v, want only the claude session", how.covered)
	}
}
