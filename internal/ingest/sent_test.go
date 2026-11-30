package ingest

import (
	"context"
	"testing"
)

// A watch re-reads a live conversation on every pass. It must send the turn
// that was added, not the whole conversation again.
func TestWatchSendsOnlyNewAndChangedPoints(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	const id = "99999999-9999-4999-8999-999999999999"
	claudeFixture(t, home, id, "first question", "first answer")
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)
	opts := Options{Provider: "claude", sent: newSentPoints()}

	first, err := Run(context.Background(), cfg, opts)
	if err != nil || first.Points != 2 {
		t.Fatalf("first pass sent %d points, want 2 (%v)", first.Points, err)
	}

	claudeFixture(t, home, id, "first question", "first answer", "second question")
	second, err := Run(context.Background(), cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if second.Published != 1 || second.Points != 1 {
		t.Fatalf("after one new turn the pass sent %d points, want 1 (%+v)", second.Points, second)
	}
	if d := second.Details[0]; d.Points != 3 || d.Unchanged != 2 {
		t.Errorf("detail = %+v, want 3 points of which 2 unchanged", d)
	}
	if len(fake.points) != 3 {
		t.Fatalf("collection holds %d points, want 3", len(fake.points))
	}

	// An earlier turn that was edited is sent again; its neighbours are not.
	// (The first message is the title, which is on every point, so the edit
	// is to the reply.)
	claudeFixture(t, home, id, "first question", "first answer, corrected", "second question")
	third, err := Run(context.Background(), cfg, opts)
	if err != nil || third.Points != 1 {
		t.Fatalf("after an edit the pass sent %d points, want 1 (%v)", third.Points, err)
	}
	if got := fake.points[pointID("claude", id, 2, 0)].Content; got != "first answer, corrected" {
		t.Errorf("stored reply = %q", got)
	}

	// --force distrusts everything, including what this process remembers.
	forced := opts
	forced.Force = true
	fourth, err := Run(context.Background(), cfg, forced)
	if err != nil || fourth.Points != 3 {
		t.Fatalf("--force sent %d points, want 3 (%v)", fourth.Points, err)
	}
}

// Without a watch there is no memory: every changed conversation goes in full.
func TestOneShotRunSendsTheWholeConversation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	const id = "88888888-8888-4888-8888-888888888888"
	claudeFixture(t, home, id, "first question", "first answer")
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)

	if _, err := Run(context.Background(), cfg, Options{Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	claudeFixture(t, home, id, "first question", "first answer", "second question")
	second, err := Run(context.Background(), cfg, Options{Provider: "claude"})
	if err != nil || second.Points != 3 || second.Details[0].Unchanged != 0 {
		t.Fatalf("one-shot pass sent %d points, want all 3 (%+v, %v)", second.Points, second, err)
	}
}

func TestSentPointsNoticesAPointThatMoved(t *testing.T) {
	sent := newSentPoints()
	a := Point{ID: "a", Payload: Payload{Content: "one"}}
	b := Point{ID: "b", Payload: Payload{Content: "two"}}
	sent.stored("k", []Point{a, b})

	if got := sent.pending("k", []Point{a, b}); len(got) != 0 {
		t.Errorf("unchanged points pending: %+v", got)
	}
	// Same payloads, swapped: both positions now hold a different point.
	if got := sent.pending("k", []Point{b, a}); len(got) != 2 {
		t.Errorf("reordered points pending = %d, want 2", len(got))
	}
	if got := sent.pending("other", []Point{a}); len(got) != 1 {
		t.Errorf("another conversation's point was treated as stored")
	}
	var none *sentPoints
	if got := none.pending("k", []Point{a, b}); len(got) != 2 {
		t.Errorf("no memory must mean everything is pending, got %d", len(got))
	}
	none.stored("k", []Point{a})
}
