// Package cli is the command line boundary. Execute never prints raw errors.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/thedavidweng/immich-amazon-sync/internal/config"
	"github.com/thedavidweng/immich-amazon-sync/internal/filter"
	"github.com/thedavidweng/immich-amazon-sync/internal/service"
	"github.com/thedavidweng/immich-amazon-sync/internal/syncer"
)

type failure struct {
	code string
	exit int
}

func (e *failure) Error() string { return e.code }

// Execute runs one invocation. Exit codes: 0 success, 1 operation failure,
// 2 usage/configuration, 3 credentials/permission, 4 local storage, 130 canceled.
func Execute(ctx context.Context, args []string, out, errOut io.Writer, version string) int {
	var configPath, accountID string
	var asJSON, showVersion bool
	usage := &failure{"usage", 2}
	root := &cobra.Command{
		Use: "immich-amazon-sync", Short: "Back up Immich originals to Amazon Photos",
		SilenceErrors: true, SilenceUsage: true,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	root.SetOut(out)
	root.SetErr(errOut)
	root.SetArgs(args)
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetFlagErrorFunc(func(*cobra.Command, error) error { return usage })
	root.PersistentFlags().BoolVar(&showVersion, "version", false, "Print version without loading configuration")
	root.PersistentFlags().StringVar(&configPath, "config", "", "JSON config file (otherwise environment)")
	root.PersistentFlags().StringVar(&accountID, "account", "", "Select a configured account ID")
	root.PersistentFlags().BoolFunc("json", "Write machine-readable JSON", func(value string) error {
		parsed, err := strconv.ParseBool(value)
		if err == nil {
			asJSON = parsed
		}
		return err
	})
	root.Long = root.Short + "\n\nExit codes: 0 success; 1 operation failure; 2 usage/configuration;\n3 credentials/permission; 4 local storage; 130 canceled."
	writeVersion := func(cmd *cobra.Command, _ []string) error {
		if asJSON {
			return writeJSON(cmd.OutOrStdout(), map[string]string{"version": version})
		}
		_, err := fmt.Fprintln(cmd.OutOrStdout(), version)
		return outputError(err)
	}
	versionPrinted := errors.New("version_printed")
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		if showVersion {
			if err := writeVersion(cmd, nil); err != nil {
				return err
			}
			return versionPrinted
		}
		return nil
	}
	root.AddCommand(&cobra.Command{Use: "version", Short: "Print version without loading configuration", Args: cobra.NoArgs, RunE: writeVersion})
	load := func() (config.Config, error) {
		cfg, err := config.Load(configPath)
		if err == nil {
			cfg.Accounts, err = service.Accounts(cfg, accountID)
		}
		return cfg, err
	}
	var setup bool
	serve := &cobra.Command{
		Use: "serve", Short: "Run scheduled account backups", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var cfg config.Config
			var err error
			if setup {
				if accountID != "" {
					return operational(errors.New("invalid_options"))
				}
				cfg, err = service.SetupConfig(configPath)
			} else {
				cfg, err = load()
			}
			if err != nil {
				return operational(err)
			}
			runtime, err := service.Open(cfg, errOut)
			if err != nil {
				return operational(err)
			}
			writablePath := configPath
			if accountID != "" {
				writablePath = ""
			}
			if err := runtime.EnableAdmin(writablePath); err != nil {
				return operational(errors.Join(err, runtime.Close()))
			}
			runErr := runtime.Run(cmd.Context())
			return operational(errors.Join(runErr, runtime.Close()))
		},
	}
	serve.Flags().BoolVar(&setup, "setup", false, "Bootstrap dashboard with mounted admin secret and a new explicit --config path")
	root.AddCommand(serve)
	root.AddCommand(&cobra.Command{
		Use: "doctor", Short: "Read-only connection, scope and local storage diagnosis", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := load()
			if err != nil {
				return operational(err)
			}
			report, diagnoseErr := service.Diagnose(cmd.Context(), cfg, "")
			if len(report.Accounts) != 0 {
				if err := printDiagnosis(out, report, asJSON); err != nil {
					return err
				}
			}
			return operational(diagnoseErr)
		},
	})
	for name, child := range map[string]string{"sync": "once", "albums": "list"} {
		parent := &cobra.Command{Use: name, RunE: func(*cobra.Command, []string) error { return usage }}
		var run func(*cobra.Command, []string) error
		if name == "albums" {
			run = func(cmd *cobra.Command, _ []string) error { return listAlbums(cmd, configPath, accountID, asJSON) }
		} else {
			run = func(cmd *cobra.Command, _ []string) error {
				return runReportWithService(configuredService(load, service.Open),
					func(runtime *service.Service) (service.Report, error) {
						return runtime.Once(cmd.Context(), "")
					},
					func(report service.Report) error {
						return printReport(out, report, asJSON)
					})
			}
		}
		parent.AddCommand(&cobra.Command{Use: child, Short: name + " " + child, Args: cobra.NoArgs, RunE: run})
		root.AddCommand(parent)
	}
	root.AddCommand(&cobra.Command{
		Use: "status", Short: "Show durable status without contacting either remote", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runReportWithService(configuredService(load, service.OpenReadOnly),
				func(runtime *service.Service) (service.Report, error) {
					return runtime.StatusReport(cmd.Context(), "")
				},
				func(report service.Report) error {
					return printReport(out, report, asJSON)
				})
		},
	})
	deletions := &cobra.Command{Use: "deletions", RunE: func(*cobra.Command, []string) error { return usage }}
	deletions.AddCommand(&cobra.Command{
		Use: "plan", Short: "Show the pending deletion manifest without changing anything", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runReportWithService(configuredService(load, service.Open),
				func(runtime *service.Service) ([]service.DeletionReport, error) {
					return runtime.DeletionPlan(cmd.Context(), accountID)
				},
				func(reports []service.DeletionReport) error {
					return printDeletions(out, reports, asJSON)
				})
		},
	})
	root.AddCommand(deletions)
	root.AddCommand(&cobra.Command{
		Use: "filters", Short: "Show the effective eligibility policy for configured accounts", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := load()
			if err != nil {
				return operational(err)
			}
			return printFilters(cmd.OutOrStdout(), cfg, asJSON)
		},
	})
	addWorkflowCommands(root, load, out, func() string { return accountID }, func() bool { return asJSON })
	if err := root.ExecuteContext(ctx); err != nil {
		if errors.Is(err, versionPrinted) {
			return 0
		}
		result := usage
		if known, ok := errors.AsType[*failure](err); ok {
			result = known
		}
		if asJSON {
			_ = writeJSON(errOut, map[string]any{"error": map[string]string{"code": result.code}})
		} else {
			_, _ = fmt.Fprintln(errOut, result.code)
		}
		return result.exit
	}
	return 0
}

func operational(err error) error {
	if err == nil {
		return nil
	}
	return &failure{service.Code(err), service.ExitCode(err)}
}

func configuredService(load func() (config.Config, error), open func(config.Config, io.Writer) (*service.Service, error)) func() (*service.Service, error) {
	return func() (*service.Service, error) {
		cfg, err := load()
		if err != nil {
			return nil, err
		}
		return open(cfg, io.Discard)
	}
}

func runWithService(openFn func() (*service.Service, error), fn func(*service.Service) error) error {
	runtime, err := openFn()
	if err != nil {
		return operational(err)
	}
	runErr := fn(runtime)
	return operational(errors.Join(runErr, runtime.Close()))
}

func runReportWithService[T any](openFn func() (*service.Service, error), query func(*service.Service) (T, error), print func(T) error) error {
	runtime, err := openFn()
	if err != nil {
		return operational(err)
	}
	report, runErr := query(runtime)
	closeErr := runtime.Close()
	if err := print(report); err != nil {
		return err
	}
	return operational(errors.Join(runErr, closeErr))
}

func writeJSON(out io.Writer, payload any) error {
	return outputError(json.NewEncoder(out).Encode(payload))
}

func printReport(out io.Writer, report service.Report, asJSON bool) error {
	if asJSON {
		return writeJSON(out, report)
	}
	for _, account := range report.Accounts {
		excluded := 0
		for _, count := range account.Status.Exclusions {
			excluded += count
		}
		if _, err := fmt.Fprintf(out, "%s %s album_sync_mode=%s live_photo_mode=%s pairs_complete=%d pairs_incomplete=%d confirmed=%d existing=%d deleted=%d deletion_pending=%d pending=%d failed=%d unconfirmed=%d deferred=%d albums_active=%d albums_inaccessible=%d excluded=%d favorites_mode=%s favorites_authority=%s favorites_desired=%d favorites_observed=%d favorites_applied=%d favorites_preserved=%d favorites_pending=%d favorites_failed=%d favorites_uncertain=%d favorites_unknown=%d favorites_conflict=%d",
			account.Account, account.Code, account.Status.AlbumSyncMode,
			account.Status.LivePhotoMode, account.Status.PairsComplete, account.Status.PairsIncomplete,
			account.Status.Confirmed, account.Status.Existing,
			account.Status.Deleted, account.Status.DeletePending, account.Status.Pending,
			account.Status.Failed, account.Status.Unconfirmed, account.Status.Deferred,
			account.Status.AlbumsActive, account.Status.AlbumsInaccessible, excluded,
			account.Status.FavoritesMode, account.Status.FavoritesAuthority, account.Status.FavoritesDesired,
			account.Status.FavoritesObserved, account.Status.FavoritesApplied, account.Status.FavoritesPreserved,
			account.Status.FavoritesPending, account.Status.FavoritesFailed, account.Status.FavoritesUncertain,
			account.Status.FavoritesUnknown, account.Status.FavoritesConflict); err != nil {
			return outputError(err)
		}
		if window := account.Status.TransferWindow; window != nil {
			state := "open"
			if !window.Open {
				state = "closed"
			}
			if _, err := fmt.Fprintf(out, " window=%s %s-%s %s", window.Timezone, window.Start, window.End, state); err != nil {
				return outputError(err)
			}
			if window.NextOpening != nil {
				if _, err := fmt.Fprintf(out, " next_opening=%s", window.NextOpening.UTC().Format(time.RFC3339)); err != nil {
					return outputError(err)
				}
			}
		}
		if account.Status.DeferralReason != "" {
			if _, err := fmt.Fprintf(out, " deferral_reason=%s", account.Status.DeferralReason); err != nil {
				return outputError(err)
			}
		}
		if account.Status.NextAttempt != nil {
			if _, err := fmt.Fprintf(out, " next_attempt=%s", account.Status.NextAttempt.UTC().Format(time.RFC3339)); err != nil {
				return outputError(err)
			}
		}
		if _, err := fmt.Fprintln(out); err != nil {
			return outputError(err)
		}
		if _, err := fmt.Fprintf(out, "  albums active=%d pending=%d failed=%d unconfirmed=%d inaccessible=%d associations pending=%d failed=%d unconfirmed=%d events pending=%d failed=%d scanning=%d\n",
			account.Status.AlbumsActive, account.Status.AlbumsPending, account.Status.AlbumsFailed,
			account.Status.AlbumsUnconfirmed, account.Status.AlbumsInaccessible,
			account.Status.AssociationsPending, account.Status.AssociationsFailed,
			account.Status.AssociationsUnconfirmed, account.Status.EventsPending,
			account.Status.EventsFailed, account.Status.Scanning); err != nil {
			return outputError(err)
		}
		if _, err := fmt.Fprintf(out, "  retry max_attempts=%d max_delay_ms=%d\n",
			account.Status.MaxAttempts, account.Status.RetryMaxDelayMS); err != nil {
			return outputError(err)
		}
		if _, err := fmt.Fprintf(out, "  direct reads=%d bytes=%d api_bytes=%d\n",
			account.Status.Direct.Reads, account.Status.Direct.BytesAvoided, account.Status.Direct.APIBytes); err != nil {
			return outputError(err)
		}
		if err := printCounts(out, "  exclusion", account.Status.Exclusions); err != nil {
			return outputError(err)
		}
		if err := printCounts(out, "  error", account.Status.Errors); err != nil {
			return outputError(err)
		}
		if err := printCounts(out, "  direct_fallback", account.Status.Direct.Fallbacks); err != nil {
			return outputError(err)
		}
		if err := printCounts(out, "  direct_failure", account.Status.Direct.Failures); err != nil {
			return outputError(err)
		}
		if account.Status.Workflow != "" {
			if _, err := fmt.Fprintf(out, "  workflow=%s code=%s\n", account.Status.Workflow, orNone(account.Status.WorkflowCode)); err != nil {
				return outputError(err)
			}
		}
		if err := printUsage(out, "usage", account.Status.Usage); err != nil {
			return outputError(err)
		}
	}
	return nil
}

// printCounts emits one deterministic line per nonzero finite code or reason.
func printCounts(out io.Writer, prefix string, counts map[string]int) error {
	keys := make([]string, 0, len(counts))
	for key, count := range counts {
		if count > 0 {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, err := fmt.Fprintf(out, "%s %s=%d\n", prefix, key, counts[key]); err != nil {
			return outputError(err)
		}
	}
	return nil
}

// printFilters exposes the effective rules without contacting either remote.
func printFilters(out io.Writer, cfg config.Config, asJSON bool) error {
	type entry struct {
		Account       string        `json:"account"`
		Filters       filter.Policy `json:"filters"`
		LivePhotoMode string        `json:"live_photo_mode"`
	}
	entries := make([]entry, 0, len(cfg.Accounts))
	for _, account := range cfg.Accounts {
		entries = append(entries, entry{Account: account.ID, Filters: account.Policy(), LivePhotoMode: string(account.PairMode())})
	}
	if asJSON {
		return writeJSON(out, map[string]any{"accounts": entries})
	}
	for _, item := range entries {
		tags := "-"
		if len(item.Filters.ExcludedTags) > 0 {
			tags = strings.Join(item.Filters.ExcludedTags, ",")
		}
		if _, err := fmt.Fprintf(out, "%s media_types=%s max_original_bytes=%d skip_raw=%t include_archived=%t excluded_tags=%s live_photo_mode=%s\n",
			item.Account, strings.Join(item.Filters.MediaTypes, ","), item.Filters.MaxOriginalBytes,
			item.Filters.SkipRAW, item.Filters.ArchivedIncluded(), tags, item.LivePhotoMode); err != nil {
			return outputError(err)
		}
	}
	return nil
}

func printUsage(out io.Writer, prefix string, usage syncer.UsageStatus) error {
	calculated := "unknown"
	if usage.LastCalculated != nil {
		calculated = usage.LastCalculated.Format(time.RFC3339)
	}
	if _, err := fmt.Fprintf(out, "%s state=%s capacity=%s entitlement=%s last_calculated=%s error_code=%s video_threshold_bytes=%d video_threshold_exceeded=%t video_hold=%t quota_hold=%t\n",
		prefix, usage.State, usage.Capacity, usage.Entitlement, calculated, usage.ErrorCode,
		usage.VideoThresholdBytes, usage.VideoThresholdExceeded, usage.VideoHold, usage.QuotaHold); err != nil {
		return outputError(err)
	}
	if usage.State == "unavailable" {
		return nil
	}
	for _, name := range []string{"photo", "video", "other"} {
		category := usage.Categories[name]
		if _, err := fmt.Fprintf(out, "%s %s billable_bytes=%d billable_count=%d total_bytes=%d total_count=%d\n",
			prefix, name, category.Billable.Bytes, category.Billable.Count,
			category.Total.Bytes, category.Total.Count); err != nil {
			return outputError(err)
		}
	}
	return nil
}

func printDeletions(out io.Writer, reports []service.DeletionReport, asJSON bool) error {
	if asJSON {
		return writeJSON(out, map[string]any{"accounts": reports})
	}
	for _, report := range reports {
		if _, err := fmt.Fprintf(out, "%s deletion_pending=%d synced=%d blocked=%t\n",
			report.Account, report.Plan.Pending, report.Plan.Synced, report.Plan.Blocked); err != nil {
			return outputError(err)
		}
		for _, id := range report.Plan.Assets {
			if _, err := fmt.Fprintf(out, "  %s\n", id); err != nil {
				return outputError(err)
			}
		}
	}
	return nil
}

func printDiagnosis(out io.Writer, report service.DoctorReport, asJSON bool) error {
	if asJSON {
		return writeJSON(out, report)
	}
	if _, err := fmt.Fprintf(out, "local_storage %s\n", report.Storage.Code); err != nil {
		return outputError(err)
	}
	for _, account := range report.Accounts {
		if _, err := fmt.Fprintf(out, "%s version=%s region=%s evidence=%s target_writes=%s original_read=%s workflow=%s direct_roots=%d/%d capture_date=%s retry_max_attempts=%d retry_max_delay_ms=%d\n",
			account.Account, account.Version, account.Region, account.Evidence, account.TargetWrites,
			account.OriginalRead, orNone(account.Workflow),
			account.DirectRoots.Available, account.DirectRoots.Configured,
			account.CaptureDate, account.MaxAttempts, account.RetryDelayMS); err != nil {
			return outputError(err)
		}
		if err := printUsage(out, "  usage", account.Usage); err != nil {
			return outputError(err)
		}
		for _, check := range account.Checks {
			if _, err := fmt.Fprintf(out, "  %s %s\n", check.Name, check.Code); err != nil {
				return outputError(err)
			}
		}
	}
	return nil
}
