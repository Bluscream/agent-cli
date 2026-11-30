package t3

import (
	"net/url"
	"os"
	"strings"

	"agentcli.local/ai/internal/provider"
	"agentcli.local/ai/internal/sqlite"
)

// driverProviders maps the agent a T3 thread drives to the provider that
// reads that agent's own transcripts.
var driverProviders = map[string]string{
	"claudeAgent": "claude",
	"antigravity": "antigravity",
	"codex":       "codex",
}

// nativeSessionsQuery lists the agent sessions behind live threads. A thread
// can have several: switching model or provider mid-thread starts a new one.
// Threads with no items yet own nothing — there is no second copy until T3
// has recorded something.
const nativeSessionsQuery = `
SELECT COALESCE(pt.driver, '') AS driver,
       json_extract(pt.payload_json, '$.nativeThreadRef.nativeId') AS native_id,
       pt.thread_id AS thread_id
FROM orchestration_v2_projection_provider_threads pt
JOIN orchestration_v2_projection_threads t ON t.thread_id = pt.thread_id
WHERE t.deleted_at IS NULL
  AND json_extract(pt.payload_json, '$.nativeThreadRef.nativeId') IS NOT NULL
  AND EXISTS (SELECT 1 FROM orchestration_v2_projection_turn_items i WHERE i.thread_id = t.thread_id);`

// subagentThreadsQuery lists threads T3 opened for an agent's own subagents.
// The node they forked from names the agent's task.
const subagentThreadsQuery = `
SELECT t.thread_id AS thread_id,
       COALESCE(json_extract(t.payload_json, '$.forkedFrom.nodeId'), '') AS node_id
FROM orchestration_v2_projection_threads t
WHERE t.deleted_at IS NULL
  AND json_extract(t.payload_json, '$.lineage.relationshipToParent') = 'subagent'
  AND EXISTS (SELECT 1 FROM orchestration_v2_projection_turn_items i WHERE i.thread_id = t.thread_id);`

// subagentSession turns a fork node id such as
// "node:provider:claudeAgent:native-item:task%3Aa52cd2fe10f689e77" into the
// session the Claude provider lists for it. The Claude Agent SDK writes each
// subagent's transcript as agent-<task id>.jsonl; other agents keep no
// separate subagent transcript.
func subagentSession(nodeID string) (providerName, sessionID string, ok bool) {
	const prefix, marker = "node:provider:", ":native-item:"
	rest, found := strings.CutPrefix(nodeID, prefix)
	if !found {
		return "", "", false
	}
	driver, item, found := strings.Cut(rest, marker)
	if !found || driver != "claudeAgent" {
		return "", "", false
	}
	item, err := url.PathUnescape(item)
	if err != nil {
		return "", "", false
	}
	task, found := strings.CutPrefix(item, "task:")
	if !found || task == "" || strings.ContainsAny(task, ":/") {
		return "", "", false
	}
	return driverProviders[driver], "agent-" + task, true
}

// OwnedSessions implements provider.SessionOwner: the agent sessions whose
// whole content T3 Code also recorded in one of its own threads.
func (p *Provider) OwnedSessions() ([]provider.OwnedSession, error) {
	if _, err := os.Stat(dbPath()); err != nil {
		return nil, nil
	}

	var native []struct {
		Driver   string `json:"driver"`
		NativeID string `json:"native_id"`
		ThreadID string `json:"thread_id"`
	}
	if err := sqlite.Query(dbPath(), nativeSessionsQuery, &native); err != nil {
		return nil, err
	}
	var subagents []struct {
		ThreadID string `json:"thread_id"`
		NodeID   string `json:"node_id"`
	}
	if err := sqlite.Query(dbPath(), subagentThreadsQuery, &subagents); err != nil {
		return nil, err
	}

	owned := make([]provider.OwnedSession, 0, len(native)+len(subagents))
	for _, row := range native {
		if name, ok := driverProviders[row.Driver]; ok && row.NativeID != "" {
			owned = append(owned, provider.OwnedSession{Provider: name, SessionID: row.NativeID, OwnerID: row.ThreadID})
		}
	}
	for _, row := range subagents {
		if name, session, ok := subagentSession(row.NodeID); ok {
			owned = append(owned, provider.OwnedSession{Provider: name, SessionID: session, OwnerID: row.ThreadID})
		}
	}
	return owned, nil
}

// WatchRoots implements provider.TranscriptWatcher. The data directory also
// holds T3's logs and attachments, which are written far more often than the
// database and say nothing about conversations; only the database and its
// write-ahead log count.
func (p *Provider) WatchRoots() []provider.WatchRoot {
	var roots []provider.WatchRoot
	for _, dir := range provider.ExistingDirs(dataDir()) {
		roots = append(roots, provider.WatchRoot{Dir: dir, FilePrefix: "statev2.sqlite"})
	}
	return roots
}
