package ingest

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agentcli.local/ai/internal/provider"
	"github.com/fsnotify/fsnotify"
)

// WatchRoots returns the transcript directories of every selected provider that
// can name them. Providers without the capability are skipped.
func WatchRoots(providerName string) ([]string, error) {
	roots, err := watchRoots(providerName)
	if err != nil {
		return nil, err
	}
	dirs := make([]string, 0, len(roots))
	for _, root := range roots {
		dirs = append(dirs, root.Dir)
	}
	return dirs, nil
}

// watchRoots prefers a provider's own account of which files matter, and
// otherwise watches everything beneath its transcript directories.
func watchRoots(providerName string) ([]provider.WatchRoot, error) {
	providers, err := provider.Select(providerName)
	if err != nil {
		return nil, err
	}

	var roots []provider.WatchRoot
	for _, p := range providers {
		if watcher, ok := p.(provider.TranscriptWatcher); ok {
			roots = append(roots, watcher.WatchRoots()...)
			continue
		}
		if rooter, ok := p.(provider.TranscriptRooter); ok {
			for _, dir := range rooter.TranscriptRoots() {
				roots = append(roots, provider.WatchRoot{Dir: dir})
			}
		}
	}
	return roots, nil
}

// Watcher publishes transcripts as they change.
type Watcher struct {
	cfg      *Config
	opts     Options
	debounce time.Duration
	notify   *fsnotify.Watcher
	// prefixes holds, per narrowed directory, the file-name prefix an event
	// must carry to count. Directories watched as whole trees are absent.
	prefixes map[string]string
	// OnPass runs after each ingestion pass, including the initial one.
	OnPass func(*Result, error)
}

// NewWatcher builds a watcher over every transcript directory it can find.
func NewWatcher(cfg *Config, opts Options, debounce time.Duration) (*Watcher, error) {
	if debounce <= 0 {
		return nil, fmt.Errorf("debounce must be positive, got %s", debounce)
	}

	roots, err := watchRoots(opts.Provider)
	if err != nil {
		return nil, err
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("no transcript directories found to watch")
	}

	if !opts.NoRedact {
		// Said now and once, rather than by every pass of a running service.
		if _, err := NewRedactor(); err != nil {
			return nil, err
		}
	}

	notify, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("creating file watcher: %w", err)
	}

	opts.sent = newSentPoints()
	w := &Watcher{cfg: cfg, opts: opts, debounce: debounce, notify: notify, prefixes: map[string]string{}}
	for _, root := range roots {
		if err := w.addRoot(root); err != nil {
			notify.Close()
			return nil, err
		}
	}
	return w, nil
}

// addRoot watches one root: the whole tree, or only the directory itself when
// the provider named the files that matter.
func (w *Watcher) addRoot(root provider.WatchRoot) error {
	if root.FilePrefix == "" {
		return w.addTree(root.Dir)
	}
	dir := filepath.Clean(root.Dir)
	if err := w.notify.Add(dir); err != nil {
		return fmt.Errorf("watching %s: %w", dir, err)
	}
	w.prefixes[dir] = root.FilePrefix
	return nil
}

// relevant reports whether an event is a transcript change, and whether its
// directory is watched as a tree (so a new subdirectory must be added).
func (w *Watcher) relevant(name string) (matters, tree bool) {
	prefix, narrowed := w.prefixes[filepath.Dir(name)]
	if !narrowed {
		return true, true
	}
	return strings.HasPrefix(filepath.Base(name), prefix), false
}

// addTree watches a directory and every directory beneath it, because inotify
// reports only the directory it was given.
func (w *Watcher) addTree(root string) error {
	err := filepath.WalkDir(provider.TreeRoot(root), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			// A directory that vanished mid-walk is not fatal.
			return nil
		}
		if !entry.IsDir() {
			return nil
		}
		if addErr := w.notify.Add(filepath.Clean(path)); addErr != nil {
			return fmt.Errorf("watching %s: %w", path, addErr)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

// Close releases the underlying watcher.
func (w *Watcher) Close() error {
	return w.notify.Close()
}

// maxWaitFactor caps how long a continuous burst can postpone a pass, as a
// multiple of the debounce: with the default 5s, at most a minute.
const maxWaitFactor = 12

// Run ingests once, then again whenever transcripts change, until ctx is done.
// Bursts of writes are coalesced into a single pass: a transcript is appended to
// on every turn, and ingesting per write would republish the same conversation
// dozens of times a minute.
func (w *Watcher) Run(ctx context.Context) error {
	w.pass(ctx)

	// A stopped timer that has not fired keeps the select arm inert until an
	// event schedules a pass.
	timer := time.NewTimer(w.debounce)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	pending := false
	var burstStart time.Time

	for {
		select {
		case <-ctx.Done():
			return nil

		case event, ok := <-w.notify.Events:
			if !ok {
				return nil
			}
			matters, tree := w.relevant(event.Name)
			if !matters {
				// A write beside the transcripts, not to them: T3 Code's logs
				// share a directory with its database and never stop.
				continue
			}
			// A new conversation arrives as a new directory; start watching it
			// or its transcript writes would never be seen.
			if tree && event.Has(fsnotify.Create) {
				if entry, err := os.Stat(event.Name); err == nil && entry.IsDir() {
					_ = w.addTree(event.Name)
				}
			}
			if !event.Has(fsnotify.Write) && !event.Has(fsnotify.Create) {
				continue
			}
			if !pending {
				pending = true
				burstStart = time.Now()
			} else if time.Since(burstStart) >= w.debounce*maxWaitFactor {
				// A database written on every streamed token never goes quiet;
				// let the armed timer fire instead of postponing it forever.
				continue
			} else if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(w.debounce)

		case <-timer.C:
			pending = false
			w.pass(ctx)

		case err, ok := <-w.notify.Errors:
			if !ok {
				return nil
			}
			if w.OnPass != nil {
				w.OnPass(nil, fmt.Errorf("watch error: %w", err))
			}
		}
	}
}

func (w *Watcher) pass(ctx context.Context) {
	result, err := Run(ctx, w.cfg, w.opts)
	if w.OnPass != nil {
		w.OnPass(result, err)
	}
}
