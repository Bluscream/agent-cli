package cli

import (
	"errors"
	"fmt"
	"io"
	"time"

	"agentcli.local/ai/internal/ingest"
	"github.com/spf13/cobra"
)

// notConfiguredMessage explains how to switch ingestion on rather than failing
// with a bare error, because an unset destination is a normal state.
func notConfiguredMessage() string {
	return fmt.Sprintf(`Ingestion is not configured.

Set %s to a Qdrant endpoint to enable it, for example in
~/.config/environment.d/30-ai-ingest.conf:

  %s=http://qdrant.example:6333
  %s=%s

Optional: %s, %s, %s.`,
		ingest.EnvQdrantURL,
		ingest.EnvQdrantURL,
		ingest.EnvCollection, ingest.DefaultCollection,
		ingest.EnvQdrantAPIKey, ingest.EnvHostname, ingest.EnvOffsetsFile)
}

type ingestFlags struct {
	targetProvider string
	sinceStr       string
	force          bool
	dryRun         bool
	watch          bool
	debounceStr    string
	cleanup        bool
	noRedact       bool
}

func registerIngestFlags(cmd *cobra.Command, f *ingestFlags) {
	cmd.Flags().StringVarP(&f.targetProvider, "provider", "p", "", "Only ingest one provider (antigravity, claude, codex, t3)")
	cmd.Flags().StringVar(&f.sinceStr, "since", "", "Only ingest conversations updated since duration (e.g. 2w, 1d, 3h)")
	cmd.Flags().BoolVar(&f.force, "force", false, "Republish conversations even when unchanged since the last pass")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "Report what would be published without writing anything")
	cmd.Flags().BoolVar(&f.watch, "watch", false, "Keep running, publishing transcripts as they change")
	cmd.Flags().BoolVar(&f.cleanup, "cleanup", false, "Delete stored sessions that no longer exist on this machine instead of publishing")
	cmd.Flags().StringVar(&f.debounceStr, "debounce", "5s", "How long to wait for writes to settle before ingesting in --watch")
	cmd.Flags().BoolVar(&f.noRedact, "no-redact", false, "Disable automatic redaction of sensitive credentials, phone numbers, and names")
}

func ingestCommand(o *options) *cobra.Command {
	var flags ingestFlags

	cmd := &cobra.Command{
		Use:   "ingest",
		Short: "Publish conversation transcripts to a Qdrant collection for off-machine search",
		Long: fmt.Sprintf(`Publish conversation transcripts from every provider into a Qdrant collection.

Ingestion only runs when %s is set; without it this command explains what to
set and exits successfully. Conversations unchanged since the last pass are
skipped, so repeated runs are cheap.

Points are payload-only: no embedding model is involved and no vectors are
written. Sensitive data (real names, credentials, phone numbers, and environment
secrets) is automatically redacted before ingestion unless --no-redact is given.

Examples:
  ai ingest                      # publish everything that changed (with auto-redaction)
  ai ingest --no-redact          # publish raw transcripts without redacting secrets/names
  ai ingest --dry-run            # report what would be published
  ai ingest --provider claude    # one provider only
  ai ingest --since 2w           # only recently updated conversations
  ai ingest --force              # republish regardless of the offset store
  ai ingest --watch              # keep running and publish as transcripts change
  ai ingest --cleanup            # remove stored sessions that no longer exist locally
  ai ingest --cleanup --dry-run  # report what cleanup would remove
  ai ingest status               # destination health and local offset state
  ai ingest verify               # check every conversation is stored and readable`,
			ingest.EnvQdrantURL),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIngest(cmd, o, flags)
		},
	}

	registerIngestFlags(cmd, &flags)
	cmd.AddCommand(ingestStatusCommand(o))
	cmd.AddCommand(ingestVerifyCommand(o))
	return cmd
}

func runIngest(cmd *cobra.Command, o *options, flags ingestFlags) error {
	cfg, err := ingest.LoadConfig()
	if errors.Is(err, ingest.ErrNotConfigured) {
		return reportNotConfigured(o, cmd.OutOrStdout())
	}
	if err != nil {
		return err
	}

	opts := ingest.Options{
		Provider: flags.targetProvider,
		Force:    flags.force,
		DryRun:   flags.dryRun,
		NoRedact: flags.noRedact,
	}
	if opts.Provider == "" {
		opts.Provider = o.provider
	}

	if flags.cleanup {
		if flags.watch {
			return errors.New("--cleanup and --watch cannot be combined")
		}
		return runIngestCleanup(cmd, o, cfg, opts.Provider, flags.dryRun)
	}
	if flags.sinceStr != "" {
		since, err := ParseSinceDuration(flags.sinceStr)
		if err != nil {
			return fmt.Errorf("invalid --since value: %w", err)
		}
		opts.Since = since
	}
	var progress *ingestProgress
	if !o.isJSON() {
		progress = newIngestProgress(cmd.OutOrStdout(), flags.dryRun)
		opts.OnProgress = progress.Handle
	}

	if flags.watch {
		debounce, err := time.ParseDuration(flags.debounceStr)
		if err != nil {
			return fmt.Errorf("invalid --debounce value: %w", err)
		}
		return runIngestWatch(cmd, o, cfg, opts, debounce)
	}

	result, err := ingest.Run(cmd.Context(), cfg, opts)
	if progress != nil {
		progress.Finish()
	}
	if err != nil {
		return err
	}
	return renderIngestResult(o, cmd.OutOrStdout(), result)
}

// runIngestWatch ingests once and then on every transcript change until the
// command's context is cancelled, which cobra ties to SIGINT/SIGTERM.
func runIngestWatch(cmd *cobra.Command, o *options, cfg *ingest.Config, opts ingest.Options, debounce time.Duration) error {
	if o.isJSON() {
		return errors.New("--watch streams continuously and has no JSON form; drop --output or drop --watch")
	}

	watcher, err := ingest.NewWatcher(cfg, opts, debounce)
	if err != nil {
		return err
	}
	defer watcher.Close()

	out := cmd.OutOrStdout()
	roots, _ := ingest.WatchRoots(opts.Provider)
	fmt.Fprintf(out, "Watching %d transcript directories, settling for %s before each pass.\n", len(roots), debounce)
	for _, root := range roots {
		fmt.Fprintf(out, "  %s\n", root)
	}
	fmt.Fprintln(out, "Press Ctrl-C to stop.")

	watcher.OnPass = func(result *ingest.Result, err error) {
		stamp := time.Now().Format("15:04:05")
		if err != nil {
			fmt.Fprintf(out, "[%s] %s\n", stamp, red.Sprint(err))
			return
		}
		if result.Published == 0 && result.Failed == 0 && result.Retired == 0 {
			return
		}
		fmt.Fprintf(out, "[%s] published %d conversations (%d points), %d failed\n",
			stamp, result.Published, result.Points, result.Failed)
		if result.Retired > 0 {
			fmt.Fprintf(out, "[%s] removed %d duplicate conversations (%d points)\n",
				stamp, result.Retired, result.RemovedPoints)
		}
	}

	if err := watcher.Run(cmd.Context()); err != nil {
		return err
	}
	fmt.Fprintln(out, "Stopped.")
	return nil
}

func reportNotConfigured(o *options, out io.Writer) error {
	if o.isJSON() {
		return o.printJSON(out, ingest.Status{Configured: false})
	}
	fmt.Fprintln(out, notConfiguredMessage())
	return nil
}

func renderIngestResult(o *options, out io.Writer, result *ingest.Result) error {
	if o.isJSON() {
		return o.printJSON(out, result)
	}

	heading := "INGESTED"
	if result.DryRun {
		heading = "DRY RUN — NOTHING WRITTEN"
	}
	fmt.Fprintf(out, "\n%s\n", bold.Sprint(heading))

	failedCell := fmt.Sprintf("%d", result.Failed)
	if result.Failed > 0 {
		failedCell = red.Sprint(failedCell)
	}

	publishedLabel, pointsLabel, removedLabel := "Published", "Points sent", "Duplicates removed"
	if result.DryRun {
		publishedLabel, pointsLabel, removedLabel = "Would publish", "Points to send", "Duplicates to remove"
	}

	rows := [][2]string{
		kv("Destination", fmt.Sprintf("%s at %s", result.Collection, result.Endpoint)),
		kv("Scanned", formatCount(result.Conversations)),
		kv(publishedLabel, formatCount(result.Published)),
		kv("Skipped (unchanged)", formatCount(result.Skipped)),
		kv("Failed", failedCell),
		kv(pointsLabel, formatCount(result.Points)),
		kv("Duration", result.Duration),
	}
	if result.Duplicates > 0 {
		rows = append(rows, kv("Duplicates left out", formatCount(result.Duplicates)))
	}
	if result.Retired > 0 {
		rows = append(rows, kv(removedLabel,
			fmt.Sprintf("%s (%s points)", formatCount(result.Retired), formatCount(result.RemovedPoints))))
	}
	if before, after := result.PointsBefore, result.PointsAfter; before >= 0 && after >= 0 {
		delta, _ := result.Delta()
		rows = append(rows, kv("Collection points",
			fmt.Sprintf("%s → %s (%s)", formatCount(before), formatCount(after), signed(delta))))
	}

	dt := o.newDetail(out)
	detailRows(dt, rows...)
	fmt.Fprintln(out, o.renderTable(dt))

	if result.Failed > 0 {
		return fmt.Errorf("%d conversations could not be ingested", result.Failed)
	}
	return nil
}

// signed renders a delta with an explicit sign so "no change" is unambiguous.
func signed(n int64) string {
	if n > 0 {
		return "+" + formatCount(n)
	}
	if n == 0 {
		return "no change"
	}
	return formatCount(n)
}

func ingestStatusCommand(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show the ingestion destination's health and local offset state",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := ingest.LoadConfig()
			if errors.Is(err, ingest.ErrNotConfigured) {
				return reportNotConfigured(o, cmd.OutOrStdout())
			}
			if err != nil {
				return err
			}

			status := ingest.GetStatus(cmd.Context(), cfg)
			if o.isJSON() {
				return o.printJSON(cmd.OutOrStdout(), status)
			}

			health := status.Health
			if !status.Reachable {
				health = red.Sprint("unreachable")
			} else if status.Health == "absent" {
				health = yellow.Sprint("not created yet")
			}

			dt := o.newDetail(cmd.OutOrStdout())
			detailRows(dt,
				kv("Endpoint", status.Endpoint),
				kv("Collection", status.Collection),
				kv("Health", health),
				kv("Points (remote)", fmt.Sprintf("%d", status.RemotePoints)),
				kv("Conversations (tracked)", fmt.Sprintf("%d", status.TrackedLocal)),
				kv("Points (tracked)", fmt.Sprintf("%d", status.TrackedPoints)),
				kv("Last ingest", orDash(status.LastIngestAt)),
				kv("Offsets file", status.OffsetsFile),
			)
			fmt.Fprintln(cmd.OutOrStdout(), o.renderTable(dt))

			if status.Error != "" {
				fmt.Fprintln(cmd.OutOrStdout(), red.Sprintf("Error: %s", status.Error))
				return errors.New("ingestion destination is not reachable")
			}
			return nil
		},
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// runIngestCleanup removes stored sessions with no local conversation.
//
// It refuses to proceed when a provider cannot be listed, because a provider
// whose conversations cannot be read looks identical to a provider with no
// conversations — and the second reading would delete all of them.
func runIngestCleanup(cmd *cobra.Command, o *options, cfg *ingest.Config, providerName string, dryRun bool) error {
	out := cmd.OutOrStdout()

	orphans, err := ingest.Orphans(cmd.Context(), cfg, providerName)
	if err != nil {
		return err
	}
	if len(orphans) == 0 {
		fmt.Fprintln(out, green.Sprint("Nothing to clean up: every stored session still exists on this machine."))
		return nil
	}

	result, err := ingest.Cleanup(cmd.Context(), cfg, ingest.CleanupOptions{
		Sessions: orphans,
		Provider: providerName,
		DryRun:   dryRun,
	})
	if err != nil {
		return err
	}

	if o.isJSON() {
		return o.printJSON(out, result)
	}

	dt := o.newDetail(out)
	detailRows(dt,
		kv("Endpoint", result.Endpoint),
		kv("Collection", result.Collection),
		kv("Sessions removed", fmt.Sprintf("%d", len(result.Sessions))),
		kv("Points removed", fmt.Sprintf("%d", result.Points)),
		kv("Collection points", fmt.Sprintf("%d → %d", result.PointsBefore, result.PointsAfter)),
		kv("Duration", result.Duration),
	)
	fmt.Fprintln(out, o.renderTable(dt))

	if result.DryRun {
		fmt.Fprintln(out, yellow.Sprint("Dry run: nothing was deleted. Re-run without --dry-run to remove these."))
	}
	return nil
}
