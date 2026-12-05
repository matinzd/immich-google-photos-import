package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/matinzd/immich-google-photos-import/internal/archive"
	"github.com/matinzd/immich-google-photos-import/internal/immich"
	"github.com/matinzd/immich-google-photos-import/internal/importer"
	"github.com/matinzd/immich-google-photos-import/internal/takeout"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

func resolvedVersion() string {
	if version != "" && version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return version
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("immich-google-photos-import", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var (
		immichURL              = fs.String("url", os.Getenv("IMMICH_URL"), "Immich server URL (or set IMMICH_URL)")
		apiKey                 = fs.String("api-key", os.Getenv("IMMICH_API_KEY"), "Immich API key (or set IMMICH_API_KEY)")
		concurrency            = fs.Int("concurrency", 4, "Number of concurrent upload workers")
		dryRun                 = fs.Bool("dry-run", false, "Scan archives and show import plan without uploading")
		noAlbums               = fs.Bool("no-albums", false, "Do not create or populate Immich albums")
		noStackEdited          = fs.Bool("no-stack-edited", false, "Do not stack -edited photos with their originals")
		includeTrashed         = fs.Bool("include-trashed", false, "Include items in Trash or marked trashed")
		skipArchived           = fs.Bool("skip-archived", false, "Skip items in Archive or marked archived")
		includeUntitledAlbums  = fs.Bool("include-untitled-albums", false, "Include Untitled / Untitled(n) albums")
		updateExistingMetadata = fs.Bool("update-existing-metadata", false, "Update metadata on assets already present in Immich")
		skipPreflight          = fs.Bool("skip-preflight", false, "Skip /assets/bulk-upload-check before uploading")
		deviceID               = fs.String("device-id", "google-photos-takeout", "Device ID sent to Immich")
		insecure               = fs.Bool("insecure", false, "Skip TLS certificate verification")
		timeout                = fs.Duration("timeout", 5*time.Minute, "HTTP timeout per request")
		retries                = fs.Int("retries", 3, "Retry attempts on transient errors (5xx/429/network)")
		stateFile              = fs.String("state-file", "", "Optional checkpoint JSON file for resuming interrupted runs")
		jsonReport             = fs.String("json-report", "", "Optional path to write a JSON summary report")
		verbose                = fs.Bool("verbose", false, "Enable verbose per-file output")
		showVersion            = fs.Bool("version", false, "Print version and exit")
	)

	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, `immich-google-photos-import %s
Import multi-part Google Photos Takeout archives (.zip, .tgz, .tar.gz, or extracted folders) into Immich.

Usage:
  immich-google-photos-import [flags] <takeout-path>...

Examples:
  # Multi-part zip archives
  immich-google-photos-import --url https://immich.example.com --api-key "$IMMICH_API_KEY" takeout-*.zip

  # Multi-part tgz / tar.gz archives
  immich-google-photos-import --url http://localhost:2283 --api-key "$IMMICH_API_KEY" takeout-001.tgz takeout-002.tgz

  # Directory containing all Takeout archive parts (or an already-extracted Takeout directory)
  immich-google-photos-import --url http://localhost:2283 --api-key "$IMMICH_API_KEY" ./my-takeout-parts/

  # Dry-run scan without uploading (works offline without --url/--api-key, or with them to check duplicates)
  immich-google-photos-import --dry-run takeout-*.zip

Flags:
`, resolvedVersion())
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if *showVersion {
		fmt.Printf("immich-google-photos-import %s\n", resolvedVersion())
		return nil
	}

	inputs := fs.Args()
	if len(inputs) == 0 {
		fs.Usage()
		return fmt.Errorf("at least one takeout archive or directory path is required")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Initialize and validate Immich client up front so bad credentials/URLs fail immediately.
	var client *immich.Client
	hasServerConfig := strings.TrimSpace(*immichURL) != "" || strings.TrimSpace(*apiKey) != ""
	if !*dryRun || hasServerConfig {
		if strings.TrimSpace(*immichURL) == "" {
			return fmt.Errorf("missing --url (or IMMICH_URL environment variable)")
		}
		if strings.TrimSpace(*apiKey) == "" {
			return fmt.Errorf("missing --api-key (or IMMICH_API_KEY environment variable)")
		}
		var err error
		client, err = immich.NewClient(immich.ClientOptions{
			BaseURL:  *immichURL,
			APIKey:   *apiKey,
			Timeout:  *timeout,
			Retries:  *retries,
			Insecure: *insecure,
		})
		if err != nil {
			return err
		}

		ver, err := client.ServerVersion(ctx)
		if err != nil {
			return fmt.Errorf("connect to Immich server: %w", err)
		}
		user, err := client.ValidateAuth(ctx)
		if err != nil {
			return fmt.Errorf("authenticate with Immich API key: %w", err)
		}
		fmt.Printf("Connected to Immich %s as %s (%s)\n", ver, user.Name, user.Email)
	}

	// Discover input archive parts / directories.
	sources, err := archive.Discover(inputs)
	if err != nil {
		return err
	}
	defer func() {
		for _, s := range sources {
			_ = s.Close()
		}
	}()

	fmt.Printf("Discovered %d takeout source(s):\n", len(sources))
	for i, s := range sources {
		fmt.Printf("  [%d/%d] (%s) %s\n", i+1, len(sources), s.Kind(), s.Path())
	}

	// Pass 1: Scan all parts, parse sidecars, deduplicate by SHA-1, resolve albums/live-photos/stacks.
	fmt.Println("\nPass 1/2: Scanning archives, matching sidecar metadata, and hashing media...")
	lastScanPrint := time.Now()
	plan, err := takeout.Scan(ctx, sources, takeout.ScanOptions{
		IncludeTrashed:        *includeTrashed,
		SkipArchived:          *skipArchived,
		IncludeUntitledAlbums: *includeUntitledAlbums,
		NoAlbums:              *noAlbums,
		NoStackEdited:         *noStackEdited,
		Verbose:               *verbose,
	}, func(srcIdx, totalSources int, srcPath string, entriesScanned int) {
		if time.Since(lastScanPrint) >= 500*time.Millisecond {
			fmt.Printf("  Scanning [%d/%d] %s (%d entries)...\n", srcIdx+1, totalSources, filepath.Base(srcPath), entriesScanned)
			lastScanPrint = time.Now()
		}
	})
	if err != nil {
		return fmt.Errorf("scan takeout: %w", err)
	}

	printScanSummary(plan)

	if len(plan.Assets) == 0 {
		fmt.Println("\nNo media assets found to import.")
		return nil
	}

	// Pass 2: Preflight check, upload, metadata sync, albums, and stacks.
	if *dryRun {
		fmt.Println("\nPass 2/2: Dry-run mode (no uploads or server modifications will be made)...")
	} else {
		fmt.Printf("\nPass 2/2: Importing %d unique asset(s) (concurrency=%d)...\n", len(plan.Assets), *concurrency)
	}

	var progMu sync.Mutex
	lastProgPrint := time.Time{}
	report, err := importer.Run(ctx, client, sources, plan, importer.Options{
		Concurrency:            *concurrency,
		DeviceID:               *deviceID,
		DryRun:                 *dryRun,
		NoAlbums:               *noAlbums,
		NoStackEdited:          *noStackEdited,
		SkipPreflight:          *skipPreflight,
		UpdateExistingMetadata: *updateExistingMetadata,
		StateFile:              *stateFile,
		Verbose:                *verbose,
		Log: func(format string, args ...any) {
			progMu.Lock()
			fmt.Printf("  "+format+"\n", args...)
			progMu.Unlock()
		},
		Progress: func(done, total int, filename string, status string) {
			progMu.Lock()
			defer progMu.Unlock()
			if *verbose || status == "failed" || done == total || time.Since(lastProgPrint) >= 500*time.Millisecond {
				fmt.Printf("  [%d/%d] %-10s %s\n", done, total, status, filename)
				lastProgPrint = time.Now()
			}
		},
	})
	if err != nil {
		return fmt.Errorf("import failed: %w", err)
	}

	printFinalReport(report)

	if *jsonReport != "" {
		raw, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal json report: %w", err)
		}
		if err := os.WriteFile(*jsonReport, raw, 0o644); err != nil {
			return fmt.Errorf("write json report %q: %w", *jsonReport, err)
		}
		fmt.Printf("Wrote JSON report to %s\n", *jsonReport)
	}

	if ctx.Err() != nil {
		return fmt.Errorf("interrupted: %w", ctx.Err())
	}
	if report.Failed > 0 {
		return fmt.Errorf("completed with %d failure(s)", report.Failed)
	}
	return nil
}

func printScanSummary(plan *takeout.ImportPlan) {
	s := plan.Stats
	fmt.Printf("\nScan Summary:\n")
	fmt.Printf("  Archive parts:       %d\n", s.SourceCount)
	fmt.Printf("  Total entries:       %d (%d media files)\n", s.TotalEntries, s.TotalMediaEntries)
	fmt.Printf("  Unique assets:       %d (%s)\n", s.UniqueAssets, formatBytes(s.TotalUniqueBytes))
	fmt.Printf("  Duplicates merged:   %d (across folders/parts)\n", s.DuplicateCopies)
	fmt.Printf("  Matched sidecars:    %d / %d\n", s.MatchedSidecars, s.UniqueAssets)
	if s.SkippedTrashed > 0 {
		fmt.Printf("  Skipped trashed:     %d\n", s.SkippedTrashed)
	}
	if s.SkippedArchived > 0 {
		fmt.Printf("  Skipped archived:    %d\n", s.SkippedArchived)
	}
	fmt.Printf("  Albums detected:     %d\n", s.AlbumCount)
	fmt.Printf("  Live Photo pairs:    %d\n", s.LivePhotoPairs)
	fmt.Printf("  Edited photo stacks: %d\n", s.EditedStacks)
}

func printFinalReport(r *importer.Report) {
	fmt.Printf("\nImport Summary (%.1fs):\n", r.DurationSeconds)
	if r.DryRun {
		wouldUpload := r.Scan.UniqueAssets - r.AlreadyImported - r.ServerDuplicates - r.Unsupported
		if wouldUpload < 0 {
			wouldUpload = 0
		}
		fmt.Printf("  Mode:                DRY RUN\n")
		fmt.Printf("  Would upload:        %d\n", wouldUpload)
		if r.AlreadyImported > 0 {
			fmt.Printf("  In state checkpoint: %d\n", r.AlreadyImported)
		}
		if r.ServerDuplicates > 0 {
			fmt.Printf("  Already in Immich:   %d\n", r.ServerDuplicates)
		}
		if r.Unsupported > 0 {
			fmt.Printf("  Unsupported format:  %d\n", r.Unsupported)
		}
		return
	}

	fmt.Printf("  Uploaded:            %d\n", r.Uploaded)
	fmt.Printf("  Already in Immich:   %d\n", r.ServerDuplicates)
	if r.AlreadyImported > 0 {
		fmt.Printf("  Skipped via state:   %d\n", r.AlreadyImported)
	}
	if r.Unsupported > 0 {
		fmt.Printf("  Unsupported format:  %d\n", r.Unsupported)
	}
	fmt.Printf("  Metadata updated:    %d\n", r.MetadataUpdated)
	fmt.Printf("  Albums created:      %d\n", r.AlbumsCreated)
	fmt.Printf("  Albums updated:      %d\n", r.AlbumsUpdated)
	fmt.Printf("  Stacks created:      %d\n", r.StacksCreated)
	fmt.Printf("  Failures:            %d\n", r.Failed)

	if len(r.Failures) > 0 {
		fmt.Println("\nFailures:")
		limit := len(r.Failures)
		if limit > 20 {
			limit = 20
		}
		for i := 0; i < limit; i++ {
			f := r.Failures[i]
			fmt.Printf("  - [%s] %s: %s\n", f.Stage, f.Target, f.Error)
		}
		if len(r.Failures) > limit {
			fmt.Printf("  ... and %d more (use --json-report to inspect all)\n", len(r.Failures)-limit)
		}
	}
}

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
