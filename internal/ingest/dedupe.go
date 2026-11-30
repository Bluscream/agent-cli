package ingest

import (
	"context"
	"fmt"

	"agentcli.local/ai/internal/provider"
)

// A conversation can be recorded twice on one machine: T3 Code drives the
// Claude agent, the agent SDK writes its usual transcript, and T3 keeps its
// own record of the same turns. Published as-is, every turn is stored under
// both providers and every search hit arrives twice.
//
// The copy held by the provider that ran the conversation is canonical. It is
// the one the user sees and titled, it spans the agent sessions a thread goes
// through when its model or provider changes, and it also covers sessions
// whose transcripts live where the agent's own provider does not look. The
// agent-side transcript is skipped, and what was already published from it is
// removed once the canonical copy is stored.

// owner identifies the canonical conversation for a duplicated session.
type owner struct {
	provider string
	id       string
}

func (o owner) String() string { return o.provider + ":" + o.id }

// duplicate is a listed conversation that another provider's conversation
// already holds in full.
type duplicate struct {
	summary provider.ConversationSummary
	owner   owner
}

// workItem pairs a conversation with the provider that can read it.
type workItem struct {
	provider provider.Provider
	summary  provider.ConversationSummary
}

// ownedSessions asks every registered provider which other providers'
// sessions it holds. Every provider is asked, not just the selected ones:
// `ai ingest --provider claude` must leave out the same sessions a full pass
// does, or narrowing a pass would publish the duplicates again.
func ownedSessions() (map[string]owner, []ConversationResult) {
	owned := make(map[string]owner)
	var failures []ConversationResult
	for _, p := range provider.All() {
		holder, ok := p.(provider.SessionOwner)
		if !ok {
			continue
		}
		sessions, err := holder.OwnedSessions()
		if err != nil {
			// The pass continues without this provider's answer. Anything it
			// would have left out is published and then retired by the next
			// pass that can read the ownership, so nothing is lost either way.
			failures = append(failures, ConversationResult{
				Provider: p.Name(),
				Error:    fmt.Sprintf("listing owned sessions: %v", err),
			})
			continue
		}
		for _, session := range sessions {
			if session.Provider == p.Name() {
				continue
			}
			owned[offsetKey(session.Provider, session.SessionID)] = owner{provider: p.Name(), id: session.OwnerID}
		}
	}
	return owned, failures
}

// gatherWork lists every conversation to be considered, separating out the
// ones another provider holds, and reports providers that could not be listed
// rather than aborting the pass.
func gatherWork(opts Options) ([]workItem, []duplicate, []ConversationResult) {
	providers, err := provider.Select(opts.Provider)
	if err != nil {
		return nil, nil, []ConversationResult{{Error: err.Error()}}
	}
	owned, failures := ownedSessions()

	var work []workItem
	var duplicates []duplicate
	for _, p := range providers {
		summaries, err := p.ListConversations(provider.HistoryOptions{Since: opts.Since})
		if err != nil {
			failures = append(failures, ConversationResult{
				Provider: p.Name(),
				Error:    fmt.Sprintf("listing conversations: %v", err),
			})
			continue
		}
		for _, summary := range summaries {
			if holder, ok := owned[offsetKey(summary.Provider, summary.ID)]; ok {
				duplicates = append(duplicates, duplicate{summary: summary, owner: holder})
				continue
			}
			work = append(work, workItem{provider: p, summary: summary})
		}
	}
	return work, duplicates, failures
}

// retireDuplicate removes the points an earlier pass published for a
// conversation that is now known to be a duplicate. It reports false when
// there is nothing to do, which is the steady state: the offset record is the
// evidence that this machine published the session, and it goes with the
// points.
//
// Nothing is removed until the canonical conversation has itself been
// published, so a pass that fails to store the replacement leaves the
// duplicate in place rather than leaving neither.
func retireDuplicate(
	ctx context.Context,
	client *qdrantClient,
	cfg *Config,
	store *offsetStore,
	opts Options,
	item duplicate,
) (ConversationResult, bool) {
	summary := item.summary
	key := offsetKey(summary.Provider, summary.ID)
	if record, ok := store.Records[key]; !ok || record.Collection != cfg.Collection {
		return ConversationResult{}, false
	}

	out := ConversationResult{
		Provider:    summary.Provider,
		ID:          summary.ID,
		Title:       summary.Title,
		DuplicateOf: item.owner.String(),
	}
	filter := buildFilter(QueryOptions{Provider: summary.Provider, SessionID: summary.ID})
	count, err := client.Count(ctx, cfg.Collection, filter)
	if err != nil {
		out.Error = fmt.Sprintf("counting duplicate points: %v", err)
		return out, true
	}
	out.Removed = count
	if opts.DryRun {
		return out, count > 0
	}

	replacement, ok := store.Records[offsetKey(item.owner.provider, item.owner.id)]
	if !ok || replacement.Collection != cfg.Collection || replacement.Points == 0 {
		return ConversationResult{}, false
	}
	if count > 0 {
		if err := client.DeleteByFilter(ctx, cfg.Collection, filter); err != nil {
			out.Error = fmt.Sprintf("removing duplicate points: %v", err)
			return out, true
		}
	}
	delete(store.Records, key)
	return out, count > 0
}

func applyRetired(result *Result, detail ConversationResult) {
	if detail.Error != "" {
		result.Failed++
	} else {
		result.Retired++
		result.RemovedPoints += detail.Removed
	}
	result.Details = append(result.Details, detail)
}
