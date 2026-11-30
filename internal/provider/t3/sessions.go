package t3

import (
	"net/url"
	"os"
	"strconv"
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
// Threads with no items yet link nothing — there is no second copy until T3
// has recorded something.
const nativeSessionsQuery = `
SELECT COALESCE(pt.driver, '') AS driver,
       json_extract(pt.payload_json, '$.nativeThreadRef.nativeId') AS native_id,
       pt.thread_id AS thread_id,
       pt.provider_thread_id AS provider_thread,
       t.title AS title
FROM orchestration_v2_projection_provider_threads pt
JOIN orchestration_v2_projection_threads t ON t.thread_id = pt.thread_id
WHERE t.deleted_at IS NULL
  AND json_extract(pt.payload_json, '$.nativeThreadRef.nativeId') IS NOT NULL
  AND EXISTS (SELECT 1 FROM orchestration_v2_projection_turn_items i WHERE i.thread_id = t.thread_id);`

// subagentThreadsQuery lists threads T3 opened for an agent's own subagents.
// The node they forked from names the agent's task.
const subagentThreadsQuery = `
SELECT t.thread_id AS thread_id,
       t.title AS title,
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

// nativeLink is one agent session of a thread. ProviderThread is empty for a
// subagent thread, whose link covers the thread as a whole: its items name no
// provider thread of their own.
type nativeLink struct {
	provider.LinkedSession
	ProviderThread string
}

// nativeLinks reads every link between a live thread and an agent session.
func nativeLinks() ([]nativeLink, error) {
	if _, err := os.Stat(dbPath()); err != nil {
		return nil, nil
	}

	var native []struct {
		Driver         string `json:"driver"`
		NativeID       string `json:"native_id"`
		ThreadID       string `json:"thread_id"`
		ProviderThread string `json:"provider_thread"`
		Title          string `json:"title"`
	}
	if err := sqlite.Query(dbPath(), nativeSessionsQuery, &native); err != nil {
		return nil, err
	}
	var subagents []struct {
		ThreadID string `json:"thread_id"`
		Title    string `json:"title"`
		NodeID   string `json:"node_id"`
	}
	if err := sqlite.Query(dbPath(), subagentThreadsQuery, &subagents); err != nil {
		return nil, err
	}

	links := make([]nativeLink, 0, len(native)+len(subagents))
	for _, row := range native {
		if name, ok := driverProviders[row.Driver]; ok && row.NativeID != "" {
			links = append(links, nativeLink{
				LinkedSession:  provider.LinkedSession{Provider: name, SessionID: row.NativeID, HostID: row.ThreadID, HostTitle: row.Title},
				ProviderThread: row.ProviderThread,
			})
		}
	}
	for _, row := range subagents {
		if name, session, ok := subagentSession(row.NodeID); ok {
			links = append(links, nativeLink{
				LinkedSession: provider.LinkedSession{Provider: name, SessionID: session, HostID: row.ThreadID, HostTitle: row.Title},
			})
		}
	}
	return links, nil
}

// LinkedSessions implements provider.SessionHost: the agent sessions T3 Code
// ran, each with the thread it ran in.
func (p *Provider) LinkedSessions() ([]provider.LinkedSession, error) {
	links, err := nativeLinks()
	if err != nil {
		return nil, err
	}
	sessions := make([]provider.LinkedSession, 0, len(links))
	for _, link := range links {
		sessions = append(sessions, link.LinkedSession)
	}
	return sessions, nil
}

// coverage says which of a thread's items are already published from an
// agent's own transcript.
type coverage struct {
	// threads holds the covered provider-thread ids.
	threads map[string]bool
	// whole is set when nothing of the thread remains T3's alone: a covered
	// subagent thread, or a thread all of whose agent sessions are covered.
	// Items that name no provider thread then go too, so a fully covered
	// thread leaves no stray points behind.
	whole bool
}

func (c coverage) covers(providerThread string) bool {
	if providerThread == "" {
		return c.whole
	}
	return c.threads[providerThread]
}

// threadCoverage works out the coverage of one thread from the sessions the
// caller has published natively.
func threadCoverage(threadID string, covered []provider.LinkedSession) (coverage, error) {
	c := coverage{threads: map[string]bool{}}
	if len(covered) == 0 {
		return c, nil
	}
	isCovered := make(map[[2]string]bool, len(covered))
	for _, session := range covered {
		if session.HostID == threadID {
			isCovered[[2]string{session.Provider, session.SessionID}] = true
		}
	}
	links, err := nativeLinks()
	if err != nil {
		return c, err
	}
	var sessions, coveredSessions int
	for _, link := range links {
		if link.HostID != threadID {
			continue
		}
		hit := isCovered[[2]string{link.Provider, link.SessionID}]
		if link.ProviderThread == "" {
			// A subagent thread is one agent session and nothing else.
			c.whole = c.whole || hit
			continue
		}
		sessions++
		if hit {
			coveredSessions++
			c.threads[link.ProviderThread] = true
		}
	}
	// A provider thread with no native id (an agent whose session id T3 never
	// learned) is not among the links; counting it keeps the thread partial.
	total, err := sqlite.Scalar(dbPath(), providerThreadCountQuery, threadID)
	if err != nil {
		return c, err
	}
	if sessions > 0 && coveredSessions == sessions && len(total) == 1 && total[0] == strconv.Itoa(sessions) {
		c.whole = true
	}
	return c, nil
}

const providerThreadCountQuery = `
SELECT COUNT(*) FROM orchestration_v2_projection_provider_threads WHERE thread_id = ?;`

// ReadTurnsWithout implements provider.SessionHost.
func (p *Provider) ReadTurnsWithout(summary provider.ConversationSummary, covered []provider.LinkedSession) ([]provider.TurnInfo, error) {
	c, err := threadCoverage(summary.ID, covered)
	if err != nil {
		return nil, err
	}
	return readTurns(summary.ID, c)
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
