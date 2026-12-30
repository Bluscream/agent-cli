package ingest

import (
	"context"
	"fmt"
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
// one adds only the turns that came later.

// newestElsewhere returns the time of the last turn another machine stored for
// a conversation, or for the T3 thread it belongs to, and the zero time when
// there is none.
func newestElsewhere(ctx context.Context, client *qdrantClient, cfg *Config, summary provider.ConversationSummary, threadID string) (time.Time, error) {
	queries := []QueryOptions{{Provider: summary.Provider, SessionID: summary.ID}}
	if threadID != "" {
		queries = append(queries, QueryOptions{T3Thread: threadID})
	}
	var newest time.Time
	for _, query := range queries {
		filter := notFrom(buildFilter(query), cfg.Hostname)
		page, err := client.Scroll(ctx, cfg.Collection, scrollRequest{
			Filter: filter, Limit: 1, WithPayload: []string{"created_at"},
			OrderBy: map[string]any{"key": "created_at", "direction": "desc"},
		})
		if err != nil {
			return time.Time{}, fmt.Errorf("looking for another machine's copy: %w", err)
		}
		for _, point := range page.Points {
			if stamp := parseStamp(point.Payload.CreatedAt); stamp.After(newest) {
				newest = stamp
			}
		}
	}
	return newest, nil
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

// after keeps the points later than another machine's last one. Their ids
// carry the hostname: where the two copies number their turns differently, a
// plain id could be one the other machine already uses.
func after(points []Point, newest time.Time, hostname string) []Point {
	if newest.IsZero() {
		return points
	}
	var later []Point
	perStep := make(map[int]int)
	for _, point := range points {
		if !parseStamp(point.Payload.CreatedAt).After(newest) {
			continue
		}
		step := point.Payload.StepIndex
		point.ID = pointID(point.Payload.Provider, point.Payload.SessionID+"@"+hostname, step, perStep[step])
		perStep[step]++
		later = append(later, point)
	}
	return later
}
