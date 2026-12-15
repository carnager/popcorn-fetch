package engine

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"popcorn-fetch/internal/config"
	"popcorn-fetch/internal/popcorn"
	"popcorn-fetch/internal/qbittorrent"
	"popcorn-fetch/internal/score"
	"popcorn-fetch/internal/state"
	"popcorn-fetch/internal/torznab"
	"popcorn-fetch/internal/transcode"
	"popcorn-fetch/internal/transfer"
)

// Copier abstracts transfer.Copier so tests can plug in a fake copier.
type Copier interface {
	Copy(ctx context.Context, remoteContentPath string, onProgress func(transfer.ProgressUpdate)) (string, error)
}

type dirCopier interface {
	CopyTo(ctx context.Context, remoteContentPath, destDir string, onProgress func(transfer.ProgressUpdate)) (string, error)
	MapRemotePath(p string) string
}

// Engine coordinates Popcorn webhooks/polling, Torznab search, qBittorrent
// download monitoring, and atomic rsync delivery into Popcorn's Inbox.
type Engine struct {
	cfg      config.Config
	log      *slog.Logger
	store    *state.Store
	popcorn  *popcorn.Client
	qbit     *qbittorrent.Client
	copier   Copier
	indexers []torznab.Indexer
	ixByName map[string]config.IndexerConfig

	lastRecent     time.Time
	searchCooldown time.Duration

	mu              sync.Mutex
	webhooks        map[string]time.Time
	lastSearch      map[string]time.Time
	copying         map[int64]bool
	lastReportedPct map[int64]int
	syncTrigger     chan struct{}
	recentTrigger   chan struct{}
}

type Options struct {
	Logger         *slog.Logger
	Copier         Copier
	SearchCooldown time.Duration
}

func New(cfg config.Config, store *state.Store, opts Options) (*Engine, error) {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	qbit, err := qbittorrent.NewClient(cfg.QBittorrent)
	if err != nil {
		return nil, err
	}
	copier := opts.Copier
	if copier == nil {
		copier = transfer.NewCopier(cfg.Transfer)
	}
	cooldown := opts.SearchCooldown
	if cooldown <= 0 {
		cooldown = 30 * time.Minute
	}

	ixClients := make([]torznab.Indexer, 0, len(cfg.Indexers))
	ixByName := make(map[string]config.IndexerConfig, len(cfg.Indexers))
	for _, ix := range cfg.Indexers {
		client, err := torznab.NewIndexer(ix)
		if err != nil {
			return nil, fmt.Errorf("indexer %q: %w", ix.Name, err)
		}
		ixClients = append(ixClients, client)
		ixByName[ix.Name] = ix
	}

	return &Engine{
		cfg:             cfg,
		log:             log,
		store:           store,
		popcorn:         popcorn.NewClient(cfg.Popcorn),
		qbit:            qbit,
		copier:          copier,
		indexers:        ixClients,
		ixByName:        ixByName,
		searchCooldown:  cooldown,
		lastSearch:      make(map[string]time.Time),
		copying:         make(map[int64]bool),
		lastReportedPct: make(map[int64]int),
		syncTrigger:     make(chan struct{}, 1),
		recentTrigger:   make(chan struct{}, 1),
	}, nil
}

// Handler returns the HTTP mux exposing /webhook, /health, /api/status, and /api/search.
func (e *Engine) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", e.handleHealth)
	mux.HandleFunc("POST /webhook", e.handleWebhook)
	mux.HandleFunc("GET /api/status", e.handleStatus)
	mux.HandleFunc("POST /api/search", e.handleSearch)
	return mux
}

// Run starts the background wanted-sync and qBittorrent/transfer loops until ctx is cancelled.
func (e *Engine) Run(ctx context.Context) error {
	wantedEvery, err := e.cfg.PopcornPollDuration()
	if err != nil {
		wantedEvery = 5 * time.Minute
	}
	qbitEvery, err := e.cfg.QBitPollDuration()
	if err != nil {
		qbitEvery = 30 * time.Second
	}

	e.log.Info("popcorn-fetch engine started",
		"popcorn", e.cfg.Popcorn.URL,
		"indexers", len(e.indexers),
		"dryRun", e.cfg.Quality.DryRun,
		"wantedPoll", wantedEvery.String(),
		"qbitPoll", qbitEvery.String(),
	)

	// Slow indexers must not stall download or delivery checks. Each loop
	// serializes its own work, including the initial run.
	var wg sync.WaitGroup
	loop := func(every time.Duration, trigger <-chan struct{}, work func(context.Context)) {
		defer wg.Done()
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for ctx.Err() == nil {
			work(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-trigger:
			}
		}
	}
	wg.Add(4)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case <-e.recentTrigger:
				e.syncRecent(ctx)
			}
		}
	}()
	go loop(wantedEvery, e.syncTrigger, e.SyncWanted)
	go loop(qbitEvery, nil, e.PollDownloads)
	go loop(10*time.Second, nil, e.retryDeliveries)
	wg.Wait()
	return ctx.Err()
}

func (e *Engine) TriggerSync() {
	select {
	case e.syncTrigger <- struct{}{}:
	default:
	}
}

func (e *Engine) checkAuth(r *http.Request) bool {
	expected := e.cfg.Popcorn.APIToken
	if expected == "" {
		return true
	}
	got := ""
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		got = strings.TrimSpace(auth[7:])
	} else if key := strings.TrimSpace(r.Header.Get("X-Api-Key")); key != "" {
		got = key
	}
	return len(got) == len(expected) && subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func (e *Engine) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"service":  "popcorn-fetch",
		"dryRun":   e.cfg.Quality.DryRun,
		"indexers": len(e.indexers),
	})
}

func (e *Engine) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if !e.checkAuth(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var env struct {
		Event     string          `json:"event"`
		Timestamp string          `json:"timestamp"`
		Data      json.RawMessage `json:"data"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil || json.Unmarshal(body, &env) != nil {
		http.Error(w, "invalid json", 400)
		return
	}
	id := r.Header.Get("X-Popcorn-Delivery")
	if !verifyWebhook(id, r.Header.Get("X-Popcorn-Signature"), body, env.Timestamp) {
		http.Error(w, "invalid webhook signature", 401)
		return
	}
	if id != "" && e.duplicateWebhook(id) {
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "duplicate": true})
		return
	}
	event := strings.TrimSpace(env.Event)
	if event == "" && id == "" {
		event = strings.TrimSpace(r.Header.Get("X-Popcorn-Event"))
	}

	switch event {
	case "ping":
		e.log.Info("received webhook ping from Popcorn")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "event": "ping"})
		return
	case "request.approved":
		var req popcorn.MediaRequest
		if err := json.Unmarshal(env.Data, &req); err != nil || req.TMDbID <= 0 {
			e.TriggerSync()
			writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "queued": "sync"})
			return
		}
		e.log.Info("received request.approved webhook", "requestId", req.ID, "kind", req.Kind, "title", req.Title)
		go e.ProcessRequest(context.Background(), req, true)
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "requestId": req.ID})
		return
	case "show.monitored":
		e.log.Info("received show.monitored webhook")
		e.TriggerSync()
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "queued": "sync"})
		return
	default:
		e.log.Debug("ignoring unknown webhook event", "event", event)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": event})
	}
}

func (e *Engine) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !e.checkAuth(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	grabs, err := e.store.ListRecentGrabs(r.Context(), 50)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	names := make([]string, 0, len(e.indexers))
	for _, ix := range e.indexers {
		names = append(names, ix.Name())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"dryRun":   e.cfg.Quality.DryRun,
		"indexers": names,
		"grabs":    grabs,
	})
}

func (e *Engine) handleSearch(w http.ResponseWriter, r *http.Request) {
	if !e.checkAuth(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var q torznab.Query
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&q); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if q.Kind == "" {
		q.Kind = "movie"
	}
	ranked, errs := e.SearchAll(r.Context(), q)
	writeJSON(w, http.StatusOK, map[string]any{
		"query":   q,
		"results": ranked,
		"errors":  errs,
	})
}

// SearchAll queries every configured Torznab indexer and returns ranked evaluations.
func (e *Engine) SearchAll(ctx context.Context, q torznab.Query) ([]score.Evaluation, []string) {
	var all []torznab.Release
	var errs []string
	for _, ix := range e.indexers {
		rels, err := ix.Search(ctx, q)
		if err != nil {
			e.log.Warn("torznab search failed", "indexer", ix.Name(), "title", q.Title, "err", err)
			errs = append(errs, fmt.Sprintf("%s: %v", ix.Name(), err))
			continue
		}
		all = append(all, rels...)
	}
	return score.Rank(all, q.Kind, e.cfg.Quality, e.ixByName), errs
}

// SyncWanted pulls approved requests and monitored shows from Popcorn and
// searches trackers for anything not already grabbed.
func (e *Engine) SyncWanted(ctx context.Context) {
	wanted, err := e.popcorn.Wanted(ctx)
	if err != nil {
		e.log.Warn("failed to fetch wanted list from Popcorn", "err", err)
		return
	}
	for _, req := range wanted.Requests {
		if req.Status != "approved" && req.Status != "searching" {
			continue
		}
		e.ProcessRequest(ctx, req, false)
	}
	if wanted.RecentReleases {
		select {
		case e.recentTrigger <- struct{}{}:
		default:
		}
	}
	for _, show := range wanted.MonitoredShows {
		if !show.Enabled {
			continue
		}
		e.ProcessMonitoredShow(ctx, show)
	}
}

// ProcessRequest searches indexers for a single Popcorn MediaRequest and grabs
// the best accepted release.
func (e *Engine) ProcessRequest(ctx context.Context, req popcorn.MediaRequest, force bool) {
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind != "movie" && kind != "tv" {
		return
	}
	if req.Status == "upcoming" || isUpcomingReleaseDate(req.ReleaseDate) {
		e.log.Debug("skipping unreleased upcoming request", "requestId", req.ID, "title", req.Title, "releaseDate", req.ReleaseDate)
		return
	}

	// Build target seasons: movies use [0]; TV with explicit seasons checks each season;
	// TV with empty seasons searches the whole show (season=0).
	targets := []int{0}
	if kind == "tv" && len(req.Seasons) > 0 {
		targets = append([]int(nil), req.Seasons...)
		sort.Ints(targets)
	}

	for _, season := range targets {
		exists, err := e.store.HasActiveOrDoneGrab(ctx, req.ID, kind, req.TMDbID, season, 0)
		if err != nil {
			e.log.Warn("state check failed", "requestId", req.ID, "err", err)
			continue
		}
		if exists {
			continue
		}
		if g, rerr := e.store.ReattachActiveGrab(ctx, req.ID, kind, req.TMDbID, season, 0); rerr == nil && g != nil {
			// Verify the torrent still exists in qBittorrent before reattaching.
			stillThere := g.Status == state.StatusCopying
			definitelyGone := false
			if !stillThere && g.TorrentHash != "" {
				t, terr := e.qbit.GetTorrent(ctx, g.TorrentHash)
				if terr == nil && t != nil {
					stillThere = true
				} else if terr == nil && t == nil {
					definitelyGone = true
				} else {
					// qBittorrent unreachable; keep the grab attached for now.
					stillThere = true
				}
			}
			if definitelyGone {
				_ = e.store.UpdateGrab(ctx, g.ID, state.StatusFailed, g.Progress, g.RemotePath, g.LocalPath, "Removed from qBittorrent")
			} else if stillThere {
				e.log.Info("reattached active grab to request", "grabId", g.ID, "requestId", req.ID, "release", g.ReleaseTitle, "status", g.Status, "progress", g.Progress)
				status := "downloading"
				msg := fmt.Sprintf("Downloading %d%%", g.Progress)
				if g.Status == state.StatusCopying {
					status = "copying"
					msg = fmt.Sprintf("Copying %d%%", g.Progress)
				}
				_ = e.popcorn.ReportStatus(ctx, popcorn.StatusUpdate{
					RequestID:  req.ID,
					Kind:       kind,
					TMDbID:     req.TMDbID,
					Status:     status,
					Progress:   float64(g.Progress),
					Message:    msg,
					ExternalID: g.TorrentHash,
				})
				continue
			}
		}
		key := fmt.Sprintf("req:%d:s%d", req.ID, season)
		if !force && !e.allowSearch(key) {
			continue
		}
		e.markSearched(key)

		if req.Status == "approved" {
			_ = e.popcorn.ReportStatus(ctx, popcorn.StatusUpdate{
				RequestID: req.ID,
				Kind:      kind,
				TMDbID:    req.TMDbID,
				Status:    "searching",
				Message:   "Searching configured trackers",
			})
		}

		q := torznab.Query{
			Kind:      kind,
			Title:     req.Title,
			AltTitles: req.AltTitles,
			Year:      req.Year,
			IMDbID:    req.IMDbID,
			TMDbID:    req.TMDbID,
			TVDbID:    req.TVDbID,
			Season:    season,
		}
		ranked, _ := e.SearchAll(ctx, q)
		picked, ok := e.pickFirstUnseen(ctx, ranked, season > 0)
		if !ok {
			e.log.Info("no matching release found yet", "requestId", req.ID, "title", req.Title, "season", season, "candidates", len(ranked))
			continue
		}

		e.grabRelease(ctx, grabSpec{
			RequestID: req.ID,
			Kind:      kind,
			TMDbID:    req.TMDbID,
			IMDbID:    req.IMDbID,
			TVDbID:    req.TVDbID,
			Title:     req.Title,
			Season:    season,
			Eval:      picked,
		})
	}
}

var (
	reSxxEyy = regexp.MustCompile(`(?i)\bS(\d{1,2})E(\d{1,3})\b`)
	reNxNN   = regexp.MustCompile(`(?i)\b(\d{1,2})x(\d{2})\b`)
)

func extractSeasonEpisode(rel torznab.Release) (int, int) {
	if rel.Season > 0 && rel.Episode > 0 {
		return rel.Season, rel.Episode
	}
	if m := reSxxEyy.FindStringSubmatch(rel.Title); len(m) == 3 {
		s, _ := strconv.Atoi(m[1])
		ep, _ := strconv.Atoi(m[2])
		if s > 0 && ep > 0 {
			return s, ep
		}
	}
	if m := reNxNN.FindStringSubmatch(rel.Title); len(m) == 3 {
		s, _ := strconv.Atoi(m[1])
		ep, _ := strconv.Atoi(m[2])
		if s > 0 && ep > 0 {
			return s, ep
		}
	}
	return 0, 0
}

// ProcessMonitoredShow checks trackers for newly aired episodes missing from
// Popcorn's library for an ongoing monitored TV show.
func (e *Engine) ProcessMonitoredShow(ctx context.Context, show popcorn.MonitoredShow) {
	key := fmt.Sprintf("mon:%d", show.TMDbID)
	if !e.allowSearch(key) {
		return
	}
	e.markSearched(key)

	have := make(map[string]bool)
	maxSeason := 0
	maxEpInMaxSeason := 0
	for s, eps := range show.HaveEpisodes {
		if s > maxSeason {
			maxSeason = s
			maxEpInMaxSeason = 0
		}
		for _, ep := range eps {
			have[fmt.Sprintf("%d:%d", s, ep)] = true
			if s == maxSeason && ep > maxEpInMaxSeason {
				maxEpInMaxSeason = ep
			}
		}
	}

	q := torznab.Query{
		Kind:      "tv",
		Title:     show.Title,
		AltTitles: show.AltTitles,
		Year:      show.Year,
		IMDbID:    show.IMDbID,
		TMDbID:    show.TMDbID,
		TVDbID:    show.TVDbID,
	}
	ranked, _ := e.SearchAll(ctx, q)

	// Group accepted single-episode releases by (season, episode), keeping best-ranked first.
	type epKey struct{ s, ep int }
	byEp := make(map[epKey][]score.Evaluation)
	var keys []epKey
	cutoff := time.Now().Add(-14 * 24 * time.Hour)

	for _, ev := range ranked {
		if !ev.Accepted || ev.Parsed.SeasonPack {
			continue
		}
		s, ep := extractSeasonEpisode(ev.Release)
		if s <= 0 || ep <= 0 {
			continue
		}
		if have[fmt.Sprintf("%d:%d", s, ep)] {
			continue
		}
		// Only auto-grab episodes newer than our highest owned episode, or
		// (if library has no episodes yet) published in the last 14 days.
		if maxSeason > 0 {
			if s < maxSeason || (s == maxSeason && ep <= maxEpInMaxSeason) {
				continue
			}
		} else if !ev.Release.PublishedAt.IsZero() && ev.Release.PublishedAt.Before(cutoff) {
			continue
		}
		k := epKey{s, ep}
		if _, ok := byEp[k]; !ok {
			keys = append(keys, k)
		}
		byEp[k] = append(byEp[k], ev)
	}

	sort.Slice(keys, func(i, j int) bool {
		if keys[i].s != keys[j].s {
			return keys[i].s < keys[j].s
		}
		return keys[i].ep < keys[j].ep
	})

	for _, k := range keys {
		exists, err := e.store.HasActiveOrDoneGrab(ctx, 0, "tv", show.TMDbID, k.s, k.ep)
		if err != nil || exists {
			continue
		}
		picked, ok := e.pickFirstUnseen(ctx, byEp[k], false)
		if !ok {
			continue
		}
		e.grabRelease(ctx, grabSpec{
			Kind:      "tv",
			TMDbID:    show.TMDbID,
			IMDbID:    show.IMDbID,
			TVDbID:    show.TVDbID,
			Title:     show.Title,
			Season:    k.s,
			Episode:   k.ep,
			LibraryID: show.LibraryID,
			Eval:      picked,
		})
	}
}

func (e *Engine) pickFirstUnseen(ctx context.Context, ranked []score.Evaluation, preferSeasonPack bool) (score.Evaluation, bool) {
	if preferSeasonPack {
		// First pass: prefer a season pack when a whole season was requested.
		for _, ev := range ranked {
			if !ev.Accepted || !ev.Parsed.SeasonPack {
				continue
			}
			if seen, _ := e.store.IsSeenGUID(ctx, ev.Release.Indexer, ev.Release.GUID); seen {
				continue
			}
			return ev, true
		}
	}
	for _, ev := range ranked {
		if !ev.Accepted {
			continue
		}
		if seen, _ := e.store.IsSeenGUID(ctx, ev.Release.Indexer, ev.Release.GUID); seen {
			continue
		}
		return ev, true
	}
	return score.Evaluation{}, false
}

type grabSpec struct {
	RequestID int64
	Kind      string
	TMDbID    int
	IMDbID    string
	TVDbID    int
	Title     string
	Season    int
	Episode   int
	LibraryID string
	Eval      score.Evaluation
}

func (e *Engine) grabRelease(ctx context.Context, spec grabSpec) {
	rel := spec.Eval.Release
	if e.cfg.Quality.DryRun {
		e.log.Info("[DRY RUN] would grab release",
			"title", spec.Title,
			"season", spec.Season,
			"episode", spec.Episode,
			"indexer", rel.Indexer,
			"release", rel.Title,
			"score", spec.Eval.Score,
			"reasons", strings.Join(spec.Eval.Reasons, ", "),
		)
		return
	}

	if !e.qbit.Enabled() {
		e.log.Warn("qbittorrent.url is not configured; cannot grab release", "release", rel.Title)
		return
	}

	ixClient := e.indexerClient(rel.Indexer)
	var hash string
	var err error
	if rel.DownloadURL != "" && ixClient != nil {
		data, derr := ixClient.DownloadTorrent(ctx, rel.DownloadURL)
		if derr != nil {
			e.log.Warn("failed to download .torrent", "indexer", rel.Indexer, "release", rel.Title, "err", derr)
			return
		}
		hash, err = e.qbit.AddTorrentBytes(ctx, sanitizeFilename(rel.Title)+".torrent", data)
	} else if rel.MagnetURL != "" {
		hash, err = e.qbit.AddMagnet(ctx, rel.MagnetURL)
	} else {
		e.log.Warn("release has neither download URL nor magnet", "release", rel.Title)
		return
	}
	if err != nil {
		e.log.Warn("failed to submit torrent to qBittorrent", "release", rel.Title, "err", err)
		return
	}

	grab := &state.Grab{
		RequestID:    spec.RequestID,
		Kind:         spec.Kind,
		TMDbID:       spec.TMDbID,
		IMDbID:       spec.IMDbID,
		TVDbID:       spec.TVDbID,
		Title:        spec.Title,
		Season:       spec.Season,
		Episode:      spec.Episode,
		LibraryID:    spec.LibraryID,
		Indexer:      rel.Indexer,
		ReleaseTitle: rel.Title,
		GUID:         rel.GUID,
		TorrentHash:  hash,
		Status:       state.StatusDownloading,
		Progress:     0,
	}
	if _, err := e.store.CreateGrab(ctx, grab); err != nil {
		e.log.Error("failed to record grab in sqlite", "hash", hash, "err", err)
		return
	}
	_ = e.store.MarkSeenGUID(ctx, rel.Indexer, rel.GUID, "grabbed")

	e.log.Info("grabbed release into qBittorrent",
		"grabId", grab.ID,
		"requestId", spec.RequestID,
		"indexer", rel.Indexer,
		"release", rel.Title,
		"score", spec.Eval.Score,
		"hash", hash,
	)

	if spec.RequestID > 0 {
		_ = e.popcorn.ReportStatus(ctx, popcorn.StatusUpdate{
			RequestID:  spec.RequestID,
			Kind:       spec.Kind,
			TMDbID:     spec.TMDbID,
			Status:     "downloading",
			Progress:   0,
			Message:    fmt.Sprintf("Downloading: %s", rel.Title),
			ExternalID: hash,
		})
	}
}

// PollDownloads checks active grabs in qBittorrent, reports download progress
// back to Popcorn, and starts atomic rsync transfers once downloads finish.
func (e *Engine) PollDownloads(ctx context.Context) {
	if !e.qbit.Enabled() {
		return
	}
	grabs, err := e.store.ListActiveGrabs(ctx)
	if err != nil || len(grabs) == 0 {
		return
	}

	byHash := map[string]qbittorrent.TorrentInfo{}
	if list, err := e.qbit.ListByCategory(ctx); err == nil {
		for _, t := range list {
			byHash[t.Hash] = t
		}
	}

	for _, g := range grabs {
		t, ok := byHash[strings.ToLower(g.TorrentHash)]
		var getErr error
		if !ok {
			single, err := e.qbit.GetTorrent(ctx, g.TorrentHash)
			if err == nil && single != nil {
				t = *single
				ok = true
			} else if err != nil {
				getErr = err
			}
		}

		// Resume an interrupted copy from a prior run if we already know RemotePath.
		if g.Status == state.StatusCopying {
			remotePath := g.RemotePath
			if remotePath == "" && ok {
				remotePath = t.ContentPath
			}
			if remotePath != "" {
				e.startCopy(ctx, g, remotePath)
			}
			continue
		}

		if !ok {
			// If qBittorrent answered cleanly and the torrent is gone after the
			// initial registration grace window, mark the grab failed so Requests
			// stops claiming it is still downloading.
			if getErr == nil && g.Status == state.StatusDownloading && time.Since(g.CreatedAt) > 2*time.Minute {
				errMsg := "Removed from qBittorrent"
				e.log.Warn("active grab missing from qBittorrent; marking failed", "grabId", g.ID, "release", g.ReleaseTitle, "hash", g.TorrentHash)
				_ = e.store.UpdateGrab(ctx, g.ID, state.StatusFailed, g.Progress, g.RemotePath, g.LocalPath, errMsg)
				if g.RequestID > 0 {
					_ = e.popcorn.ReportStatus(ctx, popcorn.StatusUpdate{
						RequestID:  g.RequestID,
						Kind:       g.Kind,
						TMDbID:     g.TMDbID,
						Status:     "failed",
						Progress:   0,
						Message:    errMsg,
						ExternalID: g.TorrentHash,
					})
				}
			}
			continue
		}
		if t.IsError() {
			errMsg := fmt.Sprintf("qBittorrent error state: %s", t.State)
			_ = e.store.UpdateGrab(ctx, g.ID, state.StatusFailed, g.Progress, t.ContentPath, "", errMsg)
			if g.RequestID > 0 {
				_ = e.popcorn.ReportStatus(ctx, popcorn.StatusUpdate{
					RequestID:  g.RequestID,
					Kind:       g.Kind,
					TMDbID:     g.TMDbID,
					Status:     "failed",
					Message:    errMsg,
					ExternalID: g.TorrentHash,
				})
			}
			continue
		}

		if t.IsComplete() {
			contentPath := strings.TrimSpace(t.ContentPath)
			if contentPath == "" {
				contentPath = strings.TrimRight(t.SavePath, "/") + "/" + t.Name
			}
			e.startCopy(ctx, g, contentPath)
			continue
		}

		pct := int(t.Progress * 100)
		if pct < 0 {
			pct = 0
		}
		if pct > 99 {
			pct = 99
		}
		if pct != g.Progress {
			_ = e.store.UpdateGrab(ctx, g.ID, state.StatusDownloading, pct, t.ContentPath, "", "")
		}
		if g.RequestID > 0 && e.shouldReportPct(g.ID, pct) {
			msg := fmt.Sprintf("Downloading %d%%", pct)
			if t.DlSpeed > 0 {
				msg = fmt.Sprintf("Downloading %d%% (%s/s)", pct, formatBytes(t.DlSpeed))
			}
			_ = e.popcorn.ReportStatus(ctx, popcorn.StatusUpdate{
				RequestID:  g.RequestID,
				Kind:       g.Kind,
				TMDbID:     g.TMDbID,
				Status:     "downloading",
				Progress:   float64(pct),
				Message:    msg,
				ExternalID: g.TorrentHash,
			})
		}
	}
}

func (e *Engine) startCopy(ctx context.Context, g state.Grab, remotePath string) {
	e.mu.Lock()
	if e.copying[g.ID] {
		e.mu.Unlock()
		return
	}
	e.copying[g.ID] = true
	e.mu.Unlock()

	_ = e.store.UpdateGrab(ctx, g.ID, state.StatusCopying, 0, remotePath, "", "")

	go func() {
		defer func() {
			e.mu.Lock()
			delete(e.copying, g.ID)
			delete(e.lastReportedPct, g.ID)
			e.mu.Unlock()
		}()

		e.log.Info("starting rsync transfer from seedbox",
			"grabId", g.ID,
			"release", g.ReleaseTitle,
			"remotePath", remotePath,
		)

		// Decide whether this release should go through transcodr (size/duration bitrate + resolution check).
		var tcDecision transcode.Decision
		var dc dirCopier
		if e.cfg.Transcode.Enabled {
			if casted, ok := e.copier.(dirCopier); ok {
				dc = casted
				if e.cfg.Transcode.RouteAll {
					tcDecision, _ = transcode.Evaluate(ctx, "", g.Kind, e.cfg.Transcode)
				} else if e.cfg.Transfer.SSHHost == "" {
					localSrc := dc.MapRemotePath(remotePath)
					dec, derr := transcode.Evaluate(ctx, localSrc, g.Kind, e.cfg.Transcode)
					if derr != nil {
						e.log.Warn("ffprobe analysis failed; falling back to direct Inbox copy", "path", localSrc, "err", derr)
					} else {
						tcDecision = dec
						e.log.Info("media analysis complete",
							"release", g.ReleaseTitle,
							"needsTranscode", dec.NeedsTranscode,
							"preset", dec.Preset,
							"reason", dec.Reason,
							"kbps", dec.Stats.BitrateKbps,
							"height", dec.Stats.MaxHeight,
						)
					}
				}
			}
		}

		copyVerb := "Copying to Inbox"
		if tcDecision.NeedsTranscode {
			copyVerb = "Staging for transcoder"
		}
		if g.RequestID > 0 {
			_ = e.popcorn.ReportStatus(ctx, popcorn.StatusUpdate{
				RequestID:  g.RequestID,
				Kind:       g.Kind,
				TMDbID:     g.TMDbID,
				Status:     "copying",
				Progress:   0,
				Message:    copyVerb,
				ExternalID: g.TorrentHash,
			})
		}

		lastSent := time.Time{}
		lastPct := -10
		onProgress := func(upd transfer.ProgressUpdate) {
			if upd.Percent-lastPct < 5 && time.Since(lastSent) < 5*time.Second && upd.Percent < 100 {
				return
			}
			lastPct = upd.Percent
			lastSent = time.Now()
			_ = e.store.UpdateGrab(ctx, g.ID, state.StatusCopying, upd.Percent, remotePath, "", "")
			if g.RequestID > 0 {
				msg := fmt.Sprintf("%s %d%%", copyVerb, upd.Percent)
				if upd.Speed != "" {
					msg = fmt.Sprintf("%s %d%% (%s)", copyVerb, upd.Percent, upd.Speed)
				}
				_ = e.popcorn.ReportStatus(ctx, popcorn.StatusUpdate{
					RequestID:  g.RequestID,
					Kind:       g.Kind,
					TMDbID:     g.TMDbID,
					Status:     "copying",
					Progress:   float64(upd.Percent),
					Message:    msg,
					ExternalID: g.TorrentHash,
				})
			}
		}

		var finalPath string
		var err error
		if tcDecision.NeedsTranscode && dc != nil {
			finalPath, err = dc.CopyTo(ctx, remotePath, e.cfg.Transcode.QueueDir, onProgress)
		} else {
			finalPath, err = e.copier.Copy(ctx, remotePath, onProgress)
		}
		if err != nil {
			e.log.Error("rsync transfer failed", "grabId", g.ID, "release", g.ReleaseTitle, "err", err)
			_ = e.store.UpdateGrab(ctx, g.ID, state.StatusFailed, g.Progress, remotePath, "", err.Error())
			if g.RequestID > 0 {
				_ = e.popcorn.ReportStatus(ctx, popcorn.StatusUpdate{
					RequestID:  g.RequestID,
					Kind:       g.Kind,
					TMDbID:     g.TMDbID,
					Status:     "failed",
					Message:    "Transfer failed: " + err.Error(),
					ExternalID: g.TorrentHash,
				})
			}
			return
		}

		if tcDecision.NeedsTranscode {
			cbBase := e.cfg.Transcode.PopcornCallbackURL
			if cbBase == "" {
				cbBase = e.cfg.Popcorn.URL
			}
			jobReq := transcode.JobRequest{
				Input:         finalPath,
				OutputDir:     filepath.Join(e.cfg.Transfer.InboxDir, filepath.Base(finalPath)),
				Preset:        tcDecision.Preset,
				Analyze:       true,
				DeleteSource:  true,
				ProgressURL:   cbBase + e.popcorn.AcquisitionPath("status"),
				ArrivedURL:    cbBase + e.popcorn.AcquisitionPath("arrived"),
				CallbackToken: e.cfg.Popcorn.APIToken,
				RequestID:     g.RequestID,
				Kind:          g.Kind,
				TMDbID:        g.TMDbID,
				LibraryID:     g.LibraryID,
			}
			manifestPath, merr := transcode.WriteManifest(e.cfg.Transcode.QueueDir, finalPath, jobReq)
			if merr != nil {
				e.log.Error("failed to write transcodr manifest", "path", finalPath, "err", merr)
				_ = e.store.UpdateGrab(ctx, g.ID, state.StatusFailed, g.Progress, remotePath, finalPath, merr.Error())
				return
			}
			_ = e.store.UpdateGrab(ctx, g.ID, state.StatusArrived, 100, remotePath, finalPath, "")

			statusMsg := fmt.Sprintf("Waiting for desktop transcoder (%s)", tcDecision.Reason)
			if jobID, serr := transcode.SubmitJob(ctx, e.cfg.Transcode.APIURL, e.cfg.Transcode.APIToken, jobReq); serr != nil {
				e.log.Info("desktop transcoder offline; queued via manifest for next boot",
					"release", g.ReleaseTitle,
					"manifest", manifestPath,
					"reason", tcDecision.Reason,
					"err", serr,
				)
			} else {
				statusMsg = fmt.Sprintf("Queued on desktop transcoder (%s)", tcDecision.Reason)
				e.log.Info("submitted job to transcodr API",
					"release", g.ReleaseTitle,
					"transcodrJobId", jobID,
					"preset", tcDecision.Preset,
					"reason", tcDecision.Reason,
				)
			}
			if g.RequestID > 0 {
				_ = e.popcorn.ReportStatus(ctx, popcorn.StatusUpdate{
					RequestID:  g.RequestID,
					Kind:       g.Kind,
					TMDbID:     g.TMDbID,
					Status:     "copying",
					Progress:   0,
					Message:    statusMsg,
					ExternalID: g.TorrentHash,
				})
			}
			return
		}

		notice := popcorn.ArrivedNotice{DeliveryID: rand.Text(), Path: finalPath, RequestID: g.RequestID, Kind: g.Kind, TMDbID: g.TMDbID, LibraryID: g.LibraryID, AutoImport: e.cfg.Popcorn.AutoImport}
		raw, err := json.Marshal(notice)
		if err == nil {
			err = e.store.QueueDelivery(context.WithoutCancel(ctx), g.ID, remotePath, finalPath, raw)
		}
		if err != nil {
			e.log.Error("persisting delivery", "grabId", g.ID, "error", err)
			return
		}
		e.sendDelivery(ctx, g.ID, notice)
	}()
}

func (e *Engine) indexerClient(name string) torznab.Indexer {
	for _, ix := range e.indexers {
		if ix.Name() == name {
			return ix
		}
	}
	return nil
}

func (e *Engine) allowSearch(key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	last, ok := e.lastSearch[key]
	return !ok || time.Since(last) >= e.searchCooldown
}

func (e *Engine) markSearched(key string) {
	e.mu.Lock()
	e.lastSearch[key] = time.Now()
	e.mu.Unlock()
}

func (e *Engine) shouldReportPct(grabID int64, pct int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	prev, ok := e.lastReportedPct[grabID]
	if ok && pct-prev < 2 && pct != 0 {
		return false
	}
	e.lastReportedPct[grabID] = pct
	return true
}

func sanitizeFilename(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		return "release"
	}
	if len(out) > 120 {
		out = out[:120]
	}
	return out
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func isUpcomingReleaseDate(dateStr string) bool {
	dateStr = strings.TrimSpace(dateStr)
	if len(dateStr) < 10 {
		return false
	}
	d, err := time.Parse("2006-01-02", dateStr[:10])
	if err != nil {
		return false
	}
	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	return d.After(today.AddDate(0, 0, 1))
}

func (e *Engine) retryDeliveries(ctx context.Context) {
	rows, err := e.store.DueDeliveries(ctx)
	if err != nil {
		e.log.Warn("reading pending deliveries", "error", err)
		return
	}
	for id, b := range rows {
		if ctx.Err() != nil {
			return
		}
		var notice popcorn.ArrivedNotice
		if err := json.Unmarshal(b, &notice); err != nil {
			e.log.Error("invalid delivery", "grabId", id, "error", err)
			continue
		}
		e.sendDelivery(ctx, id, notice)
	}
}
func (e *Engine) sendDelivery(ctx context.Context, id int64, notice popcorn.ArrivedNotice) {
	_, err := e.popcorn.NotifyArrived(ctx, notice)
	if err != nil {
		e.log.Warn("arrival notification pending", "grabId", id, "error", err)
	}
	if err := e.store.FinishDelivery(ctx, id, err == nil); err != nil {
		e.log.Warn("saving delivery state", "grabId", id, "error", err)
	}
}

// Discovery never calls the grab, queue or delivery paths. Keep a separate
// rate limit so approval webhooks cannot cause repeated feed requests.
func (e *Engine) syncRecent(ctx context.Context) {
	e.mu.Lock()
	if time.Since(e.lastRecent) < 5*time.Minute {
		e.mu.Unlock()
		return
	}
	e.lastRecent = time.Now()
	e.mu.Unlock()
	for _, ix := range e.indexers {
		feed, ok := ix.(recentFeed)
		if !ok {
			continue
		}
		for _, kind := range []string{"movie", "tv"} {
			if ctx.Err() != nil {
				return
			}
			if err := e.syncCategory(ctx, feed, kind); err != nil && ctx.Err() == nil {
				e.log.Warn("recent release sync interrupted", "indexer", ix.Name(), "kind", kind, "error", err)
			}
		}
	}
}

type recentFeed interface {
	Name() string
	Recent(context.Context, string, int64) (torznab.RecentPage, error)
}

// Commit the high-water mark only after popcornd has accepted every page.
// Replaying a partial pass is safe because popcornd upserts by title ID.
func (e *Engine) syncCategory(ctx context.Context, feed recentFeed, kind string) error {
	since, err := e.store.RecentSince(ctx, feed.Name(), kind)
	if err != nil {
		return err
	}
	cutoff := time.Now().Add(-7 * 24 * time.Hour).Unix()
	stopAt := max(since, cutoff)
	seen := map[int64]bool{}
	sent := map[int]int64{}
	var cursor, newest int64
	for {
		if seen[cursor] {
			return fmt.Errorf("repeated listing cursor")
		}
		seen[cursor] = true
		page, err := feed.Recent(ctx, kind, cursor)
		if err != nil {
			return err
		}
		newest = max(newest, page.Newest)
		titles := []popcorn.RecentTitle{}
		sort.SliceStable(page.Releases, func(i, j int) bool { return page.Releases[i].PublishedAt.After(page.Releases[j].PublishedAt) })
		for _, rel := range page.Releases {
			added := rel.PublishedAt.Unix()
			if rel.DiscoveryKind != kind || rel.TMDbID <= 0 || added < cutoff || added <= sent[rel.TMDbID] || !score.Evaluate(rel, kind, e.cfg.Quality, e.ixByName[feed.Name()]).Accepted {
				continue
			}
			titles = append(titles, popcorn.RecentTitle{Kind: kind, TMDbID: rel.TMDbID, Added: added})
			sent[rel.TMDbID] = added
		}
		if len(titles) > 0 {
			if err := e.popcorn.PublishRecent(ctx, titles); err != nil {
				return err
			}
		}
		if page.Next <= 0 || page.Oldest == 0 || page.Oldest <= stopAt {
			break
		}
		cursor = page.Next
	}
	if len(seen) > 1 {
		e.log.Info("recent release history synchronized", "kind", kind, "pages", len(seen), "titles", len(sent))
	}
	return e.store.MarkRecent(ctx, feed.Name(), kind, newest)
}
