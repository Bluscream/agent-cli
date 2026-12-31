package ingest

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"agentcli.local/ai/internal/provider"
)

// A transcript can be copied between machines that publish into the same
// collection: a T3 Code database merged from another install, a home folder
// moved to a new system. Point ids name the conversation and not the machine,
// so publishing such a copy would take over the other machine's points, or
// store the conversation a second time where its copy is recorded differently.
//
// What another machine has published therefore stays that machine's, and this
// one adds only the turns it does not hold. Turns are compared one by one:
// both machines may have continued the copy, in any order.

const (
	// messageWindow is how far apart two recordings of one message may be
	// stamped. T3 stamps a reply when it starts, an agent when it is finished.
	messageWindow = 10 * time.Minute
	// toolWindow is the same for a tool call, which both stamp at its start.
	toolWindow = 3 * time.Second
	// replyWindow is how close to a turn of the other recording an unmatched
	// reply counts as part of it. T3 stores progress notes that no transcript
	// has; beside the transcript they are left out on one machine as well.
	replyWindow = time.Minute
	// minContained is the shortest text that counts when it is only part of
	// the other recording; "yes" is part of too many messages.
	minContained = 20
)

// foreignTurn is a turn another machine has stored.
type foreignTurn struct {
	id      string
	payload Payload
	at      time.Time
	content string
	think   string
}

// foreignTurns reads what other machines stored for a conversation, or for
// the T3 thread it belongs to.
func foreignTurns(ctx context.Context, client *qdrantClient, cfg *Config, summary provider.ConversationSummary, threadID string) ([]foreignTurn, error) {
	queries := []QueryOptions{{Provider: summary.Provider, SessionID: summary.ID}}
	if threadID != "" {
		queries = append(queries, QueryOptions{T3Thread: threadID})
	}
	seen := map[string]bool{}
	var turns []foreignTurn
	for _, query := range queries {
		request := scrollRequest{Filter: notFrom(buildFilter(query), cfg.Hostname), Limit: scrollPageSize, WithPayload: true}
		for {
			page, err := client.Scroll(ctx, cfg.Collection, request)
			if err != nil {
				return nil, fmt.Errorf("looking for another machine's copy: %w", err)
			}
			for _, point := range page.Points {
				if seen[point.ID] {
					continue
				}
				seen[point.ID] = true
				turns = append(turns, foreignTurn{
					id: point.ID, payload: point.Payload, at: parseStamp(point.Payload.CreatedAt),
					content: plainText(point.Payload.Content), think: plainText(point.Payload.Thinking),
				})
			}
			if page.NextPageOffset == nil || len(page.Points) == 0 {
				break
			}
			request.Offset = page.NextPageOffset
		}
	}
	sort.SliceStable(turns, func(i, j int) bool { return turns[i].at.Before(turns[j].at) })
	return turns, nil
}

// notFrom narrows a filter to points other machines published.
func notFrom(filter any, hostname string) any {
	narrowed := map[string]any{
		"must_not": []any{map[string]any{"key": "hostname", "match": map[string]any{"value": hostname}}},
	}
	if base, ok := filter.(map[string]any); ok {
		narrowed["must"] = base["must"]
	}
	return narrowed
}

func plainText(text string) string { return strings.Join(strings.Fields(text), " ") }

// onlyHere keeps the points whose turn no other machine holds. A kept point
// whose id another machine already uses, because the two copies number their
// later turns alike, gets one that includes the hostname. Every other id stays
// plain, so a machine's own points keep theirs when a copy appears elsewhere.
func onlyHere(points []Point, foreign []foreignTurn, hostname string) []Point {
	if len(foreign) == 0 {
		return points
	}
	taken := make(map[string]bool, len(foreign))
	for _, turn := range foreign {
		taken[turn.id] = true
	}
	held := heldBySameSession(points, foreign)
	var kept []Point
	for i, point := range points {
		if held[i] || heldByOtherRecorder(point, foreign) {
			continue
		}
		if taken[point.ID] {
			point.ID = pointID("host", hostname+"|"+point.ID, 0, 0)
		}
		kept = append(kept, point)
	}
	return kept
}

// heldBySameSession compares with copies of the same session. A copied turn
// keeps its time; one without a time of its own keeps its step and text. Each
// foreign turn accounts for one local turn only.
func heldBySameSession(points []Point, foreign []foreignTurn) []bool {
	type atTime struct{ role, tool, stamp string }
	type atStep struct {
		step int
		text string
	}
	byTime, byStep := map[atTime][]int{}, map[atStep][]int{}
	for i, turn := range foreign {
		p := turn.payload
		if len(points) == 0 || p.Provider != points[0].Payload.Provider || p.SessionID != points[0].Payload.SessionID {
			continue
		}
		timeKey := atTime{p.Role, p.ToolName, p.CreatedAt}
		stepKey := atStep{p.StepIndex, turn.content + "\x00" + turn.think}
		byTime[timeKey] = append(byTime[timeKey], i)
		byStep[stepKey] = append(byStep[stepKey], i)
	}

	used := make([]bool, len(foreign))
	take := func(candidates []int) bool {
		for _, i := range candidates {
			if !used[i] {
				used[i] = true
				return true
			}
		}
		return false
	}
	held := make([]bool, len(points))
	for i, point := range points {
		p := point.Payload
		held[i] = take(byTime[atTime{p.Role, p.ToolName, p.CreatedAt}])
	}
	for i, point := range points {
		if !held[i] && len(byStep) > 0 {
			p := point.Payload
			held[i] = take(byStep[atStep{p.StepIndex, plainText(p.Content) + "\x00" + plainText(p.Thinking)}])
		}
	}
	return held
}

// heldByOtherRecorder compares a T3 thread with an agent's own transcript of
// it, or the other way round. The two word and stamp the same turn slightly
// differently. A message of the user is only given up for its own text: some
// are found in T3 alone.
func heldByOtherRecorder(point Point, foreign []foreignTurn) bool {
	p := point.Payload
	at, content, think := parseStamp(p.CreatedAt), plainText(p.Content), plainText(p.Thinking)
	first := sort.Search(len(foreign), func(i int) bool { return !foreign[i].at.Before(at.Add(-messageWindow)) })
	for _, turn := range foreign[first:] {
		if turn.at.After(at.Add(messageWindow)) {
			return false
		}
		if (turn.payload.Provider == "t3") == (p.Provider == "t3") {
			continue
		}
		if p.Role == "tool" {
			if turn.payload.Role == "tool" && turn.at.Sub(at).Abs() <= toolWindow {
				return true
			}
			continue
		}
		if p.Role == "assistant" && turn.at.Sub(at).Abs() <= replyWindow {
			return true
		}
		if content != "" && sameText(content, turn.content) || content == "" && sameText(think, turn.think) {
			return true
		}
	}
	return false
}

// sameText reports whether one recording's text is the other's, or holds it:
// an agent wraps a prompt in context, and T3 joins the parts of a reply.
func sameText(a, b string) bool {
	if a == b {
		return true
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	return len(a) >= minContained && strings.Contains(b, a)
}
