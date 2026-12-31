package ingest

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"agentcli.local/ai/internal/provider"
)

// A conversation can be recorded twice on one machine: T3 Code drives the
// Claude agent, the agent SDK writes its usual transcript, and T3 keeps its
// own record of the same turns.
//
// The agent's own transcript is the canonical copy. It is the fuller record,
// it is what every other tool on the machine reads, and it goes on growing if
// the session is later continued outside the host. Its points are published
// under the agent's provider and tagged with the hosting thread
// (t3_thread_id, t3_title). The host publishes only what no agent transcript
// covers — a thread, or the part of one, run by an agent whose transcript is
// not on this machine — carrying the same tag, so one filter on t3_thread_id
// returns the whole thread whichever provider each part came from.

// readerVersions marks a change in what a provider's reader produces. A bump
// republishes that provider's conversations once, on every machine, without
// anyone having to remember --force.
var readerVersions = map[string]string{
	"claude": "r2", // tool calls, tool results and image markers
	"t3":     "r2", // t3_thread_id on its own points
}

// partialReaders are providers whose reader leaves out part of what a session
// did, so their transcripts must not replace the host's record of it. The
// messages are then stored twice, which costs less than losing the rest.
var partialReaders = map[string]bool{
	"codex": true, // tool calls and their output are not read
}

// hostLink is a linked session together with the provider hosting it.
type hostLink struct {
	provider.LinkedSession
	host string
}

// sessionLinks indexes every link between an agent session and its host.
type sessionLinks struct {
	byNative map[string]hostLink                 // native conversation → its host
	byHost   map[string][]provider.LinkedSession // host conversation → its sessions
}

// loadLinks asks every registered provider which agent sessions it hosts.
// Every provider is asked, not just the selected ones: `--provider claude`
// must tag the same sessions a full pass does.
func loadLinks() (*sessionLinks, []ConversationResult) {
	links := &sessionLinks{byNative: map[string]hostLink{}, byHost: map[string][]provider.LinkedSession{}}
	var failures []ConversationResult
	for _, p := range provider.All() {
		host, ok := p.(provider.SessionHost)
		if !ok {
			continue
		}
		sessions, err := host.LinkedSessions()
		if err != nil {
			// Without the links nothing can be called covered, and a host
			// thread would be published whole beside its native copy. The
			// caller leaves this provider's conversations for a later pass.
			failures = append(failures, ConversationResult{
				Provider: p.Name(),
				Error:    fmt.Sprintf("listing linked sessions: %v", err),
			})
			continue
		}
		for _, session := range sessions {
			if session.Provider == p.Name() {
				continue
			}
			links.byNative[offsetKey(session.Provider, session.SessionID)] = hostLink{LinkedSession: session, host: p.Name()}
			hostKey := offsetKey(p.Name(), session.HostID)
			links.byHost[hostKey] = append(links.byHost[hostKey], session)
		}
	}
	return links, failures
}

// workItem pairs a conversation with the provider that can read it.
type workItem struct {
	provider provider.Provider
	summary  provider.ConversationSummary
}

// gatherWork lists every conversation to be considered, and reports providers
// that could not be listed rather than aborting the pass. Hosts come last, so
// that by the time a host thread is read, the agent sessions it ran have been
// published and can be left out of it.
func gatherWork(opts Options) ([]workItem, *sessionLinks, []ConversationResult) {
	providers, err := provider.Select(opts.Provider)
	if err != nil {
		return nil, nil, []ConversationResult{{Error: err.Error()}}
	}
	links, failures := loadLinks()
	unlinked := make(map[string]bool, len(failures))
	for _, failure := range failures {
		unlinked[failure.Provider] = true
	}

	var agents, hosts []workItem
	for _, p := range providers {
		if unlinked[p.Name()] {
			continue
		}
		summaries, err := p.ListConversations(provider.HistoryOptions{Since: opts.Since})
		if err != nil {
			failures = append(failures, ConversationResult{
				Provider: p.Name(),
				Error:    fmt.Sprintf("listing conversations: %v", err),
			})
			continue
		}
		_, isHost := p.(provider.SessionHost)
		for _, summary := range summaries {
			if isHost {
				hosts = append(hosts, workItem{provider: p, summary: summary})
			} else {
				agents = append(agents, workItem{provider: p, summary: summary})
			}
		}
	}
	return append(agents, hosts...), links, failures
}

// plan is how one conversation is to be published this pass.
type plan struct {
	// threadID and threadTitle tag the points with the hosting thread.
	threadID, threadTitle string
	// variant changes when the published form of an unchanged conversation
	// must change: a reader version, or the thread a session belongs to.
	variant string
	// covered are the host conversation's sessions published from their own
	// transcripts, and so left out of it; coveredKey is their signature.
	covered    []provider.LinkedSession
	coveredKey string
}

// planFor decides the tags and, for a host conversation, the coverage.
// stored reports whether an agent session's own points are in the collection
// (or, in a dry run, would be by the end of the pass): a session is only left
// out of its host once that is true, so no turn is ever stored zero times.
func (l *sessionLinks) planFor(item workItem, stored func(key string) bool) plan {
	summary := item.summary
	key := offsetKey(summary.Provider, summary.ID)
	p := plan{variant: readerVersions[summary.Provider]}

	if link, ok := l.byNative[key]; ok {
		p.threadID, p.threadTitle = link.HostID, link.HostTitle
		p.variant += "|" + link.host + ":" + link.HostID + "|" + link.HostTitle
		return p
	}
	if _, isHost := item.provider.(provider.SessionHost); !isHost {
		return p
	}

	p.threadID, p.threadTitle = summary.ID, summary.Title
	var keys []string
	for _, session := range l.byHost[key] {
		native := offsetKey(session.Provider, session.SessionID)
		if stored(native) && !partialReaders[session.Provider] {
			p.covered = append(p.covered, session)
			keys = append(keys, session.Provider+":"+session.SessionID)
		}
	}
	sort.Strings(keys)
	p.coveredKey = strings.Join(keys, ",")
	return p
}

// read returns the conversation's turns under this plan.
func (p plan) read(item workItem) ([]provider.TurnInfo, error) {
	if host, ok := item.provider.(provider.SessionHost); ok && len(p.covered) > 0 {
		return host.ReadTurnsWithout(item.summary, p.covered)
	}
	return readTurns(item.provider, item.summary)
}

// tag stamps the hosting thread onto every point.
func (p plan) tag(points []Point, redactor *Redactor) {
	if p.threadID == "" {
		return
	}
	title := p.threadTitle
	if redactor != nil {
		title = redactor.Redact(title)
	}
	for i := range points {
		points[i].Payload.T3ThreadID = p.threadID
		points[i].Payload.T3Title = title
	}
}

// ownPoints is the filter for the points this machine published for one
// conversation. The hostname is part of it: another machine may publish into
// the same collection, and nothing here may remove what it wrote.
func ownPoints(cfg *Config, summary provider.ConversationSummary) any {
	return buildFilter(QueryOptions{Provider: summary.Provider, SessionID: summary.ID, Hostname: cfg.Hostname})
}

// clearSuperseded removes a host conversation's stored points when the set of
// sessions covered elsewhere has changed since they were written. What is
// still the host's alone is published again by the caller; point ids within a
// step depend on what precedes them, so replacing the conversation is the
// only way to be sure nothing stale is left. In a dry run it only counts.
func clearSuperseded(ctx context.Context, client *qdrantClient, cfg *Config, summary provider.ConversationSummary, dryRun bool) (int64, error) {
	filter := ownPoints(cfg, summary)
	count, err := client.Count(ctx, cfg.Collection, filter)
	if err != nil {
		return 0, fmt.Errorf("counting superseded points: %w", err)
	}
	if count == 0 || dryRun {
		return count, nil
	}
	if err := client.DeleteByFilter(ctx, cfg.Collection, filter); err != nil {
		return 0, fmt.Errorf("removing superseded points: %w", err)
	}
	return count, nil
}
