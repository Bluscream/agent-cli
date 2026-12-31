package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (f *fakeQdrant) holding(text string) int {
	count := 0
	for _, p := range f.snapshot() {
		if strings.Contains(p.Content, text) {
			count++
		}
	}
	return count
}

// continuation adds a question and an answer at the given hour, by an agent
// without a transcript on this machine.
func continuation(threadID, hour, name string) string {
	at := "'2026-11-01T" + hour + ":00:0"
	return `
INSERT INTO orchestration_v2_projection_messages VALUES
 ('q` + name + `','` + threadID + `','user',` + at + `1.000Z',` + at + `1.000Z','{"text":"` + name + ` question"}'),
 ('a` + name + `','` + threadID + `','assistant',` + at + `5.000Z',` + at + `5.000Z','{"text":"` + name + ` answer"}');
INSERT INTO orchestration_v2_projection_turn_items VALUES
 ('iq` + name + `','` + threadID + `',14,'user_message','completed',` + at + `1.000Z','{"messageId":"q` + name + `"}','pt9'),
 ('ia` + name + `','` + threadID + `',16,'assistant_message','completed',` + at + `5.000Z','{"messageId":"a` + name + `"}','pt9');
INSERT INTO orchestration_v2_projection_provider_threads VALUES
 ('pt9','` + threadID + `','antigravity','{"nativeThreadRef":{"nativeId":"eeeeeeee-4444-4444-8444-444444444444"}}');`
}

// Both machines continued the copy. The one whose turns are older used to
// publish none of them, and verify called that healthy.
func TestDivergentContinuationsAreBothPublished(t *testing.T) {
	first := t.TempDir()
	t.Setenv("HOME", first)
	t3Fixture(t, first, dupThread, dupSession, continuation(dupThread, "12", "bazzite"))
	fake := newFakeQdrant(t)
	cfgFirst, _ := publishAs(t, fake, "first")
	before := fake.snapshot()

	second := t.TempDir()
	t.Setenv("HOME", second)
	t3Fixture(t, second, dupThread, dupSession, continuation(dupThread, "11", "windows"))
	cfg, result := publishAs(t, fake, "second")
	if result.Points != 2 {
		t.Errorf("published %d points, want its own 2 turns", result.Points)
	}
	for text, want := range map[string]int{"windows question": 1, "windows answer": 1, "bazzite question": 1, "first question": 1} {
		if got := fake.holding(text); got != want {
			t.Errorf("%q is stored %d times, want %d", text, got, want)
		}
	}
	for id, payload := range before {
		if fake.snapshot()[id] != payload {
			t.Errorf("point %s of the first machine changed", id)
		}
	}
	report, err := Verify(context.Background(), cfg, VerifyOptions{Deep: true})
	if err != nil || !report.Healthy() || report.StoredPoints != 2 {
		t.Errorf("second machine: verify = %+v, %v", report, err)
	}

	// The first machine's own points are neither stale nor sent under new ids.
	t.Setenv("HOME", first)
	report, err = Verify(context.Background(), cfgFirst, VerifyOptions{Deep: true})
	if err != nil || !report.Healthy() {
		t.Errorf("first machine: verify = %+v, %v", report, err)
	}
	total := len(fake.snapshot())
	if _, err := Run(context.Background(), cfgFirst, Options{Force: true}); err != nil {
		t.Fatal(err)
	}
	if got := len(fake.snapshot()); got != total {
		t.Errorf("publishing again went from %d to %d points", total, got)
	}
}

// Replacing a thread by its agent's transcript deleted all of this machine's
// points and put back only those later than the other machine's.
func TestCoverageChangeKeepsTurnsOnlyThisMachineHas(t *testing.T) {
	homeA := t.TempDir()
	t.Setenv("HOME", homeA)
	t3Fixture(t, homeA, dupThread, dupSession)
	fake := newFakeQdrant(t)
	cfgA, _ := publishAs(t, fake, "A")

	homeB := t.TempDir()
	t.Setenv("HOME", homeB)
	t3Fixture(t, homeB, dupThread, dupSession, secondAgent(dupThread))
	publishAs(t, fake, "B")

	t.Setenv("HOME", homeA)
	dir := filepath.Join(homeA, ".claude/projects/-tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var lines strings.Builder
	for i, m := range [][2]string{
		{"10:00:01", "first question"}, {"10:00:05", "first answer"},
		{"12:00:01", "third question"}, {"12:00:05", "third answer"},
	} {
		role := []string{"user", "assistant"}[i%2]
		line, err := json.Marshal(map[string]any{"type": role, "timestamp": "2026-11-01T" + m[0] + "Z",
			"message": map[string]any{"role": role, "content": m[1]}})
		if err != nil {
			t.Fatal(err)
		}
		lines.Write(append(line, '\n'))
	}
	if err := os.WriteFile(filepath.Join(dir, dupSession+".jsonl"), []byte(lines.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), cfgA, Options{})
	if err != nil || result.Failed != 0 || result.RemovedPoints == 0 {
		t.Fatalf("result = %+v, %v", result, err)
	}
	for _, text := range []string{"first question", "first answer", "second question", "second answer", "third question", "third answer"} {
		if got := fake.holding(text); got != 1 {
			t.Errorf("%q is stored %d times, want 1", text, got)
		}
	}
}

// The same thread recorded by T3 on one machine and by the agent on the other.
func TestAgentTranscriptOfAThreadStoredElsewhereAddsNothing(t *testing.T) {
	point := func(provider, role, at, content string) Point {
		p := Point{ID: provider + at + role, Payload: Payload{Provider: provider, SessionID: provider, Role: role, CreatedAt: "2026-11-01T10:" + at + "Z", Content: content}}
		return p
	}
	var foreign []foreignTurn
	for _, p := range []Point{
		point("t3", "user", "00:01", "please deploy the whole thing"),
		point("t3", "tool", "00:10", "make deploy\ndeployed"),
		point("t3", "assistant", "00:20", "All of it is deployed."),
	} {
		foreign = append(foreign, foreignTurn{id: p.ID, payload: p.Payload, at: parseStamp(p.Payload.CreatedAt), content: plainText(p.Payload.Content)})
	}
	local := []Point{
		point("claude", "user", "00:01", "context\nplease deploy  the whole thing"),
		point("claude", "tool", "00:11", `{"command":"make deploy"}`+"\ndeployed"),
		point("claude", "assistant", "01:30", "All of it is deployed."),
		point("claude", "assistant", "00:15", "Deploying now."),
		point("claude", "user", "00:21", "thanks"),
	}
	kept := onlyHere(local, foreign, "here")
	if len(kept) != 1 || kept[0].Payload.Content != "thanks" || kept[0].ID != local[4].ID {
		t.Fatalf("kept %+v, want only the message nobody else has", kept)
	}
}

// A copy cannot be recognised while the collection cannot be asked, and
// publishing blindly would take over the other machine's points.
func TestFailedCopyLookupPublishesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, soloClaude, "question", "answer")
	fake := newFakeQdrant(t)
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/points/scroll") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fake.handle(w, r)
	}))
	defer broken.Close()
	cfg := testConfig(t, fake)
	working := *cfg.QdrantURL
	cfg.QdrantURL, _ = cfg.QdrantURL.Parse(broken.URL)
	result, err := Run(context.Background(), cfg, Options{})
	if err != nil || result.Failed != 1 || len(fake.snapshot()) != 0 {
		t.Fatalf("result = %+v, %v, %d points", result, err, len(fake.snapshot()))
	}
	cfg.QdrantURL = &working
	if result, err = Run(context.Background(), cfg, Options{}); err != nil || result.Published != 1 {
		t.Fatalf("next pass = %+v, %v", result, err)
	}
}

// A transcript locked for a moment used to count as published, empty.
func TestUnreadableTranscriptIsTriedAgain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	claudeFixture(t, home, soloClaude, "question", "answer")
	path := filepath.Join(home, ".claude/projects/-tmp", soloClaude+".jsonl")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)
	result, err := Run(context.Background(), cfg, Options{})
	if err != nil || result.Failed != 1 {
		t.Fatalf("locked: %+v, %v", result, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	result, err = Run(context.Background(), cfg, Options{})
	if err != nil || result.Published != 1 {
		t.Fatalf("readable again: %+v, %v", result, err)
	}
	for _, p := range fake.snapshot() {
		if p.Title != "question" {
			t.Errorf("title = %q, still the one of the locked file", p.Title)
		}
	}
}

// A pass that is stopped used to forget everything it had published.
func TestStoppedPassRemembersWhatItPublished(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, soloClaude, "question")
	claudeFixture(t, home, dupSession, "question")
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := Run(ctx, cfg, Options{OnProgress: func(ProgressEvent) { cancel() }})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want a cancelled pass", err)
	}
	if got := len(loadOffsets(cfg.OffsetsFile).Records); got != 1 {
		t.Fatalf("%d conversations remembered, want the 1 published", got)
	}
}

func TestLinkedProjectsDirectoryIsReadAndWatched(t *testing.T) {
	home, elsewhere := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, elsewhere, soloClaude, "question")
	if err := os.Mkdir(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(elsewhere, ".claude/projects"), filepath.Join(home, ".claude/projects")); err != nil {
		t.Fatal(err)
	}
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)
	watcher, err := NewWatcher(cfg, Options{Provider: "claude"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	if got := len(watcher.notify.WatchList()); got != 2 {
		t.Errorf("watching %d directories, want projects and the one in it", got)
	}
	if result, err := Run(context.Background(), cfg, Options{}); err != nil || result.Published != 1 {
		t.Fatalf("result = %+v, %v", result, err)
	}
}
