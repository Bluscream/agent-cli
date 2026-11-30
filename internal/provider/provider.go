package provider

import (
	"encoding/json"
	"time"

	"agentcli.local/ai/internal/gitutil"
)

type ProviderInfo struct {
	ID             string    `json:"id"`
	DisplayName    string    `json:"display_name"`
	Origin         string    `json:"origin"`
	Installed      bool      `json:"installed"`
	BinaryPath     string    `json:"binary_path,omitempty"`
	ConfigPath     string    `json:"config_path,omitempty"`
	DataPath       string    `json:"data_path,omitempty"`
	Running        bool      `json:"running"`
	Busy           bool      `json:"busy"`
	ActiveTask     string    `json:"active_task,omitempty"`
	PIDs           []int     `json:"pids,omitempty"`
	CPUPercent     float64   `json:"cpu_percent,omitempty"`
	MemoryRSSBytes int64     `json:"memory_rss_bytes,omitempty"`
	MCPCount       int       `json:"mcp_count"`
	LastActive     time.Time `json:"last_active,omitempty"`
}

// CountUnknown marks a count that was deliberately not computed. Listing a
// conversation must not read gigabytes of transcript, so providers that can
// only learn the real figure by parsing the whole file report this instead of
// a partial count; the detail view (GetConversation) fills in the true value.
const CountUnknown = -1

// SizeUnknown marks a size that is not available, as distinct from zero bytes.
// A remote record carries no file size, and rendering that as 0 B would read as
// an empty transcript. It shared CountUnknown's value as a bare -1 at three
// sites with the invariant living only in comments.
const SizeUnknown int64 = -1

// ParseTimestamp reads a transcript timestamp, returning the zero time when
// there is none to read.
//
// The zero time is the point: two of the three transcript readers substituted
// time.Now() for a missing timestamp, which turns "this record carried no time"
// into "this happened just now" and sorts an ancient turn to the top. A caller
// that needs a stand-in uses the conversation's own last-activity time, which
// is at least related to the conversation.
func ParseTimestamp(candidates ...string) time.Time {
	for _, raw := range candidates {
		if raw == "" {
			continue
		}
		if stamp, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return stamp
		}
	}
	return time.Time{}
}

type ConversationSummary struct {
	Provider       string    `json:"provider"`
	ID             string    `json:"id"`
	Title          string    `json:"title"`
	MessagesCount  int       `json:"messages_count"` // transcript records; CountUnknown (-1) when not computed
	ArtifactsCount int       `json:"artifacts_count"`
	TotalSizeBytes int64     `json:"total_size_bytes"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	WorkspaceDir   string    `json:"workspace_dir,omitempty"`
	Model          string    `json:"model,omitempty"`
	TranscriptPath string    `json:"transcript_path,omitempty"`
}

type ArtifactInfo struct {
	Path       string    `json:"path"`
	Name       string    `json:"name"`
	SizeBytes  int64     `json:"size_bytes"`
	Type       string    `json:"type"`
	ModifiedAt time.Time `json:"modified_at"`
}

type TurnInfo struct {
	ToolArguments  json.RawMessage `json:"tool_arguments,omitempty"`
	StepIndex      int             `json:"step_index"`
	Role           string          `json:"role"`
	Content        string          `json:"content"`
	Timestamp      time.Time       `json:"timestamp"`
	ToolCall       string          `json:"tool_call,omitempty"`
	Thinking       string          `json:"thinking,omitempty"`
	IsHarnessError bool            `json:"is_harness_error,omitempty"`
}

type ConversationDetail struct {
	Summary        ConversationSummary `json:"summary"`
	WorkspaceGit   gitutil.GitStatus   `json:"workspace_git"`
	Artifacts      []ArtifactInfo      `json:"artifacts"`
	Turns          []TurnInfo          `json:"turns"`
	InitialPrompt  string              `json:"initial_prompt,omitempty"`
	LastResponse   string              `json:"last_response,omitempty"`
	TranscriptPath string              `json:"transcript_path,omitempty"`
}

type AuditDossier struct {
	Provider           string            `json:"provider"`
	ConversationID     string            `json:"conversation_id"`
	Title              string            `json:"title"`
	LastActive         time.Time         `json:"last_active"`
	WorkspaceDir       string            `json:"workspace_dir"`
	WorkspaceGit       gitutil.GitStatus `json:"workspace_git"`
	UserPrompt         string            `json:"user_prompt"`
	AssistantSummary   string            `json:"assistant_summary"`
	PendingOpenTasks   []string          `json:"pending_open_tasks"`
	TouchedArtifacts   []ArtifactInfo    `json:"touched_artifacts"`
	FullTranscriptPath string            `json:"full_transcript_path"`
}

type MemoryItem struct {
	Provider   string    `json:"provider"`
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Content    string    `json:"content"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	SourceFile string    `json:"source_file,omitempty"`
}

type SkillItem struct {
	Provider     string   `json:"provider"`
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	Path         string   `json:"path"`
	IsBuiltin    bool     `json:"is_builtin"`
	RulesCount   int      `json:"rules_count"`
	ScriptsCount int      `json:"scripts_count"`
	Tools        []string `json:"tools,omitempty"`
}

type HistoryOptions struct {
	Provider string
	Since    time.Time
	Last     bool
	Limit    int
	Search   string
}

// Note: there is deliberately no Workspace field. One existed, was set by two
// callers and read by no provider, so both callers filtered again afterwards
// with the same predicate written out twice — a field that looked honoured and
// one predicate maintained in two files. Workspace filtering is Workspace.Contains,
// applied by the caller.

type PluginItem struct {
	Provider    string `json:"provider"`
	Name        string `json:"name"`
	Type        string `json:"type"` // e.g. "Hook / ASAR script", "Extension bundle", "App server tool"
	Path        string `json:"path"`
	Status      string `json:"status"` // "active", "installed", "disabled"
	Description string `json:"description,omitempty"`
}

// LimitInfo represents a single quota/rate-limit dimension for a provider.
type LimitInfo struct {
	Provider    string    `json:"provider"`
	Name        string    `json:"name"`         // e.g. "Fast messages", "Daily messages", "Tokens today"
	Used        int64     `json:"used"`         // absolute used count (tokens, messages, …). -1 = unknown.
	Limit       int64     `json:"limit"`        // total quota.  -1 = unlimited / unknown.
	UsedPct     float64   `json:"used_pct"`     // 0‒100 percentage used
	Unit        string    `json:"unit"`         // e.g. "tokens", "messages", "%"
	RefillAt    time.Time `json:"refill_at"`    // when the quota resets; zero = unknown
	RefillEvery string    `json:"refill_every"` // human description e.g. "5 h", "daily"
	Note        string    `json:"note,omitempty"`
}

// ModelInfo represents a single model available from a provider.
type ModelInfo struct {
	Provider        string   `json:"provider"`
	ID              string   `json:"id"` // canonical slug
	DisplayName     string   `json:"display_name"`
	Description     string   `json:"description,omitempty"`
	ContextWindow   int64    `json:"context_window"`   // tokens; 0 = unknown
	InputModalities []string `json:"input_modalities"` // e.g. ["text","image"]
	ServiceTiers    []string `json:"service_tiers"`    // e.g. ["pro","free"]
	ReasoningLevels []string `json:"reasoning_levels"` // e.g. ["low","medium","high"]
	IsActive        bool     `json:"is_active"`        // currently selected / default model
	Visibility      string   `json:"visibility"`       // "public", "internal", etc.
}

// AccountInfo represents a user account or saved profile associated with a provider.
type AccountInfo struct {
	Provider    string `json:"provider"`              // e.g. "antigravity", "claude", "codex"
	ID          string `json:"id"`                    // unique account UUID or profile name
	DisplayName string `json:"display_name"`          // e.g. "User", "Developer"
	Email       string `json:"email,omitempty"`       // e.g. "user@example.com"
	Plan        string `json:"plan,omitempty"`        // e.g. "Google AI Pro", "Claude Pro", "ChatGPT Plus"
	IsActive    bool   `json:"is_active"`             // true if currently active/configured in the provider
	ActiveIn    string `json:"active_in,omitempty"`   // e.g. "Antigravity IDE", "Claude Desktop", "Codex Desktop", or "-"
	ConfigPath  string `json:"config_path,omitempty"` // path to config or profile file
}

// TranscriptRooter is an optional capability: a provider that can name the
// directories its transcripts are written into, so a caller can watch them for
// changes. It is deliberately separate from Provider rather than another method
// on an already oversized interface.
type TranscriptRooter interface {
	// TranscriptRoots returns existing directories holding this provider's
	// transcripts. Missing directories are omitted rather than reported.
	TranscriptRoots() []string
}

// WatchRoot is one directory whose changes mean transcripts may have changed.
type WatchRoot struct {
	Dir string
	// FilePrefix, when set, narrows the watch to files directly inside Dir
	// whose name starts with it; subdirectories are then not watched at all.
	// A provider whose transcripts are one database inside a busy directory
	// (logs, attachments) needs this, or every log line looks like new history.
	FilePrefix string
}

// TranscriptWatcher is an optional capability refining TranscriptRooter for a
// provider that can say which files under its roots actually matter.
type TranscriptWatcher interface {
	WatchRoots() []WatchRoot
}

// TurnReader is an optional capability: read the turns of a conversation that
// was just listed, without resolving its id again and without the workspace
// and artifact inspection GetConversation performs. A caller walking a whole
// listing (ingestion) would otherwise re-list every conversation once per
// conversation.
type TurnReader interface {
	ReadTurns(summary ConversationSummary) ([]TurnInfo, error)
}

// LinkedSession ties an agent's own session to the conversation of the
// provider that ran it (a T3 Code thread running the Claude agent).
type LinkedSession struct {
	Provider  string // the provider that reads the agent's own transcript
	SessionID string // that provider's conversation id
	HostID    string // the hosting conversation's id
	HostTitle string // the hosting conversation's title
}

// SessionHost is an optional capability of a provider that drives other
// agents and keeps its own record of what they did. The agent's own
// transcript is the canonical copy of those turns: it is the fuller record
// and it keeps growing if the session is continued outside the host. The host
// therefore says which sessions its conversations ran, so their turns can be
// tagged with the hosting conversation, and can read a conversation without
// the turns that belong to sessions already published from their own
// transcripts.
type SessionHost interface {
	LinkedSessions() ([]LinkedSession, error)
	// ReadTurnsWithout reads the conversation's turns, leaving out those that
	// belong to the covered sessions (a subset of its LinkedSessions).
	ReadTurnsWithout(summary ConversationSummary, covered []LinkedSession) ([]TurnInfo, error)
}

type Provider interface {
	Name() string
	DisplayName() string
	Status() (ProviderInfo, error)
	ListConversations(opts HistoryOptions) ([]ConversationSummary, error)
	GetConversation(id string) (*ConversationDetail, error)
	AuditConversation(id string) (*AuditDossier, error)
	ListMemories() ([]MemoryItem, error)
	BackupMemories(destDir string) (string, error)
	PurgeMemories() (int, error)
	ImportMemory(item MemoryItem) error
	ListSkills() ([]SkillItem, error)
	ImportSkill(skillDir string) error
	PurgeSkills() (int, error)
	ListPlugins() ([]PluginItem, error)
	InstallPlugin(sourcePath string) error
	UninstallPlugin(name string) error
	GetLimits() ([]LimitInfo, error)
	GetModels() ([]ModelInfo, error)
	GetAccounts() ([]AccountInfo, error)
	GetActiveAccount() (*AccountInfo, error)
	RecoverConversations(dryRun bool) (string, error)
}
