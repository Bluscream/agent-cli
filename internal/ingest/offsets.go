package ingest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// offsetRecord remembers what was last published for one conversation.
// Conversations are keyed by provider and ID rather than by transcript path,
// because not every provider exposes a path and a conversation can move.
type offsetRecord struct {
	UpdatedAt   time.Time `json:"updated_at"`
	SizeBytes   int64     `json:"size_bytes"`
	Points      int       `json:"points"`
	IngestedAt  time.Time `json:"ingested_at"`
	Collection  string    `json:"collection"`
	ContentHash string    `json:"content_hash,omitempty"`
	// Variant and Covered are the other two things a published conversation
	// depends on besides the transcript itself; see offsetState.
	Variant string `json:"variant,omitempty"`
	Covered string `json:"covered,omitempty"`
	// Elsewhere records that another machine holds some of the turns.
	Elsewhere bool `json:"elsewhere,omitempty"`
}

// offsetState is everything that decides what a conversation's points are.
type offsetState struct {
	UpdatedAt time.Time
	SizeBytes int64
	// Variant covers what changes the points of an unchanged transcript: the
	// reader's version and the hosting thread the points are tagged with.
	Variant string
	// Covered names the agent sessions left out of a host conversation.
	Covered string
	// Elsewhere is an outcome, not part of the comparison in upToDate.
	Elsewhere bool
}

// offsetStore is the on-disk record of what has already been published.
type offsetStore struct {
	path    string
	Records map[string]offsetRecord `json:"records"`
}

func offsetKey(providerName, conversationID string) string {
	return providerName + "\x00" + conversationID
}

// loadOffsets reads the store, treating an unreadable or corrupt file as empty
// so a damaged cache costs a re-ingest rather than failing the command.
func loadOffsets(path string) *offsetStore {
	store := &offsetStore{path: path, Records: map[string]offsetRecord{}}

	data, err := os.ReadFile(path)
	if err != nil {
		return store
	}

	var onDisk struct {
		Records map[string]offsetRecord `json:"records"`
	}
	if err := json.Unmarshal(data, &onDisk); err != nil || onDisk.Records == nil {
		return store
	}
	store.Records = onDisk.Records
	return store
}

// upToDate reports whether the conversation has already been published in its
// current state, into this same collection.
func (s *offsetStore) upToDate(key, collection string, state offsetState) bool {
	record, ok := s.Records[key]
	if !ok || record.Collection != collection {
		return false
	}
	return record.UpdatedAt.Equal(state.UpdatedAt) && record.SizeBytes == state.SizeBytes &&
		record.Variant == state.Variant && record.Covered == state.Covered
}

func (s *offsetStore) record(key, collection string, state offsetState, points int) {
	s.Records[key] = offsetRecord{
		UpdatedAt:  state.UpdatedAt,
		SizeBytes:  state.SizeBytes,
		Points:     points,
		IngestedAt: time.Now().UTC(),
		Collection: collection,
		Variant:    state.Variant,
		Covered:    state.Covered,
		Elsewhere:  state.Elsewhere,
	}
}

// save writes the store atomically so an interrupted run cannot leave a
// truncated file that silently forces a full re-ingest.
func (s *offsetStore) save() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("creating offset directory: %w", err)
	}

	encoded, err := json.MarshalIndent(struct {
		Records map[string]offsetRecord `json:"records"`
	}{Records: s.Records}, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding offsets: %w", err)
	}

	temp, err := os.CreateTemp(filepath.Dir(s.path), ".ingest-offsets-*")
	if err != nil {
		return fmt.Errorf("creating temporary offset file: %w", err)
	}
	tempName := temp.Name()
	defer func() {
		_ = os.Remove(tempName)
	}()

	if _, err := temp.Write(encoded); err != nil {
		temp.Close()
		return fmt.Errorf("writing offsets: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("closing offsets: %w", err)
	}
	if err := os.Chmod(tempName, 0o600); err != nil {
		return fmt.Errorf("securing offsets: %w", err)
	}
	if err := os.Rename(tempName, s.path); err != nil {
		return fmt.Errorf("replacing offsets: %w", err)
	}
	return nil
}

// forget drops the records for the given conversation ids in one collection,
// and reports whether anything changed. Without this a cleaned-up conversation
// would still look up to date, so a later pass would never republish it.
//
// The ids are matched against the conversation half of the key, since the same
// conversation id can appear under different providers.
func (s *offsetStore) forget(collection string, ids map[string]bool) bool {
	changed := false
	for key, record := range s.Records {
		if record.Collection != collection {
			continue
		}
		_, conversationID, found := strings.Cut(key, "\x00")
		if !found || !ids[conversationID] {
			continue
		}
		delete(s.Records, key)
		changed = true
	}
	return changed
}
