package ingest

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"agentcli.local/ai/internal/provider"
)

// Options controls one ingestion pass.
type Options struct {
	Provider string // restrict to one provider; empty means all
	Force    bool   // republish conversations even when unchanged
	DryRun   bool   // report what would be published without writing
	Since    time.Time
	NoRedact bool // disable automatic redaction of sensitive data
	// OnProgress, when set, is called once per conversation as the pass runs.
	OnProgress func(ProgressEvent)
	// sent, when set, carries what earlier passes of the same process stored,
	// so a pass sends only what changed. A watch sets it; one-shot runs do not.
	sent *sentPoints
}

// ProgressEvent reports one conversation's outcome and how far the pass has got.
type ProgressEvent struct {
	Done    int
	Total   int
	Points  int // points published so far across the pass
	Elapsed time.Duration
	Result  ConversationResult
}

// ETA estimates the remaining time from the average conversation so far.
// It returns false before there is enough completed work to extrapolate from.
func (e ProgressEvent) ETA() (time.Duration, bool) {
	if e.Done <= 0 || e.Done >= e.Total || e.Elapsed <= 0 {
		return 0, false
	}
	perItem := e.Elapsed / time.Duration(e.Done)
	return perItem * time.Duration(e.Total-e.Done), true
}

// ConversationResult records what happened to a single conversation.
type ConversationResult struct {
	Provider string `json:"provider"`
	ID       string `json:"id"`
	Title    string `json:"title"`
	Points   int    `json:"points"`
	// Unchanged is how many of Points were already stored as they are and so
	// were not sent again. Only a watch, which remembers its own writes, has any.
	Unchanged int  `json:"unchanged_points,omitempty"`
	Skipped   bool `json:"skipped"`
	// Elsewhere is set when another machine holds some of this conversation's
	// turns; Points then counts only the others.
	Elsewhere bool   `json:"elsewhere,omitempty"`
	Error     string `json:"error,omitempty"`
	// Removed is how many stored points were deleted (in a dry run: would be)
	// before publishing, because agent sessions of this host conversation are
	// now published from their own transcripts. Points counts what remains.
	Removed int64 `json:"removed_points,omitempty"`
}

// Result summarises one ingestion pass.
type Result struct {
	Collection    string `json:"collection"`
	Endpoint      string `json:"endpoint"`
	DryRun        bool   `json:"dry_run"`
	Conversations int    `json:"conversations"`
	Published     int    `json:"published"`
	Skipped       int    `json:"skipped"`
	Points        int    `json:"points"`
	Failed        int    `json:"failed"`
	// Replaced counts host conversations whose stored points were removed in
	// this pass (in a dry run: would be) because their agent sessions are
	// published natively; RemovedPoints is how many points that was.
	Replaced      int    `json:"replaced"`
	RemovedPoints int64  `json:"removed_points"`
	Duration      string `json:"duration"`
	// PointsBefore and PointsAfter are the collection's totals either side of
	// the pass. Both are -1 when the count could not be read.
	PointsBefore int64                `json:"points_before"`
	PointsAfter  int64                `json:"points_after"`
	Details      []ConversationResult `json:"details,omitempty"`
}

// Delta reports the change in stored points, and whether it is known.
func (r *Result) Delta() (int64, bool) {
	if r.PointsBefore < 0 || r.PointsAfter < 0 {
		return 0, false
	}
	return r.PointsAfter - r.PointsBefore, true
}

// Run publishes every changed conversation into the configured collection.
func Run(ctx context.Context, cfg *Config, opts Options) (*Result, error) {
	client := newQdrantClient(cfg)
	if !opts.DryRun {
		if err := client.EnsureCollection(ctx, cfg.Collection); err != nil {
			return nil, err
		}
	}

	result := &Result{
		Collection:   cfg.Collection,
		Endpoint:     cfg.QdrantURL.Redacted(),
		DryRun:       opts.DryRun,
		PointsBefore: remotePoints(ctx, client, cfg.Collection),
		PointsAfter:  -1,
	}

	// The work is gathered up front so progress has a denominator to report
	// against; listing is cheap next to reading the transcripts themselves.
	work, links, listErrors := gatherWork(opts)
	result.Conversations = len(work)
	for _, failure := range listErrors {
		result.Failed++
		result.Details = append(result.Details, failure)
	}

	started := time.Now()
	run := &pass{
		client: client, cfg: cfg, opts: opts, links: links,
		store:      loadOffsets(cfg.OffsetsFile),
		wouldStore: map[string]bool{},
		// Only a dry run can meet a collection that does not exist yet.
		shared: !opts.DryRun || result.PointsBefore > 0,
	}
	if !opts.NoRedact {
		redactor, err := NewRedactor()
		if err != nil {
			return nil, err
		}
		run.redactor = redactor
	}

	unsaved := 0
	for _, item := range work {
		if err := ctx.Err(); err != nil {
			return result, errors.Join(err, run.save())
		}
		detail := run.ingestOne(ctx, item)
		applyResult(result, detail)
		if !detail.Skipped {
			unsaved++
		}
		if unsaved >= saveEvery {
			if err := run.save(); err != nil {
				return result, err
			}
			unsaved = 0
		}

		if opts.OnProgress != nil {
			opts.OnProgress(ProgressEvent{
				Done:    result.Published + result.Skipped + result.Failed - len(listErrors),
				Total:   len(work),
				Points:  result.Points,
				Elapsed: time.Since(started),
				Result:  detail,
			})
		}
	}

	sort.Slice(result.Details, func(i, j int) bool {
		if result.Details[i].Provider != result.Details[j].Provider {
			return result.Details[i].Provider < result.Details[j].Provider
		}
		return result.Details[i].ID < result.Details[j].ID
	})

	if !opts.DryRun {
		if err := run.save(); err != nil {
			return result, err
		}
		result.PointsAfter = remotePoints(ctx, client, cfg.Collection)
	}
	result.Duration = time.Since(started).Round(time.Millisecond).String()
	return result, nil
}

// remotePoints reads the collection's point total, returning -1 when it cannot
// be determined so a missing figure is never mistaken for an empty collection.
func remotePoints(ctx context.Context, client *qdrantClient, collection string) int64 {
	info, err := client.GetCollection(ctx, collection)
	if err != nil || info == nil {
		return -1
	}
	return info.PointsCount
}

// pass is the state one ingestion pass carries from conversation to conversation.
type pass struct {
	client   *qdrantClient
	cfg      *Config
	store    *offsetStore
	opts     Options
	redactor *Redactor
	links    *sessionLinks
	// shared is set when the collection can hold another machine's points.
	shared bool
	// wouldStore holds what a dry run would have published, so that the rest
	// of the dry run plans as the real pass will.
	wouldStore map[string]bool
}

// saveEvery is how many published conversations may be lost track of, and so
// sent again, when a long pass is killed.
const saveEvery = 25

// save writes the offsets, which a dry run leaves alone.
func (r *pass) save() error {
	if r.opts.DryRun {
		return nil
	}
	return r.store.save()
}

// stored reports whether a conversation's points are in the collection:
// published by this machine, or found there as another machine's copy.
func (r *pass) stored(key string) bool {
	if r.wouldStore[key] {
		return true
	}
	record, ok := r.store.Records[key]
	return ok && record.Collection == r.cfg.Collection && (record.Points > 0 || record.Elsewhere)
}

// ingestOne publishes a single conversation, reporting rather than returning
// an error so one bad transcript cannot end the pass.
func (r *pass) ingestOne(ctx context.Context, item workItem) ConversationResult {
	summary := item.summary
	out := ConversationResult{Provider: summary.Provider, ID: summary.ID, Title: r.redactor.Redact(summary.Title)}
	key := offsetKey(summary.Provider, summary.ID)
	how := r.links.planFor(item, r.stored)
	state := offsetState{UpdatedAt: summary.UpdatedAt, SizeBytes: summary.TotalSizeBytes, Variant: how.variant, Covered: how.coveredKey}

	if !r.opts.Force && r.store.upToDate(key, r.cfg.Collection, state) {
		out.Skipped = true
		return out
	}

	turns, err := how.read(item)
	if err != nil {
		out.Error = fmt.Sprintf("reading conversation: %v", err)
		return out
	}
	points := turnsToPoints(r.cfg, summary, turns, r.redactor)
	how.tag(points, r.redactor)
	if r.shared {
		foreign, err := foreignTurns(ctx, r.client, r.cfg, summary, how.threadID)
		if err != nil {
			out.Error = err.Error()
			return out
		}
		all := len(points)
		points = onlyHere(points, foreign, r.cfg.Hostname)
		out.Elsewhere = len(points) < all
		state.Elsewhere = out.Elsewhere
	}
	out.Points = len(points)

	// Coverage moved since this conversation was last published: what is
	// stored for it no longer matches what it should hold.
	replaced := false
	if previous, ok := r.store.Records[key]; ok && previous.Collection == r.cfg.Collection && previous.Covered != how.coveredKey {
		removed, err := clearSuperseded(ctx, r.client, r.cfg, summary, r.opts.DryRun)
		if err != nil {
			out.Error = err.Error()
			return out
		}
		out.Removed, replaced = removed, true
	}
	if r.opts.DryRun {
		r.wouldStore[key] = len(points) > 0 || out.Elsewhere
		out.Skipped = out.Elsewhere && len(points) == 0 && out.Removed == 0
		return out
	}
	if len(points) == 0 {
		// Nothing to publish, but the state was still examined at this size.
		r.store.record(key, r.cfg.Collection, state, 0)
		// A thread wholly published from its agents' transcripts has nothing
		// of its own to report on every pass.
		out.Skipped = (len(how.covered) > 0 || out.Elsewhere) && out.Removed == 0
		return out
	}

	pending := points
	if !r.opts.Force && !replaced {
		pending = r.opts.sent.pending(key, points)
	}
	if err := r.client.Upsert(ctx, r.cfg.Collection, pending); err != nil {
		out.Error = err.Error()
		return out
	}
	r.opts.sent.stored(key, points)
	out.Unchanged = len(points) - len(pending)
	r.store.record(key, r.cfg.Collection, state, len(points))
	return out
}

// readTurns reads a listed conversation's turns. A provider that can read them
// from the summary alone is asked to: GetConversation resolves the id by
// listing every conversation again and inspects the workspace's git state,
// neither of which ingestion uses, and across a pass that re-listing was most
// of what the process read.
func readTurns(p provider.Provider, summary provider.ConversationSummary) ([]provider.TurnInfo, error) {
	if reader, ok := p.(provider.TurnReader); ok {
		return reader.ReadTurns(summary)
	}
	detail, err := p.GetConversation(summary.ID)
	if err != nil {
		return nil, err
	}
	if detail == nil {
		return nil, errors.New("conversation disappeared while reading")
	}
	return detail.Turns, nil
}

func applyResult(result *Result, detail ConversationResult) {
	switch {
	case detail.Error != "":
		result.Failed++
	case detail.Skipped:
		result.Skipped++
	default:
		result.Published++
		result.Points += detail.Points - detail.Unchanged
	}
	if detail.Error == "" && detail.Removed > 0 {
		result.Replaced++
		result.RemovedPoints += detail.Removed
	}

	// Skipped conversations are the common case; recording them would bury the
	// work that actually happened.
	if !detail.Skipped {
		result.Details = append(result.Details, detail)
	}
}

// Status reports the destination's health and what the local offset store believes.
type Status struct {
	Configured    bool   `json:"configured"`
	Endpoint      string `json:"endpoint,omitempty"`
	Collection    string `json:"collection,omitempty"`
	Reachable     bool   `json:"reachable"`
	CollectionURL string `json:"-"`
	Health        string `json:"health,omitempty"`
	RemotePoints  int64  `json:"remote_points"`
	TrackedLocal  int    `json:"tracked_conversations"`
	TrackedPoints int    `json:"tracked_points"`
	OffsetsFile   string `json:"offsets_file,omitempty"`
	LastIngestAt  string `json:"last_ingest_at,omitempty"`
	Error         string `json:"error,omitempty"`
}

// GetStatus inspects the configured destination and the local offset store.
func GetStatus(ctx context.Context, cfg *Config) *Status {
	status := &Status{
		Configured:  true,
		Endpoint:    cfg.QdrantURL.Redacted(),
		Collection:  cfg.Collection,
		OffsetsFile: cfg.OffsetsFile,
	}

	store := loadOffsets(cfg.OffsetsFile)
	var newest time.Time
	for _, record := range store.Records {
		if record.Collection != cfg.Collection {
			continue
		}
		status.TrackedLocal++
		status.TrackedPoints += record.Points
		if record.IngestedAt.After(newest) {
			newest = record.IngestedAt
		}
	}
	if !newest.IsZero() {
		status.LastIngestAt = newest.UTC().Format(time.RFC3339)
	}

	info, err := newQdrantClient(cfg).GetCollection(ctx, cfg.Collection)
	switch {
	case err != nil:
		status.Error = err.Error()
	case info == nil:
		status.Reachable = true
		status.Health = "absent"
	default:
		status.Reachable = true
		status.Health = info.Status
		status.RemotePoints = info.PointsCount
	}
	return status
}
