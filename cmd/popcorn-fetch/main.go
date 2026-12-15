package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"popcorn-fetch/internal/config"
	"popcorn-fetch/internal/engine"
	"popcorn-fetch/internal/popcorn"
	"popcorn-fetch/internal/qbittorrent"
	"popcorn-fetch/internal/state"
	"popcorn-fetch/internal/torznab"
)

func main() {
	var (
		configPath = flag.String("config", "~/.config/popcorn-fetch/config.toml", "Path to TOML configuration file")
		checkOnly  = flag.Bool("check", false, "Verify config, Popcorn bridge, qBittorrent login, and rsync availability, then exit")
		searchTerm = flag.String("search", "", "Run a one-shot dry-run Torznab search and print scored results, then exit")
		searchKind = flag.String("kind", "movie", "Search kind for -search: movie or tv")
		searchYear = flag.Int("year", 0, "Optional release year for -search")
		searchIMDb = flag.String("imdb", "", "Optional IMDb ID (e.g. tt0133093) for -search")
		searchTMDb = flag.Int("tmdb", 0, "Optional TMDb ID (e.g. 124364) for -search")
		searchSeas = flag.Int("season", 0, "Optional season number for -search (tv)")
		searchEp   = flag.Int("episode", 0, "Optional episode number for -search (tv)")
	)
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "popcorn-fetch: %v\n", err)
		os.Exit(1)
	}

	logger := newLogger(cfg.Server.LogLevel)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *checkOnly {
		if err := runCheck(ctx, cfg); err != nil {
			fmt.Fprintf(os.Stderr, "check failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if strings.TrimSpace(*searchTerm) != "" || strings.TrimSpace(*searchIMDb) != "" || *searchTMDb > 0 {
		if err := runOneShotSearch(ctx, cfg, logger, torznab.Query{
			Kind:    strings.ToLower(strings.TrimSpace(*searchKind)),
			Title:   strings.TrimSpace(*searchTerm),
			Year:    *searchYear,
			IMDbID:  strings.TrimSpace(*searchIMDb),
			TMDbID:  *searchTMDb,
			Season:  *searchSeas,
			Episode: *searchEp,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "search failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	store, err := state.Open(cfg.Server.Database)
	if err != nil {
		logger.Error("failed to open state database", "path", cfg.Server.Database, "err", err)
		os.Exit(1)
	}
	defer store.Close()

	eng, err := engine.New(cfg, store, engine.Options{Logger: logger})
	if err != nil {
		logger.Error("failed to initialize engine", "err", err)
		os.Exit(1)
	}

	srv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           eng.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening for Popcorn webhooks", "addr", cfg.Server.Listen)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	go func() {
		_ = eng.Run(ctx)
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutting down popcorn-fetch")
	case err := <-errCh:
		logger.Error("HTTP server error", "err", err)
		stop()
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
}

func runCheck(ctx context.Context, cfg config.Config) error {
	fmt.Printf("Config OK (%d indexer(s), dry_run=%v)\n", len(cfg.Indexers), cfg.Quality.DryRun)

	// 1. Check Popcorn Bridge API.
	pc := popcorn.NewClient(cfg.Popcorn)
	wanted, err := pc.Wanted(ctx)
	if err != nil {
		return fmt.Errorf("popcorn bridge (%s): %w", cfg.Popcorn.URL, err)
	}
	fmt.Printf("Popcorn bridge OK (%d active request(s), %d monitored show(s))\n", len(wanted.Requests), len(wanted.MonitoredShows))

	// 2. Check qBittorrent.
	if strings.TrimSpace(cfg.QBittorrent.URL) != "" {
		qb, err := qbittorrent.NewClient(cfg.QBittorrent)
		if err != nil {
			return err
		}
		ver, err := qb.Ping(ctx)
		if err != nil {
			return fmt.Errorf("qbittorrent (%s): %w", cfg.QBittorrent.URL, err)
		}
		fmt.Printf("qBittorrent OK (version %s, category=%q)\n", ver, cfg.QBittorrent.Category)
	} else {
		fmt.Println("qBittorrent: not configured (skipping)")
	}

	// 3. Check rsync binary & inbox directory.
	rsyncPath, err := exec.LookPath("rsync")
	if err != nil {
		return fmt.Errorf("rsync not found in PATH: %w", err)
	}
	if err := os.MkdirAll(cfg.Transfer.InboxDir, 0o755); err != nil {
		return fmt.Errorf("inbox_dir %s: %w", cfg.Transfer.InboxDir, err)
	}
	fmt.Printf("Transfer OK (rsync=%s, inbox=%s)\n", rsyncPath, cfg.Transfer.InboxDir)
	return nil
}

func runOneShotSearch(ctx context.Context, cfg config.Config, logger *slog.Logger, q torznab.Query) error {
	store, err := state.Open(":memory:")
	if err != nil {
		return err
	}
	defer store.Close()
	eng, err := engine.New(cfg, store, engine.Options{Logger: logger})
	if err != nil {
		return err
	}
	ranked, errs := eng.SearchAll(ctx, q)
	for _, e := range errs {
		fmt.Fprintf(os.Stderr, "warning: %s\n", e)
	}
	if len(ranked) == 0 {
		fmt.Println("No results returned.")
		return nil
	}
	for i, ev := range ranked {
		status := "ACCEPT"
		detail := fmt.Sprintf("score=%d [%s]", ev.Score, strings.Join(ev.Reasons, ", "))
		if !ev.Accepted {
			status = "REJECT"
			detail = ev.RejectReason
		}
		sizeGB := float64(ev.Release.SizeBytes) / (1024 * 1024 * 1024)
		fl := ""
		if ev.Release.Freeleech {
			fl = " FL"
		}
		fmt.Printf("%2d. [%s] (%s) %.2f GiB | %d seeders%s | %s\n    %s\n",
			i+1, status, ev.Release.Indexer, sizeGB, ev.Release.Seeders, fl, ev.Release.Title, detail)
	}
	return nil
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}
