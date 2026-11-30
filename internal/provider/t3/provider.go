// Package t3 reads T3 Code threads so they can be listed, searched and
// ingested like any other provider's transcripts.
//
// T3 Code keeps its whole orchestration state in one SQLite database. It is
// only ever opened read-only (internal/sqlite passes -readonly); everything
// T3 does not have — memories, skills, plugins, limits, accounts — lists as
// empty, and every attempt to change it reports that it is unsupported.
package t3

import (
	"errors"
	"os"
	"path/filepath"

	"agentcli.local/ai/internal/provider"
)

// errUnsupported is returned by every change T3 Code has no place for. Listing
// calls return empty results instead, so cross-provider listings stay clean.
var errUnsupported = errors.New("t3: not supported by T3 Code")

// Provider reads ~/.t3/userdata/statev2.sqlite.
type Provider struct{}

// New returns the T3 Code provider.
func New() *Provider { return &Provider{} }

func init() { provider.Register(New()) }

// Name is the provider id used on the command line and in Qdrant payloads.
func (p *Provider) Name() string { return "t3" }

// DisplayName is the human-readable provider name.
func (p *Provider) DisplayName() string { return "T3 Code" }

func dataDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".t3", "userdata")
}

func dbPath() string { return filepath.Join(dataDir(), "statev2.sqlite") }

// Status reports whether T3 Code's state database exists and the server runs.
func (p *Provider) Status() (provider.ProviderInfo, error) {
	_, err := os.Stat(dbPath())
	metrics := provider.FindProcesses("t3code", "t3-server")
	return provider.ProviderInfo{
		ID:             p.Name(),
		DisplayName:    p.DisplayName(),
		Origin:         "T3 Code",
		Installed:      err == nil,
		ConfigPath:     filepath.Join(dataDir(), "settings.json"),
		DataPath:       dataDir(),
		Running:        metrics.Running,
		PIDs:           metrics.PIDs,
		CPUPercent:     metrics.CPUPercent,
		MemoryRSSBytes: metrics.MemoryRSS,
	}, nil
}

// TranscriptRoots lets `ai ingest --watch` react to database writes.
func (p *Provider) TranscriptRoots() []string { return provider.ExistingDirs(dataDir()) }

// AuditConversation builds the generic dossier from the thread's messages.
func (p *Provider) AuditConversation(id string) (*provider.AuditDossier, error) {
	return provider.Audit(p, id)
}

// RecoverConversations is not supported: T3 owns its database.
func (p *Provider) RecoverConversations(bool) (string, error) { return "", errUnsupported }

// ListMemories reports none: T3 Code keeps no memories of its own.
func (p *Provider) ListMemories() ([]provider.MemoryItem, error) { return nil, nil }

// BackupMemories is not supported.
func (p *Provider) BackupMemories(string) (string, error) { return "", errUnsupported }

// PurgeMemories is not supported.
func (p *Provider) PurgeMemories() (int, error) { return 0, errUnsupported }

// ImportMemory is not supported.
func (p *Provider) ImportMemory(provider.MemoryItem) error { return errUnsupported }

// ListSkills reports none: T3 Code has nothing of this kind to list.
func (p *Provider) ListSkills() ([]provider.SkillItem, error) { return nil, nil }

// ImportSkill is not supported.
func (p *Provider) ImportSkill(string) error { return errUnsupported }

// PurgeSkills is not supported.
func (p *Provider) PurgeSkills() (int, error) { return 0, errUnsupported }

// ListPlugins reports none: T3 Code has nothing of this kind to list.
func (p *Provider) ListPlugins() ([]provider.PluginItem, error) { return nil, nil }

// InstallPlugin is not supported.
func (p *Provider) InstallPlugin(string) error { return errUnsupported }

// UninstallPlugin is not supported.
func (p *Provider) UninstallPlugin(string) error { return errUnsupported }

// GetLimits reports none: T3 Code has nothing of this kind to list.
func (p *Provider) GetLimits() ([]provider.LimitInfo, error) { return nil, nil }

// GetModels reports none: T3 Code has nothing of this kind to list.
func (p *Provider) GetModels() ([]provider.ModelInfo, error) { return nil, nil }

// GetAccounts reports none: T3 Code has nothing of this kind to list.
func (p *Provider) GetAccounts() ([]provider.AccountInfo, error) { return nil, nil }

// GetActiveAccount is not supported.
func (p *Provider) GetActiveAccount() (*provider.AccountInfo, error) { return nil, errUnsupported }
