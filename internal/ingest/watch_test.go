package ingest

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// A file written faster than the debounce (T3 Code's database during a
// streamed reply) must still be ingested: the burst may postpone a pass only
// up to maxWaitFactor debounces, never indefinitely.
func TestWatchPassesDuringContinuousWrites(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, "77777777-7777-4777-8777-777777777777", "hi")
	cfg := testConfig(t, newFakeQdrant(t))

	const debounce = 20 * time.Millisecond
	w, err := NewWatcher(cfg, Options{Provider: "claude", DryRun: true}, debounce)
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

	target := filepath.Join(home, ".claude/projects/-tmp/busy.txt")
	stop := make(chan struct{})
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.WriteFile(target, []byte(strconv.Itoa(i)), 0o600)
			time.Sleep(debounce / 4)
		}
	}()
	defer close(stop)

	select {
	case <-passes:
	case <-time.After(debounce*maxWaitFactor + 2*time.Second):
		t.Fatal("no pass while writes never paused for a full debounce")
	}
}
