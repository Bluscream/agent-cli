package codex

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"agentcli.local/ai/internal/provider"
)

func writeCodexHome(t *testing.T, dir, inserts string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	sql := "CREATE TABLE threads(id,title,created_at,updated_at,cwd,model,rollout_path);" +
		"CREATE TABLE thread_artifacts(thread_id,artifact_type,identity_key,payload,created_at);" + inserts
	if out, err := exec.Command("sqlite3", filepath.Join(dir, "state_5.sqlite"), sql).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
}

// Conversations of a second Codex home (CODEX_HOME=~/.codex_cpa) used to be
// invisible, and with no ~/.codex database nothing was listed at all.
func TestEveryCodexHomeIsRead(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 unavailable")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	cpa, alt := filepath.Join(home, ".codex_cpa"), filepath.Join(home, ".codex_alt")
	// The default home exists but never held a conversation.
	if err := os.Mkdir(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sqlite3", filepath.Join(home, ".codex/state_5.sqlite"), "CREATE TABLE other(x);").CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	writeCodexHome(t, cpa, "INSERT INTO threads VALUES('only-cpa','a',1,30,'','m',''),('both','stale',1,10,'','m','');"+
		"INSERT INTO thread_artifacts VALUES('only-cpa','file','plan.md','xy',5);")
	writeCodexHome(t, alt, "INSERT INTO threads VALUES('both','current',1,20,'','m','');")

	summaries, err := New().ListConversations(provider.HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range summaries {
		got = append(got, s.ID+":"+s.Title)
	}
	if want := []string{"only-cpa:a", "both:current"}; !slices.Equal(got, want) {
		t.Fatalf("listed %v, want %v", got, want)
	}

	last, err := New().ListConversations(provider.HistoryOptions{Last: true})
	if err != nil || len(last) != 1 || last[0].ID != "only-cpa" {
		t.Fatalf("last = %+v, %v", last, err)
	}
	detail, err := New().GetConversation("only-cpa")
	if err != nil || len(detail.Artifacts) != 1 || detail.Artifacts[0].Name != "plan.md" {
		t.Fatalf("detail = %+v, %v", detail, err)
	}
	if roots, want := New().TranscriptRoots(), []string{filepath.Join(alt, "sessions"), filepath.Join(cpa, "sessions")}; !slices.Equal(roots, want) {
		t.Fatalf("TranscriptRoots = %v, want %v", roots, want)
	}
}
