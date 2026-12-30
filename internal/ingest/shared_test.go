package ingest

import (
	"context"
	"maps"
	"testing"
)

// publishAs runs one pass as the given machine, with an offset store of its own.
func publishAs(t *testing.T, fake *fakeQdrant, hostname string) (*Config, *Result) {
	t.Helper()
	cfg := testConfig(t, fake)
	cfg.Hostname = hostname
	result, err := Run(context.Background(), cfg, Options{})
	if err != nil || result.Failed != 0 {
		t.Fatalf("%s: %+v, %v", hostname, result, err)
	}
	return cfg, result
}

func (f *fakeQdrant) snapshot() map[string]Payload {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.points)
}

// A copied transcript used to overwrite the points of the machine that had
// published it, hostname included.
func TestCopiedTranscriptStaysWithTheMachineThatPublishedIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, soloClaude, "question", "answer")
	fake := newFakeQdrant(t)
	publishAs(t, fake, "first")
	before := fake.snapshot()

	cfg, result := publishAs(t, fake, "second")
	if result.Published != 0 || result.Points != 0 {
		t.Errorf("a wholly stored copy was published: %+v", result)
	}
	if !maps.Equal(before, fake.snapshot()) {
		t.Error("the first machine's points changed")
	}
	report, err := Verify(context.Background(), cfg, VerifyOptions{})
	if err != nil || !report.Healthy() || report.Empty != 1 {
		t.Errorf("verify = %+v, %v", report, err)
	}
}

// A copy that was continued here adds the later turns only, whichever provider
// the other machine recorded the thread under.
func TestContinuedCopyAddsOnlyItsLaterTurns(t *testing.T) {
	first := t.TempDir()
	t.Setenv("HOME", first)
	// The first machine has no agent transcript, so T3 publishes the thread.
	t3Fixture(t, first, dupThread, dupSession)
	fake := newFakeQdrant(t)
	publishAs(t, fake, "first")
	before := fake.snapshot()
	if len(before) == 0 {
		t.Fatal("nothing was published to begin with")
	}

	second := t.TempDir()
	t.Setenv("HOME", second)
	t3Fixture(t, second, dupThread, dupSession, secondAgent(dupThread))
	cfg, _ := publishAs(t, fake, "second")

	stored := fake.snapshot()
	for id, payload := range before {
		if stored[id] != payload {
			t.Errorf("point %s of the first machine changed", id)
		}
	}
	added := 0
	for id, payload := range stored {
		if _, old := before[id]; old {
			continue
		}
		added++
		if payload.Hostname != "second" || payload.CreatedAt < "2026-11-01T11:00:00Z" {
			t.Errorf("unexpected point: %+v", payload)
		}
	}
	if added != 3 {
		t.Errorf("added %d points, want the 3 later turns", added)
	}
	report, err := Verify(context.Background(), cfg, VerifyOptions{Deep: true})
	if err != nil || !report.Healthy() || report.StoredPoints != 3 {
		t.Errorf("verify = %+v, %v", report, err)
	}
}
